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

// priorToRootfsBlob is the version immediately before
// 20261212110000_rootfs_blob, so DownTo it removes only this migration's
// columns and tables.
const priorToRootfsBlob int64 = 20261212100000

func TestRun_RootfsBlobMySQL(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()
	testRootfsBlobMigration(t, db, "mysql", testSessionLocker())
}

func TestRootfsBlobPostgres(t *testing.T) {
	env := newPostgres(t)
	defer env.teardown()
	db := openPGDB(t, env.dsn)
	defer db.Close()
	testRootfsBlobMigration(t, db, "postgres", pgTestSessionLocker())
}

func testRootfsBlobMigration(t *testing.T, db *sql.DB, dialect string, locker lock.SessionLocker) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := migrate.Run(ctx, db, dialect, locker); err != nil {
		t.Fatalf("migrate.Run (to HEAD): %v", err)
	}
	assertRootfsBlobSchemaPresent(ctx, t, db, dialect)

	// A row inserted without the new columns (as a pre-migration row, or a
	// test not naming them) must land on the documented defaults.
	insertArtifact := "INSERT INTO t_cube_rootfs_artifact (artifact_id, template_spec_fingerprint) VALUES (?, ?)"
	selectArtifact := "SELECT rootfs_format, rootfs_manifest_digest, rootfs_manifest FROM t_cube_rootfs_artifact WHERE artifact_id = ?"
	if dialect == "postgres" {
		insertArtifact = "INSERT INTO t_cube_rootfs_artifact (artifact_id, template_spec_fingerprint) VALUES ($1, $2)"
		selectArtifact = "SELECT rootfs_format, rootfs_manifest_digest, rootfs_manifest FROM t_cube_rootfs_artifact WHERE artifact_id = $1"
	}
	const artifactID = "rootfs-blob-probe-old-row"
	if _, err := db.ExecContext(ctx, insertArtifact, artifactID, artifactID); err != nil {
		t.Fatalf("insert legacy-shaped artifact row: %v", err)
	}
	var format, digest string
	var manifest sql.NullString
	if err := db.QueryRowContext(ctx, selectArtifact, artifactID).Scan(&format, &digest, &manifest); err != nil {
		t.Fatalf("select artifact row: %v", err)
	}
	if format != "ext4" {
		t.Errorf("rootfs_format = %q, want ext4", format)
	}
	if digest != "" {
		t.Errorf("rootfs_manifest_digest = %q, want empty", digest)
	}
	if manifest.Valid {
		t.Errorf("rootfs_manifest = %q, want NULL", manifest.String)
	}

	assertRootfsBlobUniqueConstraints(ctx, t, db, dialect)

	if err := migrate.DownTo(ctx, db, dialect, locker, priorToRootfsBlob); err != nil {
		t.Fatalf("migrate.DownTo(%d): %v", priorToRootfsBlob, err)
	}
	assertRootfsBlobSchemaAbsent(ctx, t, db, dialect)

	if err := migrate.Run(ctx, db, dialect, locker); err != nil {
		t.Fatalf("migrate.Run (re-apply): %v", err)
	}
	assertRootfsBlobSchemaPresent(ctx, t, db, dialect)

	// Idempotent re-run at HEAD must not fail or duplicate anything.
	if err := migrate.Run(ctx, db, dialect, locker); err != nil {
		t.Fatalf("migrate.Run (idempotent re-run at HEAD): %v", err)
	}
	assertRootfsBlobSchemaPresent(ctx, t, db, dialect)
}

func assertRootfsBlobUniqueConstraints(ctx context.Context, t *testing.T, db *sql.DB, dialect string) {
	t.Helper()
	insertBlob := "INSERT INTO t_cube_rootfs_blob (blob_key) VALUES (?)"
	insertArtifactBlob := "INSERT INTO t_cube_rootfs_artifact_blob (artifact_id, blob_index, blob_key) VALUES (?, ?, ?)"
	if dialect == "postgres" {
		insertBlob = "INSERT INTO t_cube_rootfs_blob (blob_key) VALUES ($1)"
		insertArtifactBlob = "INSERT INTO t_cube_rootfs_artifact_blob (artifact_id, blob_index, blob_key) VALUES ($1, $2, $3)"
	}
	const blobKey = "meta/rootfs-blob-uniq-probe"
	if _, err := db.ExecContext(ctx, insertBlob, blobKey); err != nil {
		t.Fatalf("insert first blob: %v", err)
	}
	if _, err := db.ExecContext(ctx, insertBlob, blobKey); err == nil {
		t.Fatalf("expected UNIQUE violation inserting a duplicate blob_key %q", blobKey)
	}

	const artifactID = "rootfs-artifact-blob-uniq-probe"
	if _, err := db.ExecContext(ctx, insertArtifactBlob, artifactID, 0, blobKey); err != nil {
		t.Fatalf("insert first artifact-blob link: %v", err)
	}
	if _, err := db.ExecContext(ctx, insertArtifactBlob, artifactID, 0, blobKey); err == nil {
		t.Fatalf("expected UNIQUE violation inserting a duplicate (artifact_id, blob_index) (%q, 0)", artifactID)
	}
	// A different blob_index for the same artifact must still be allowed.
	if _, err := db.ExecContext(ctx, insertArtifactBlob, artifactID, 1, blobKey); err != nil {
		t.Fatalf("insert second artifact-blob link at a different index: %v", err)
	}
}

