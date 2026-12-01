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

// releaseNodeLostResources releases the control-plane volume references of a
// sandbox whose node cannot be reached. The dead node will never report its
// final detach, so the control plane applies the 1→0 transition now.
func releaseNodeLostResources(ctx context.Context, sandboxID, nodeID string) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return
	}
	seen := map[string]struct{}{}
	add := func(ids []string) {
		for _, id := range ids {
			if id = strings.TrimSpace(id); id != "" {
				seen[id] = struct{}{}
			}
		}
	}
	if pause, err := pausesnap.GetBySandbox(ctx, sandboxID); err == nil && pause != nil && strings.TrimSpace(pause.SnapshotID) != "" {
		add(pause.PluginVolumeIDs)
		if err := pausesnap.Delete(ctx, pause.SnapshotID); err != nil {
			log.G(ctx).Warnf("node-lost destroy: delete pause binding %s: %v", pause.SnapshotID, err)
		}
	} else if spec, err := sandboxspec.Get(ctx, sandboxID); err == nil {
		add(sandboxspec.VolumeIDs(spec))
	}
	events := make([]volrefcount.Event, 0, len(seen))
	for id := range seen {
		events = append(events, volrefcount.Event{VolumeID: id, Referenced: 0})
	}
	volrefcount.ApplyEvents(ctx, dao.Default(), events)
	log.G(ctx).Warnf("node-lost destroy: sandbox=%s node=%s released_volumes=%d", sandboxID, nodeID, len(events))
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
