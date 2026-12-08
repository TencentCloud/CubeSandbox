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
	"gorm.io/gorm"
)

// releaseNodeLostPauseBinding removes the pause binding of a sandbox on an
// unreachable node, returning true when a RESUMING binding dispatched to a live
// target was kept so the caller skips deleting shared route/policy state.
func releaseNodeLostPauseBinding(ctx context.Context, sandboxID, lostNodeID, lostNodeIP string) bool {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return false
	}
	pause, err := pausesnap.GetBySandbox(ctx, sandboxID)
	if err != nil || pause == nil || strings.TrimSpace(pause.SnapshotID) == "" {
		return false
	}
	if pause.Status == pausesnap.StatusResuming {
		if dispatch, ok := pausesnap.ParseResumeMarker(pause.LastError); ok && (dispatch.NodeID != "" || dispatch.NodeIP != "") {
			sameLost := (lostNodeID != "" && dispatch.NodeID != "" && dispatch.NodeID == lostNodeID) ||
				(lostNodeIP != "" && dispatch.NodeIP != "" && dispatch.NodeIP == lostNodeIP)
			if !sameLost && !taskNodeMarkedDown(dispatch.NodeID, dispatch.NodeIP) {
				log.G(ctx).Infof("node-lost destroy: keep RESUMING binding %s for sandbox %s dispatched to live target %s/%s",
					pause.SnapshotID, sandboxID, dispatch.NodeID, dispatch.NodeIP)
				return true
			}
		}
	}
	if err := pausesnap.DeleteForLostNode(ctx, pause.SnapshotID); err != nil {
		log.G(ctx).Warnf("node-lost destroy: delete pause binding %s: %v", pause.SnapshotID, err)
	}
	return false
}

// ReleaseUnreferencedNodeVolumes applies one 1→0 per unreferenced candidate volume.
func ReleaseUnreferencedNodeVolumes(ctx context.Context, nodeID string, candidates, ignoredSandboxIDs []string, ignoredVolumes map[string]map[string]struct{}) {
	if len(candidates) == 0 {
		return
	}
	err := dao.Default().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Share the source-row lock with evacuation moves.
		if err := sandboxspec.LockHostSpecsTx(ctx, tx, nodeID); err != nil {
			return err
		}
		ids, err := sandboxspec.UnreferencedVolumeIDsTx(ctx, tx, nodeID, candidates, ignoredSandboxIDs, ignoredVolumes)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		events := make([]volrefcount.Event, 0, len(ids))
		for _, id := range ids {
			events = append(events, volrefcount.Event{VolumeID: id, Referenced: 0})
		}
		volrefcount.ApplyEvents(ctx, tx, events)
		log.G(ctx).Infof("node volume release: node=%s released_volumes=%d", nodeID, len(events))
		return nil
	})
	if err != nil {
		log.G(ctx).Warnf("node volume release: node=%s: %v", nodeID, err)
	}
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
		// Never contact a lost node; skip sandboxes already moved.
		NodeLostTarget: true,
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