func assertRootfsBlobSchemaPresent(ctx context.Context, t *testing.T, db *sql.DB, dialect string) {
	t.Helper()
	for _, col := range []string{"rootfs_format", "rootfs_manifest", "rootfs_manifest_digest"} {
		if !columnExists(ctx, t, db, dialect, "t_cube_rootfs_artifact", col) {
			t.Errorf("t_cube_rootfs_artifact: missing column %q", col)
		}
	}
	if !tableExists(ctx, t, db, dialect, "t_cube_rootfs_blob") {
		t.Error("missing table t_cube_rootfs_blob")
	}
	if !tableExists(ctx, t, db, dialect, "t_cube_rootfs_artifact_blob") {
		t.Error("missing table t_cube_rootfs_artifact_blob")
	}
	if !indexExists(ctx, t, db, dialect, "t_cube_rootfs_blob", "uniq_rootfs_blob_key") {
		t.Error("t_cube_rootfs_blob: missing index uniq_rootfs_blob_key")
	}
	if !indexExists(ctx, t, db, dialect, "t_cube_rootfs_artifact_blob", "uniq_rootfs_artifact_blob_index") {
		t.Error("t_cube_rootfs_artifact_blob: missing index uniq_rootfs_artifact_blob_index")
	}
}

func assertRootfsBlobSchemaAbsent(ctx context.Context, t *testing.T, db *sql.DB, dialect string) {
	t.Helper()
	for _, col := range []string{"rootfs_format", "rootfs_manifest", "rootfs_manifest_digest"} {
		if columnExists(ctx, t, db, dialect, "t_cube_rootfs_artifact", col) {
			t.Errorf("t_cube_rootfs_artifact: column %q still exists after DownTo", col)
		}
	}
	if tableExists(ctx, t, db, dialect, "t_cube_rootfs_blob") {
		t.Error("t_cube_rootfs_blob still exists after DownTo")
	}
	if tableExists(ctx, t, db, dialect, "t_cube_rootfs_artifact_blob") {
		t.Error("t_cube_rootfs_artifact_blob still exists after DownTo")
	}
}

func columnExists(ctx context.Context, t *testing.T, db *sql.DB, dialect, table, column string) bool {
	t.Helper()
	var n int
	var err error
	if dialect == "postgres" {
		err = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM information_schema.columns
			 WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`, table, column).Scan(&n)
	} else {
		err = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
			 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`, table, column).Scan(&n)
	}
	if err != nil {
		t.Fatalf("query column %s.%s: %v", table, column, err)
	}
	return n > 0
}

func tableExists(ctx context.Context, t *testing.T, db *sql.DB, dialect, table string) bool {
	t.Helper()
	var n int
	var err error
	if dialect == "postgres" {
		err = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM information_schema.tables
			 WHERE table_schema = current_schema() AND table_name = $1`, table).Scan(&n)
	} else {
		err = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
			 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table).Scan(&n)
	}
	if err != nil {
		t.Fatalf("query table %s: %v", table, err)
	}
	return n > 0
}

func indexExists(ctx context.Context, t *testing.T, db *sql.DB, dialect, table, index string) bool {
	t.Helper()
	var n int
	var err error
	if dialect == "postgres" {
		err = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM pg_indexes
			 WHERE schemaname = current_schema() AND tablename = $1 AND indexname = $2`, table, index).Scan(&n)
	} else {
		err = db.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT INDEX_NAME) FROM INFORMATION_SCHEMA.STATISTICS
			 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?`, table, index).Scan(&n)
	}
	if err != nil {
		t.Fatalf("query index %s on %s: %v", index, table, err)
	}
	return n > 0
}
