// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
)

func TestSnapshotCleanupLookup(t *testing.T) {
	t.Run(engineMySQL, func(t *testing.T) {
		env := newMySQLTestStore(t)
		defer env.teardown()
		checkSnapshotCleanup(t, env.store)
	})
	t.Run(enginePostgres, func(t *testing.T) {
		env := newPostgresTestStore(t)
		defer env.teardown()
		checkSnapshotCleanup(t, env.store)
	})
}

func checkSnapshotCleanup(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		require.NoError(t, s.DB().Exec(query, args...).Error)
	}
	check := func(status, reason string, refs int64) {
		t.Helper()
		got, err := s.SnapshotCleanup(ctx, "snap-test")
		require.NoError(t, err)
		require.Equal(t, status, got.Status)
		require.Equal(t, reason, got.Reason)
		require.Equal(t, refs, got.RemainingReferences)
		if status != "unknown" {
			require.NotNil(t, got.UpdatedAt)
		}
	}
	check("unknown", "", 0)
	exec(`INSERT INTO t_cube_snapshot (snapshot_id, status, request_json, cleanup_artifact_ids_json, updated_at)
	      VALUES ('snap-test', 'DELETED', '{}', '', CURRENT_TIMESTAMP)`)
	exec(`INSERT INTO t_cube_snapshot_runtime_active (snapshot_id,sandbox_id)
	      VALUES ('snap-test','a'), ('snap-test','b'), ('snap-other','c')`)
	check("pending", "active_references", 2)
	exec(`DELETE FROM t_cube_snapshot_runtime_active WHERE snapshot_id = 'snap-test'`)
	check("pending", "queued", 0)
	exec(`UPDATE t_cube_snapshot SET last_error = '/private/backend' WHERE snapshot_id = 'snap-test'`)
	check("failed", "cleanup_failed", 0)
	exec(`UPDATE t_cube_snapshot SET status = 'DELETING' WHERE snapshot_id = 'snap-test'`)
	exec(`INSERT INTO t_cube_template_image_job (job_id, request_id, template_id, attempt_no, operation, status)
	      VALUES ('old', 'req-old', 'snap-test', 1, 'SNAPSHOT_DELETE', 'FAILED'),
	             ('retry', 'req-retry', 'snap-test', 2, 'SNAPSHOT_DELETE', 'PENDING'),
	             ('other', 'req-other', 'snap-test', 3, 'SNAPSHOT_CREATE', 'FAILED')`)
	check("pending", "queued", 0)
	exec(`UPDATE t_cube_template_image_job SET status = 'RUNNING' WHERE job_id = 'retry'`)
	check("in_progress", "", 0)
	exec(`INSERT INTO t_cube_template_replica (template_id,node_id,cleanup_required)
	      VALUES ('snap-test','offline',TRUE), ('snap-other','other',TRUE)`)
	exec(`DELETE FROM t_cube_snapshot WHERE snapshot_id = 'snap-test'`)
	exec(`DELETE FROM t_cube_template_image_job WHERE template_id = 'snap-test'`)
	check("pending", "node_unreachable", 0)
	exec(`DELETE FROM t_cube_template_replica WHERE template_id = 'snap-test'`)
	check("unknown", "", 0)
	exec(`INSERT INTO t_cube_template_definition (template_id,request_json) VALUES ('snap-test','{}')`)
	exec(`INSERT INTO t_cube_template_replica (template_id,node_id,cleanup_required) VALUES ('snap-test','redo',TRUE)`)
	check("unknown", "", 0)
	exec(`UPDATE t_cube_template_definition SET deleted_at = CURRENT_TIMESTAMP WHERE template_id = 'snap-test'`)
	check("pending", "node_unreachable", 0)
}
