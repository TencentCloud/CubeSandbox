// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import "context"

// EvacuationSnapshotHooks pins a snapshot during an evacuation rebuild.
type EvacuationSnapshotHooks interface {
	Reserve(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error
	Register(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error
	ReleaseReservation(ctx context.Context, sandboxID, reason string) error
	// PromotePending turns the create_pending pin left by an earlier attempt
	// into a runtime binding and returns its snapshot id; template-based
	// sandboxes have no pin and return ("", nil).
	PromotePending(ctx context.Context, sandboxID, nodeID, nodeIP string) (string, error)
}

var evacuationSnapshotHooks EvacuationSnapshotHooks

func SetEvacuationSnapshotHooks(h EvacuationSnapshotHooks) {
	evacuationSnapshotHooks = h
}
