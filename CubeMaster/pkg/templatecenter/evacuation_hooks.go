// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"gorm.io/gorm"
)

type evacuationSnapshotHooks struct{}

func init() {
	sandbox.SetEvacuationSnapshotHooks(evacuationSnapshotHooks{})
	sandbox.SetSandboxOpInProgress(sandboxOpInProgress)
}

func sandboxOpInProgress(ctx context.Context, sandboxID string) (bool, error) {
	_, err := getActiveSandboxJobBySandboxID(ctx, sandboxID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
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
