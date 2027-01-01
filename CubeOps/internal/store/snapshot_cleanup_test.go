// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSnapshotCleanupStatus(t *testing.T) {
	now := time.Now()
	older := now.Add(-time.Minute)
	for _, tc := range []struct {
		name           string
		evidence       cleanupEvidence
		status, reason string
	}{
		{"no evidence", cleanupEvidence{}, "unknown", ""},
		{"live snapshot", cleanupEvidence{SnapshotStatus: "READY", RefCount: 1}, "unknown", ""},
		{"failed creation", cleanupEvidence{SnapshotStatus: "FAILED", SnapshotError: true}, "unknown", ""},
		{"references block retry", cleanupEvidence{SnapshotStatus: "DELETED", RefCount: 2, JobStatus: "FAILED"}, "pending", "active_references"},
		{"drained", cleanupEvidence{SnapshotStatus: "DELETED"}, "pending", "queued"},
		{"retry pending", cleanupEvidence{SnapshotStatus: "DELETING", SnapshotError: true, JobStatus: "PENDING"}, "pending", "queued"},
		{"retry running", cleanupEvidence{SnapshotStatus: "DELETING", SnapshotError: true, JobStatus: "RUNNING"}, "in_progress", ""},
		{"deleting", cleanupEvidence{SnapshotStatus: "DELETING"}, "in_progress", ""},
		{"tombstone failure", cleanupEvidence{SnapshotStatus: "DELETED", SnapshotError: true}, "failed", "cleanup_failed"},
		{"failed job", cleanupEvidence{JobStatus: "FAILED"}, "failed", "cleanup_failed"},
		{"orphan replica", cleanupEvidence{DeferredAt: &now}, "pending", "node_unreachable"},
		{"job success alone", cleanupEvidence{JobStatus: "READY"}, "unknown", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.evidence.status("snap-test")
			require.Equal(t, "snap-test", got.SnapshotID)
			require.Equal(t, tc.status, got.Status)
			require.Equal(t, tc.reason, got.Reason)
		})
	}
	got := cleanupEvidence{SnapshotStatus: "DELETED", SnapshotAt: &older, JobAt: &now, RefCount: 2}.status("snap-test")
	require.EqualValues(t, 2, got.RemainingReferences)
	require.Equal(t, &now, got.UpdatedAt)
}
