// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package task

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// AnnotationPluginVolumeMounts mirrors the annotation CubeAPI uses to forward
// plugin volume mount entries. Kept local so the task package does not depend
// on the sandbox service (which imports task).
const AnnotationPluginVolumeMounts = "plugin-volume-mounts"

// recordNodeLostDestroy persists that a lost node still holds a sandbox. It is
// written before the control plane drops its records, so a crash afterwards
// still leaves the row for the retry worker.
func recordNodeLostDestroy(ctx context.Context, req *cubebox.DestroyCubeSandboxRequest, nodeID string) error {
	if nodeID == "" {
		return fmt.Errorf("node-lost destroy: cannot resolve node for sandbox %s", req.GetSandboxID())
	}
	sandboxID := strings.TrimSpace(req.GetSandboxID())
	epoch := sandboxstatus.OwnerEpoch(ctx, sandboxID)
	rec := &models.NodePendingReclaim{
		NodeID:     nodeID,
		SandboxID:  sandboxID,
		OwnerEpoch: epoch,
		Reason:     "deleted",
		Kind:       "sandbox",
		CreatedAt:  time.Now(),
	}
	if pause, err := pausesnap.GetBySandbox(ctx, sandboxID); err == nil && pause != nil && strings.TrimSpace(pause.SnapshotID) != "" {
		// The paused instance's only residual on the node is its pause package.
		rec.Kind = "pause_package"
		rec.RootfsName = strings.TrimSpace(pause.SnapshotID)
		rec.Backend = strings.TrimSpace(pause.Backend)
		if len(pause.PluginVolumeIDs) > 0 {
			// The node cannot report the final detach itself; carry the volume
			// references so ack/purge can release them.
			if raw, merr := json.Marshal(pause.PluginVolumeIDs); merr == nil {
				rec.VolumeIDs = string(raw)
			}
		}
	} else {
		spec, _ := sandboxspec.Get(ctx, sandboxID)
		rec.Backend = specBackend(spec)
		if rec.Backend == "" || constants.IsJFSBackend(rec.Backend) {
			// jfs lives in one cluster-wide namespace, so the exact object name
			// is derivable from the generation the node still holds.
			rec.RootfsName = fmt.Sprintf("sb-%s-rootfs-gen%d", sandboxID, epoch)
		}
		rec.VolumeIDs = specVolumeIDsJSON(spec)
	}
	return ownerreclaim.Record(ctx, rec)
}

func specBackend(spec *sandboxtypes.CreateCubeSandboxReq) string {
	if spec == nil {
		return ""
	}
	if backend := strings.TrimSpace(spec.Backend); backend != "" {
		return backend
	}
	if spec.Annotations != nil {
		return strings.TrimSpace(spec.Annotations[constants.CubeAnnotationStorageBackend])
	}
	return ""
}

func specVolumeIDsJSON(spec *sandboxtypes.CreateCubeSandboxReq) string {
	return sandboxspec.VolumeIDsJSON(spec)
}

func specVolumeIDs(spec *sandboxtypes.CreateCubeSandboxReq) []string {
	return sandboxspec.VolumeIDs(spec)
}

func logNodeLostDestroy(ctx context.Context, sandboxID, nodeID string) {
	log.G(ctx).Warnf("node-lost destroy: sandbox=%s node=%s recorded for reclaim; control-plane clean-up completes now", sandboxID, nodeID)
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
