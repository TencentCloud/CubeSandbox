// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// sandboxOnTarget reports whether hostIP already runs sandboxID, so a create
// retry can recognize its own earlier attempt.
func sandboxOnTarget(ctx context.Context, hostIP, sandboxID string) bool {
	if hostIP == "" || sandboxID == "" {
		return false
	}
	id := sandboxID
	rsp, err := cubelet.List(ctx, cubelet.GetCubeletAddr(hostIP), &cubebox.ListCubeSandboxRequest{
		Id: &id,
		Filter: &cubebox.CubeSandboxFilter{
			LabelSelector: map[string]string{"io.kubernetes.cri.container-type": "sandbox"},
		},
	})
	if err != nil || rsp == nil {
		log.G(ctx).Warnf("verify existing sandbox %s on %s: %v", sandboxID, hostIP, err)
		return false
	}
	for _, sb := range rsp.GetItems() {
		if sb.GetId() == sandboxID {
			return true
		}
	}
	return false
}

// commitSandboxMove atomically moves placement/status and releases source volume refs.
func commitSandboxMove(
	ctx context.Context,
	sandboxID, hostID, hostIP, restartPolicy, sourceNodeID string,
	sourceVolumes, ignoredSandboxIDs []string,
	ignoredVolumes map[string]map[string]struct{},
) error {
	return dao.Default().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock the source rows before updating ours; otherwise concurrent
		// movers each see the other still on the source and neither releases.
		if sourceNodeID != "" && len(sourceVolumes) > 0 {
			if err := sandboxspec.LockHostSpecsTx(ctx, tx, sourceNodeID); err != nil {
				return fmt.Errorf("lock source specs: %w", err)
			}
		}
		if err := sandboxspec.UpdatePlacementTx(ctx, tx, sandboxID, hostID, hostIP); err != nil {
			return fmt.Errorf("update placement: %w", err)
		}
		if err := sandboxstatus.UpdateHostTx(ctx, tx, sandboxID, hostID, restartPolicy); err != nil {
			return fmt.Errorf("update status host: %w", err)
		}
		if sourceNodeID == "" || len(sourceVolumes) == 0 {
			return nil
		}
		unreferenced, err := sandboxspec.UnreferencedVolumeIDsTx(
			ctx, tx, sourceNodeID, sourceVolumes, ignoredSandboxIDs, ignoredVolumes)
		if err != nil {
			return fmt.Errorf("compute source volume release: %w", err)
		}
		events := make([]volrefcount.Event, 0, len(unreferenced))
		for _, id := range unreferenced {
			events = append(events, volrefcount.Event{VolumeID: id, Referenced: 0})
		}
		volrefcount.ApplyEvents(ctx, tx, events)
		return nil
	})
}
