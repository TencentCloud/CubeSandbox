// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

type evacuationSnapshotHooks struct{}

func init() {
	sandbox.SetEvacuationSnapshotHooks(evacuationSnapshotHooks{})
}

func (evacuationSnapshotHooks) Reserve(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error {
	return EnsureSnapshotCreateReservation(ctx, snapshotID, sandboxID, nodeID, nodeIP)
}

func (evacuationSnapshotHooks) Register(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error {
	return AcquireSnapshotRuntimeRef(ctx, SnapshotRuntimeRefInfo{
		SnapshotID: snapshotID,
		SandboxID:  sandboxID,
		NodeID:     nodeID,
		NodeIP:     nodeIP,
	})
}

func (evacuationSnapshotHooks) ReleaseReservation(ctx context.Context, sandboxID, reason string) error {
	return DetachSnapshotRuntimeBinding(ctx, sandboxID, SnapshotRuntimeBindingCreatePending, reason)
}

func (evacuationSnapshotHooks) PromotePending(ctx context.Context, sandboxID, nodeID, nodeIP string) (string, error) {
	return PromotePendingSnapshotCreate(ctx, sandboxID, nodeID, nodeIP)
}
