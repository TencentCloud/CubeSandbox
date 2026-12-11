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

// sandboxOpInProgress reports a pending or running job that still mutates
// this sandbox, including snapshot, rollback, and commit. templatecenter
// installs it. Nil means the check is unavailable, which unit tests rely on.
// Pause, resume, and delete are not jobs; they hold the sandbox lock, and
// attach takes that lock with FailFast.
var sandboxOpInProgress func(ctx context.Context, sandboxID string) (bool, error)

// SetSandboxOpInProgress installs the active sandbox-job lookup.
func SetSandboxOpInProgress(fn func(ctx context.Context, sandboxID string) (bool, error)) {
	sandboxOpInProgress = fn
}
