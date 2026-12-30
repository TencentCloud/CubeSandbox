// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"
)

// SnapshotCleanupStatus exposes only operational state, never backend errors.
type SnapshotCleanupStatus struct {
	SnapshotID          string     `json:"snapshotID"`
	Status              string     `json:"status"`
	Reason              string     `json:"reason,omitempty"`
	RemainingReferences int64      `json:"remainingReferences"`
	UpdatedAt           *time.Time `json:"updatedAt,omitempty"`
}

type cleanupEvidence struct {
	SnapshotStatus string
	SnapshotError  bool
	SnapshotAt     *time.Time
	JobStatus      string
	JobAt          *time.Time
	RefCount       int64
	DeferredAt     *time.Time
}

// Read one consistent view without locking or writing lifecycle records.
// The reference count always supplies one row, even after metadata removal.
//
// CubeMaster schema contract covered by TestSnapshotCleanupLookup:
//   - snapshot and snapshot_runtime_active share snapshot_id. Check last_error
//     only for snapshot status DELETING or DELETED.
//   - Match template_image_job by template_id and operation SNAPSHOT_DELETE.
//     Use the highest attempt_no and its status (PENDING, RUNNING, FAILED).
//   - As in CubeMaster's orphan sweep, ignore cleanup_required replicas if
//     a live template_definition has the same template_id.
//   - Filter snapshots, jobs and definitions by deleted_at. Take the latest
//     updated_at across the snapshot, job and replica.
const snapshotCleanupQuery = `
SELECT b.ref_count, COALESCE(s.status, '') AS snapshot_status,
       COALESCE(s.last_error, '') <> '' AS snapshot_error, s.updated_at AS snapshot_at,
       COALESCE(j.status, '') AS job_status, j.updated_at AS job_at, r.updated_at AS deferred_at
FROM (SELECT COUNT(*) AS ref_count FROM t_cube_snapshot_runtime_active WHERE snapshot_id = ?) b
LEFT JOIN t_cube_snapshot s ON s.snapshot_id = ? AND s.deleted_at IS NULL
LEFT JOIN (
    SELECT status, updated_at FROM t_cube_template_image_job
    WHERE template_id = ? AND operation = 'SNAPSHOT_DELETE' AND deleted_at IS NULL
    ORDER BY attempt_no DESC LIMIT 1
) j ON TRUE
LEFT JOIN (
    SELECT updated_at FROM t_cube_template_replica
    WHERE template_id = ? AND cleanup_required = TRUE
      AND NOT EXISTS (SELECT 1 FROM t_cube_template_definition WHERE template_id = ? AND deleted_at IS NULL)
    ORDER BY updated_at DESC LIMIT 1
) r ON TRUE`

// SnapshotCleanup returns the available evidence for a single snapshot ID.
func (s *Store) SnapshotCleanup(ctx context.Context, id string) (SnapshotCleanupStatus, error) {
	var evidence cleanupEvidence
	if err := s.db.WithContext(ctx).Raw(snapshotCleanupQuery, id, id, id, id, id).Scan(&evidence).Error; err != nil {
		return SnapshotCleanupStatus{}, err
	}
	return evidence.status(id), nil
}

func (e cleanupEvidence) status(id string) SnapshotCleanupStatus {
	out := SnapshotCleanupStatus{SnapshotID: id, Status: "unknown", RemainingReferences: e.RefCount}
	if e.SnapshotStatus != "" && e.SnapshotStatus != "DELETING" && e.SnapshotStatus != "DELETED" {
		return out
	}
	// A missing snapshot and job are normal after deletion. Only an orphan
	// replica still links deferred work to the snapshot at that point.
	if e.SnapshotStatus == "" && e.DeferredAt == nil && e.JobStatus == "" {
		return out
	}
	out.UpdatedAt = e.SnapshotAt
	for _, ts := range []*time.Time{e.JobAt, e.DeferredAt} {
		if ts != nil && (out.UpdatedAt == nil || ts.After(*out.UpdatedAt)) {
			out.UpdatedAt = ts
		}
	}
	switch {
	case e.RefCount > 0:
		out.Status, out.Reason = "pending", "active_references"
	case e.JobStatus == "RUNNING":
		out.Status = "in_progress"
	case e.JobStatus == "PENDING":
		out.Status, out.Reason = "pending", "queued"
	case e.JobStatus == "FAILED" || e.SnapshotError:
		out.Status, out.Reason = "failed", "cleanup_failed"
	case e.DeferredAt != nil:
		out.Status, out.Reason = "pending", "node_unreachable"
	case e.SnapshotStatus == "DELETING":
		out.Status = "in_progress"
	case e.SnapshotStatus == "DELETED":
		out.Status, out.Reason = "pending", "queued"
	}
	return out
}
