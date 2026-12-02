// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package task

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// releaseNodeLostPauseBinding removes the pause binding of a sandbox on an
// unreachable node. Volume refs are released once per node-volume elsewhere.
func releaseNodeLostPauseBinding(ctx context.Context, sandboxID string) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return
	}
	pause, err := pausesnap.GetBySandbox(ctx, sandboxID)
	if err != nil || pause == nil || strings.TrimSpace(pause.SnapshotID) == "" {
		return
	}
	if err := pausesnap.Delete(ctx, pause.SnapshotID); err != nil {
		log.G(ctx).Warnf("node-lost destroy: delete pause binding %s: %v", pause.SnapshotID, err)
	}
}

// ReleaseUnreferencedNodeVolumes applies one node-level 1→0 per candidate
// volume no remaining spec on nodeID references. Paused sandboxes do not count.
func ReleaseUnreferencedNodeVolumes(ctx context.Context, nodeID string, candidates, ignoredSandboxIDs []string) {
	ids, err := sandboxspec.UnreferencedVolumeIDs(ctx, nodeID, candidates, ignoredSandboxIDs)
	if err != nil {
		log.G(ctx).Warnf("node volume release: node=%s: %v", nodeID, err)
		return
	}
	if len(ids) == 0 {
		return
	}
	events := make([]volrefcount.Event, 0, len(ids))
	for _, id := range ids {
		events = append(events, volrefcount.Event{VolumeID: id, Referenced: 0})
	}
	volrefcount.ApplyEvents(ctx, dao.Default(), events)
	log.G(ctx).Infof("node volume release: node=%s released_volumes=%d", nodeID, len(events))
}

// DestroyNodeLostNow runs the node-lost destroy path synchronously for one
// sandbox. The batch API uses it so the operator gets a per-sandbox result;
// the node is never contacted, so it is safe for a down node.
func DestroyNodeLostNow(ctx context.Context, sandboxID, nodeID, callEp, requestID, reason string) error {
	t := &Task{
		BaseInfo: BaseInfo{
			InstanceType: cubebox.InstanceType_cubebox.String(),
			SandboxID:    sandboxID,
		},
		Ctx:       ctx,
		RequestId: requestID,
		NodeID:    nodeID,
		TaskType:  DestroySandbox,
		Request: &cubebox.DestroyCubeSandboxRequest{
			RequestID: requestID,
			SandboxID: sandboxID,
			Annotations: map[string]string{
				constants.CubeAnnotationsKillReason: reason,
			},
		},
	}
	t.CallEp = callEp
	return (&DestroySandboxTaskHandler{}).HandleTask(ctx, t)
}
