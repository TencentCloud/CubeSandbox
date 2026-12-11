// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package migrate_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/pressly/goose/v3/lock"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/migrate"
)

// priorToPauseRootfsArtifact is the version immediately before
// 20261212100000_pause_rootfs_artifact, so DownTo it removes only that
// migration's column and index.
const priorToPauseRootfsArtifact int64 = 20261130073146

func TestRun_PauseRootfsArtifactMySQL(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()
	testPauseRootfsArtifactMigration(t, db, "mysql", testSessionLocker())
}

func TestPauseRootfsArtifactPostgres(t *testing.T) {
	env := newPostgres(t)
	defer env.teardown()
	db := openPGDB(t, env.dsn)
	defer db.Close()
	testPauseRootfsArtifactMigration(t, db, "postgres", pgTestSessionLocker())
}

func testPauseRootfsArtifactMigration(t *testing.T, db *sql.DB, dialect string, locker lock.SessionLocker) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := migrate.Run(ctx, db, dialect, locker); err != nil {
		t.Fatalf("migrate.Run (to HEAD): %v", err)
	}
	assertPauseRootfsArtifactColumnPresent(ctx, t, db, dialect)

	insert := "INSERT INTO t_cube_pause_snapshot (snapshot_id, sandbox_id, node_id) VALUES (?, ?, ?)"
	selectCol := "SELECT rootfs_artifact_id FROM t_cube_pause_snapshot WHERE snapshot_id = ?"
	if dialect == "postgres" {
		insert = "INSERT INTO t_cube_pause_snapshot (snapshot_id, sandbox_id, node_id) VALUES ($1, $2, $3)"
		selectCol = "SELECT rootfs_artifact_id FROM t_cube_pause_snapshot WHERE snapshot_id = $1"
	}
	const (
		snapID    = "snap-pause-rootfs-probe"
		sandboxID = "sb-pause-rootfs-probe"
	)
	if _, err := db.ExecContext(ctx, insert, snapID, sandboxID, "node-1"); err != nil {
		t.Fatalf("insert legacy-shaped row (no rootfs_artifact_id): %v", err)
	}
	var got sql.NullString
	if err := db.QueryRowContext(ctx, selectCol, snapID).Scan(&got); err != nil {
		t.Fatalf("select rootfs_artifact_id: %v", err)
	}
	if got.Valid {
		t.Fatalf("rootfs_artifact_id = %q, want NULL (column default) for a row inserted without it", got.String)
	}

	if err := migrate.DownTo(ctx, db, dialect, locker, priorToPauseRootfsArtifact); err != nil {
		t.Fatalf("migrate.DownTo(%d): %v", priorToPauseRootfsArtifact, err)
	}
	assertPauseRootfsArtifactColumnAbsent(ctx, t, db, dialect)

	if err := migrate.Run(ctx, db, dialect, locker); err != nil {
		t.Fatalf("migrate.Run (re-apply, idempotent/re-entrant): %v", err)
	}
	assertPauseRootfsArtifactColumnPresent(ctx, t, db, dialect)

	// Re-running at HEAD must not fail or duplicate the column/index.
	if err := migrate.Run(ctx, db, dialect, locker); err != nil {
		t.Fatalf("migrate.Run (idempotent re-run at HEAD): %v", err)
	}
	assertPauseRootfsArtifactColumnPresent(ctx, t, db, dialect)
}

func assertPauseRootfsArtifactColumnPresent(ctx context.Context, t *testing.T, db *sql.DB, dialect string) {
	t.Helper()
	nullable, ok := pauseRootfsArtifactColumnInfo(ctx, t, db, dialect)
	if !ok {
		t.Fatalf("t_cube_pause_snapshot.rootfs_artifact_id: column missing")
	}
	if !nullable {
		t.Fatalf("t_cube_pause_snapshot.rootfs_artifact_id: must be nullable")
	}
	if !pauseRootfsArtifactIndexExists(ctx, t, db, dialect) {
		t.Fatalf("t_cube_pause_snapshot: missing index idx_pause_snapshot_rootfs_artifact")
	}
}

func assertPauseRootfsArtifactColumnAbsent(ctx context.Context, t *testing.T, db *sql.DB, dialect string) {
	t.Helper()
	if _, ok := pauseRootfsArtifactColumnInfo(ctx, t, db, dialect); ok {
		t.Fatalf("t_cube_pause_snapshot.rootfs_artifact_id: still exists after DownTo")
	}
	if pauseRootfsArtifactIndexExists(ctx, t, db, dialect) {
		t.Fatalf("t_cube_pause_snapshot: idx_pause_snapshot_rootfs_artifact still exists after DownTo")
	}
}

func pauseRootfsArtifactColumnInfo(ctx context.Context, t *testing.T, db *sql.DB, dialect string) (nullable, ok bool) {
	t.Helper()
	if dialect == "postgres" {
		var isNullable string
		err := db.QueryRowContext(ctx, `
			SELECT is_nullable FROM information_schema.columns
			 WHERE table_schema = current_schema() AND table_name = 't_cube_pause_snapshot' AND column_name = 'rootfs_artifact_id'`).
			Scan(&isNullable)
		if err == sql.ErrNoRows {
			return false, false
		}
		if err != nil {
			t.Fatalf("query postgres column info: %v", err)
		}
		return isNullable == "YES", true
	}
	var isNullable string
	err := db.QueryRowContext(ctx, `
		SELECT IS_NULLABLE FROM INFORMATION_SCHEMA.COLUMNS
		 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 't_cube_pause_snapshot' AND COLUMN_NAME = 'rootfs_artifact_id'`).
		Scan(&isNullable)
	if err == sql.ErrNoRows {
		return false, false
	}
	if err != nil {
		t.Fatalf("query mysql column info: %v", err)
	}
	return isNullable == "YES", true
}

func pauseRootfsArtifactIndexExists(ctx context.Context, t *testing.T, db *sql.DB, dialect string) bool {
	t.Helper()
	if dialect == "postgres" {
		var n int
		if err := db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM pg_indexes
			 WHERE schemaname = current_schema() AND tablename = 't_cube_pause_snapshot'
			   AND indexname = 'idx_pause_snapshot_rootfs_artifact'`).Scan(&n); err != nil {
			t.Fatalf("query postgres index: %v", err)
		}
		return n > 0
	}
	var n int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT INDEX_NAME) FROM INFORMATION_SCHEMA.STATISTICS
		 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 't_cube_pause_snapshot'
		   AND INDEX_NAME = 'idx_pause_snapshot_rootfs_artifact'`).Scan(&n); err != nil {
		t.Fatalf("query mysql index: %v", err)
	}
	return n > 0
}
