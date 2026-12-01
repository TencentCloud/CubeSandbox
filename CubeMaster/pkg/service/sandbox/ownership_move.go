// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
)

type moveCreateKey struct{}

// withMoveCreate marks a create that rebuilds an existing sandbox. A committed
// move create must not be followed by the async create-failover cleanup.
func withMoveCreate(ctx context.Context) context.Context {
	return context.WithValue(ctx, moveCreateKey{}, true)
}

func isMoveCreate(ctx context.Context) bool {
	v, _ := ctx.Value(moveCreateKey{}).(bool)
	return v
}

// OwnershipMove describes one control-plane move of an existing sandbox.
type OwnershipMove struct {
	SandboxID     string
	SourceNodeID  string
	TargetNodeID  string
	TargetHostIP  string
	OldEpoch      int64
	RestoreSource string
	RestartPolicy string
	Backend       string
}

// PlanOwnerEpoch returns the generation the target create must carry and the
// generation the source node still holds. Same-node moves keep the epoch;
// cross-node moves advance it monotonically past any durable status row.
func PlanOwnerEpoch(ctx context.Context, sandboxID string, oldEpoch int64, sameNode bool) (newEpoch, sourceEpoch int64, err error) {
	status, gerr := sandboxstatus.Get(ctx, sandboxID)
	if gerr != nil && !errors.Is(gerr, sandboxstatus.ErrNotFound) && !errors.Is(gerr, sandboxstatus.ErrNotReady) {
		return 0, 0, gerr
	}
	sourceEpoch = oldEpoch
	if status != nil && status.OwnerEpoch > sourceEpoch {
		sourceEpoch = status.OwnerEpoch
	}
	if sameNode {
		return sourceEpoch, sourceEpoch, nil
	}
	newEpoch = sourceEpoch + 1
	if newEpoch < 1 {
		newEpoch = 1
	}
	return newEpoch, sourceEpoch, nil
}

// CommitOwnershipMove writes the durable half of a move. The target create has
// already been dispatched/committed, so every failure is a bookkeeping failure
// and must never make the caller try another target. Status placement is the
// commit point; the remaining writes are retried by the caller/reconciler.
func CommitOwnershipMove(ctx context.Context, mv OwnershipMove, newEpoch, sourceEpoch int64) (warnings []string, err error) {
	sandboxID := strings.TrimSpace(mv.SandboxID)
	source := strings.TrimSpace(mv.SourceNodeID)
	target := strings.TrimSpace(mv.TargetNodeID)
	if sandboxID == "" || target == "" {
		return nil, errors.New("CommitOwnershipMove: sandbox_id and target_node_id are required")
	}
	sameNode := target == source
	if !sameNode {
		if serr := sandboxstatus.SetPlacement(ctx, sandboxID, target, newEpoch, mv.RestoreSource, source, mv.RestartPolicy); serr != nil {
			return nil, fmt.Errorf("set status placement: %w", serr)
		}
	}
	if uerr := sandboxspec.UpdatePlacement(ctx, sandboxID, target, mv.TargetHostIP); uerr != nil {
		return warnings, fmt.Errorf("update spec placement: %w", uerr)
	}
	if !sameNode && source != "" {
		row := &models.NodePendingReclaim{
			NodeID:     source,
			SandboxID:  sandboxID,
			OwnerEpoch: sourceEpoch,
			Reason:     "moved",
			Kind:       "sandbox",
			Backend:    strings.TrimSpace(mv.Backend),
		}
		if constants.IsJFSBackend(row.Backend) {
			row.RootfsName = fmt.Sprintf("sb-%s-rootfs-gen%d", sandboxID, sourceEpoch)
		}
		if spec, gerr := sandboxspec.Get(ctx, sandboxID); gerr == nil {
			row.VolumeIDs = sandboxspec.VolumeIDsJSON(spec)
		}
		if rerr := ownerreclaim.Record(ctx, row); rerr != nil {
			// The status row is the commit; a missed reclaim intent leaks the
			// source copy until node delete, but must not fail the move.
			warnings = append(warnings, "record reclaim intent: "+rerr.Error())
		}
	}
	if mv.TargetHostIP != "" || target != "" {
		localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID,
			HostID:    target,
			HostIP:    strings.TrimSpace(mv.TargetHostIP),
		})
	}
	if perr := cubeproxy.InvalidateBackendCache(ctx, sandboxID, mv.TargetHostIP); perr != nil {
		log.G(ctx).Warnf("ownership move %s: invalidate CubeProxy backend cache: %v", sandboxID, perr)
		warnings = append(warnings, "proxy invalidation pending")
	}
	return warnings, nil
}
