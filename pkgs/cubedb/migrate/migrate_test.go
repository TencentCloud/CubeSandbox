// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package migrate_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3/lock"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/migrate"
)

// newMySQL / openDB are thin aliases over the shared dockertest fixture
// (dockertest_fixture_test.go) so existing call sites stay readable.
func newMySQL(t *testing.T) *dbTestEnv { return newMySQLEnv(t) }

func openDB(t *testing.T, dsn string) *sql.DB {
	return openMySQLDB(t, dsn)
}

// testSessionLocker stamps every Run with a clearly-named global lock so
// production and tests do not accidentally collide on the same name.
func testSessionLocker() lock.SessionLocker {
	return &mysqlTestLocker{name: "cubemaster_dao_migrate_test_global", timeout: 30}
}

type mysqlTestLocker struct {
	name    string
	timeout int
}

func (l *mysqlTestLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", l.name, l.timeout).Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return fmt.Errorf("failed to acquire test lock %q (got=%v valid=%v)", l.name, got.Int64, got.Valid)
	}
	return nil
}

func (l *mysqlTestLocker) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "DO RELEASE_LOCK(?)", l.name)
	return err
}

// TestRun_Fresh validates the empty-database path: every migration runs
// from scratch and lands on the HEAD schema.
func TestRun_Fresh(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("migrate.Run (fresh): %v", err)
	}
	assertHeadSchema(t, db)
	assertSandboxSpecSupplementaryRoundTrip(ctx, t, db)
	assertLegacyPauseSnapshotInsert(ctx, t, db)
	assertLegacySnapshotInsert(ctx, t, db)
	assertLegacyReplicaInsert(ctx, t, db)
}

func assertLegacyReplicaInsert(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(ctx, "INSERT INTO t_cube_template_replica (template_id,node_id) VALUES ('tpl-legacy-writer','node-a')"); err != nil {
		t.Fatal(err)
	}
	var facts, mt string
	if err := db.QueryRowContext(ctx, "SELECT origin_host_facts_json,origin_machine_type FROM t_cube_template_replica WHERE template_id='tpl-legacy-writer'").Scan(&facts, &mt); err != nil {
		t.Fatal(err)
	}
	if facts != "" || mt != "" {
		t.Fatalf("unexpected defaults for legacy writer: %q %q", facts, mt)
	}
}

// assertLegacyPauseSnapshotInsert simulates an old CubeMaster replica during a
// rolling upgrade: INSERT omits origin_machine_type and must still succeed and
// read back as an empty non-NULL string.
func assertLegacyPauseSnapshotInsert(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO t_cube_pause_snapshot
		(snapshot_id, sandbox_id, node_id, node_ip, instance_type, status, backend, remote_status)
		VALUES ('snap-legacy-pause-writer', 'sb-legacy-pause-writer', 'node-1', 'node-ip', 'cubebox', 'READY', 'xfs', '')`); err != nil {
		t.Fatalf("legacy pause snapshot insert: %v", err)
	}
	var mt string
	if err := db.QueryRowContext(ctx,
		`SELECT origin_machine_type FROM t_cube_pause_snapshot WHERE snapshot_id = 'snap-legacy-pause-writer'`,
	).Scan(&mt); err != nil {
		t.Fatalf("select legacy pause snapshot: %v", err)
	}
	if mt != "" {
		t.Fatalf("origin_machine_type = %q, want empty", mt)
	}
}

// assertLegacySnapshotInsert simulates an old CubeMaster replica during a
// rolling upgrade: INSERT omits origin_machine_type and must still succeed and
// read back as an empty non-NULL string.
func assertLegacySnapshotInsert(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO t_cube_snapshot
		(snapshot_id, request_json, cleanup_artifact_ids_json)
		VALUES ('snap-legacy-snapshot-writer', '{}', '')`); err != nil {
		t.Fatalf("legacy snapshot insert: %v", err)
	}
	var mt string
	if err := db.QueryRowContext(ctx,
		`SELECT origin_machine_type FROM t_cube_snapshot WHERE snapshot_id = 'snap-legacy-snapshot-writer'`,
	).Scan(&mt); err != nil {
		t.Fatalf("select legacy snapshot: %v", err)
	}
	if mt != "" {
		t.Fatalf("origin_machine_type = %q, want empty", mt)
	}
}

// TestRun_UpgradeFromV022 is the upgrade-path test: manually create
// the v0.2.2 baseline (no goose_db_version yet),
// seed legacy rows, then run migrate.Run. This proves the data normalize
// step is honoured before the UNIQUE (request_id, operation) index is
// added — exactly the path that breaks for real 0.2.2 users.
func TestRun_UpgradeFromV022(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Build the v0.2.2 schema by directly running the baseline file. We
	// extract a minimal subset that matters for the legacy rows: the
	// template_image_job table. (The rest of the baseline is exercised
	// by TestRun_Fresh.)
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS t_cube_template_image_job (
  id bigint unsigned NOT NULL AUTO_INCREMENT,
  job_id varchar(128) NOT NULL,
  template_id varchar(128) NOT NULL DEFAULT '',
  request_id varchar(128) NOT NULL DEFAULT '',
  attempt_no int NOT NULL DEFAULT 1,
  retry_of_job_id varchar(128) NOT NULL DEFAULT '',
  operation varchar(32) NOT NULL DEFAULT '',
  redo_mode varchar(32) NOT NULL DEFAULT '',
  redo_scope_json mediumtext,
  resume_phase varchar(64) NOT NULL DEFAULT '',
  node_id varchar(128) NOT NULL DEFAULT '',
  node_ip varchar(256) NOT NULL DEFAULT '',
  snapshot_path varchar(1024) NOT NULL DEFAULT '',
  artifact_id varchar(128) NOT NULL DEFAULT '',
  template_spec_fingerprint varchar(128) NOT NULL DEFAULT '',
  source_image_ref varchar(1024) NOT NULL DEFAULT '',
  source_image_digest varchar(256) NOT NULL DEFAULT '',
  writable_layer_size varchar(64) NOT NULL DEFAULT '',
  instance_type varchar(64) NOT NULL DEFAULT '',
  network_type varchar(64) NOT NULL DEFAULT '',
  status varchar(32) NOT NULL DEFAULT '',
  phase varchar(64) NOT NULL DEFAULT '',
  progress int NOT NULL DEFAULT 0,
  error_message text,
  expected_node_count int NOT NULL DEFAULT 0,
  ready_node_count int NOT NULL DEFAULT 0,
  failed_node_count int NOT NULL DEFAULT 0,
  template_status varchar(32) NOT NULL DEFAULT '',
  artifact_status varchar(32) NOT NULL DEFAULT '',
  request_json mediumtext,
  result_json mediumtext,
  created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  deleted_at datetime DEFAULT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY idx_template_image_job_id (job_id),
  UNIQUE KEY idx_template_image_template_attempt (template_id,attempt_no),
  KEY idx_template_image_request_id (request_id),
  KEY idx_template_image_status (status),
  KEY idx_template_image_template_status (template_id,status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb3`); err != nil {
		t.Fatalf("create v0.2.2 template_image_job: %v", err)
	}

	// Seed legacy rows: same empty request_id, different job_id. The Go-
	// side normalizer used to set request_id = 'legacy-' + job_id, which
	// is exactly what migration 0001 step (C) replicates in SQL.
	// Five legacy rows with empty request_id and operation, one per
	// branch of the CASE in 0002 step (C.2):
	//   - job-a / job-c : CREATE (source ref, no retry, no node)
	//   - job-b         : COMMIT (node, no source ref)
	//   - job-d         : REDO   (source ref AND retry_of_job_id set)
	//   - job-e         : LEGACY (everything empty -> fallback ELSE branch)
	// Distinct (template_id, attempt_no) so the existing v0.2.2 UNIQUE
	// index does not reject the seed inserts.
	if _, err := db.ExecContext(ctx, `INSERT INTO t_cube_template_image_job
		(job_id, template_id, attempt_no, source_image_ref, node_id, retry_of_job_id)
		VALUES
		  ('job-a', 'tpl-1', 1, 'registry.io/img@sha256:aaa', '',       ''),
		  ('job-b', 'tpl-1', 2, '',                          'node-1', ''),
		  ('job-c', 'tpl-2', 1, 'registry.io/img@sha256:aaa', '',       ''),
		  ('job-d', 'tpl-2', 2, 'registry.io/img@sha256:bbb', '',       'job-a'),
		  ('job-e', 'tpl-3', 1, '',                          '',       '')`); err != nil {
		t.Fatalf("seed legacy rows: %v", err)
	}

	// Now run the full migration suite (baseline 0000 will no-op on
	// the existing table thanks to IF NOT EXISTS, then 0001 will add
	// the new columns/indexes and run the normalize step).
	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("migrate.Run (upgrade): %v", err)
	}

	// Assert the data normalize ran: each legacy row got a unique
	// request_id matching 'legacy-' + job_id.
	rows, err := db.QueryContext(ctx,
		`SELECT job_id, request_id, operation FROM t_cube_template_image_job ORDER BY job_id`)
	if err != nil {
		t.Fatalf("select normalized rows: %v", err)
	}
	defer rows.Close()
	got := map[string][2]string{}
	for rows.Next() {
		var jobID, requestID, op string
		if err := rows.Scan(&jobID, &requestID, &op); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got[jobID] = [2]string{requestID, op}
	}
	want := map[string][2]string{
		"job-a": {"legacy-job-a", "CREATE"}, // source ref present, no retry
		"job-b": {"legacy-job-b", "COMMIT"}, // node id present, no source ref
		"job-c": {"legacy-job-c", "CREATE"},
		"job-d": {"legacy-job-d", "REDO"},   // source ref + retry_of_job_id
		"job-e": {"legacy-job-e", "LEGACY"}, // ELSE branch fallback
	}
	for jobID, expected := range want {
		actual, ok := got[jobID]
		if !ok {
			t.Errorf("missing row for %s", jobID)
			continue
		}
		if actual != expected {
			t.Errorf("%s: got %v, want %v", jobID, actual, expected)
		}
	}

	// Assert the UNIQUE (request_id, operation) index is now enforceable.
	if _, err := db.ExecContext(ctx, `INSERT INTO t_cube_template_image_job
		(job_id, template_id, request_id, operation, source_image_ref)
		VALUES ('dup-1', 'tpl-3', 'legacy-job-a', 'CREATE', 'x')`); err == nil {
		t.Errorf("expected UNIQUE (request_id, operation) violation, got nil")
	}

	assertHeadSchema(t, db)
}

func TestRun_RerunsAfterVersionMissingAtHeadSchema(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("initial migrate.Run: %v", err)
	}
	// 0002 is frozen and still ADD IF MISSING the unused retain column on
	// t_cube_template_definition. 20260902140000 drops that dead column
	// (never written or read). Replaying 0002 without also replaying the
	// drop would reintroduce retain and fail assertHeadSchema.
	if _, err := db.ExecContext(ctx, `DELETE FROM goose_db_version WHERE version_id IN (2, 20260902140000)`); err != nil {
		t.Fatalf("delete version 2 and drop-retain: %v", err)
	}
	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("rerun migrate.Run at HEAD schema without version 2: %v", err)
	}
	assertHeadSchema(t, db)
}

func TestRun_ContinuesFromPartialV022ToHeadDDL(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("initial migrate.Run: %v", err)
	}
	if err := migrate.DownTo(ctx, db, "mysql", testSessionLocker(), 1); err != nil {
		t.Fatalf("migrate.DownTo(1): %v", err)
	}

	partialDDL := []string{
		`ALTER TABLE t_cube_template_image_job ADD COLUMN sandbox_id varchar(128) NOT NULL DEFAULT '' COMMENT 'sandbox id for snapshot operations' AFTER request_id`,
		`ALTER TABLE t_cube_template_image_job ADD INDEX idx_template_image_sandbox_status (sandbox_id, status)`,
		`ALTER TABLE t_cube_template_definition ADD COLUMN kind varchar(32) NOT NULL DEFAULT 'template' COMMENT 'template kind' AFTER status`,
		`ALTER TABLE t_cube_template_definition ADD INDEX idx_template_kind_status (kind, status)`,
		`ALTER TABLE t_cube_template_replica DROP COLUMN snapshot_path`,
		`CREATE TABLE IF NOT EXISTS t_cube_sandbox_spec (
			id bigint unsigned NOT NULL AUTO_INCREMENT,
			sandbox_id varchar(128) NOT NULL COMMENT 'sandbox id',
			template_id varchar(128) NOT NULL DEFAULT '' COMMENT 'base template id at create time',
			instance_type varchar(64) NOT NULL DEFAULT '' COMMENT 'instance type',
			network_type varchar(64) NOT NULL DEFAULT '' COMMENT 'network type',
			host_id varchar(128) NOT NULL DEFAULT '' COMMENT 'host id where sandbox runs',
			host_ip varchar(64) NOT NULL DEFAULT '' COMMENT 'host ip where sandbox runs',
			request_json mediumtext NOT NULL COMMENT 'canonical create request json',
			backfilled tinyint(1) NOT NULL DEFAULT 0 COMMENT 'whether spec was reconstructed from base template (override-lossy)',
			created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
			deleted_at datetime DEFAULT NULL,
			PRIMARY KEY (id),
			UNIQUE KEY idx_sandbox_spec_sandbox_id (sandbox_id),
			KEY idx_sandbox_spec_template_id (template_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb3`,
	}
	for _, stmt := range partialDDL {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("apply partial DDL %q: %v", stmt, err)
		}
	}

	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("migrate.Run from partial DDL: %v", err)
	}
	assertHeadSchema(t, db)
}

// TestRun_FingerprintDetectsContentDrift proves the content-fingerprint
// defence: after a clean migrate, tampering with a recorded fingerprint so it
// no longer matches the on-disk content makes the next Run fail loudly (instead
// of goose silently skipping), and the escape-hatch env var bypasses the check.
func TestRun_FingerprintDetectsContentDrift(t *testing.T) {
	env := newMySQL(t)
	defer env.teardown()
	db := openDB(t, env.dsn)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("initial migrate.Run: %v", err)
	}

	// The fingerprint table must have been populated for applied versions.
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM t_cubemaster_migration_fingerprint`).Scan(&n); err != nil {
		t.Fatalf("count fingerprints: %v", err)
	}
	if n == 0 {
		t.Fatal("expected fingerprints to be recorded after fresh migrate")
	}

	// Simulate "version 2 was applied with different content than what is now on
	// disk" by corrupting the stored hash for an applied version.
	res, err := db.ExecContext(ctx,
		`UPDATE t_cubemaster_migration_fingerprint SET sha256 = ? WHERE version = 2`,
		"0000000000000000000000000000000000000000000000000000000000000000")
	if err != nil {
		t.Fatalf("corrupt fingerprint: %v", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("RowsAffected: %v", err)
	}
	if affected != 1 {
		t.Fatalf("expected to corrupt exactly 1 fingerprint row, got %d", affected)
	}

	// Next Run must fail loudly.
	err = migrate.Run(ctx, db, "mysql", testSessionLocker())
	if err == nil {
		t.Fatal("expected fingerprint mismatch error, got nil")
	}
	if !errors.Is(err, migrate.ErrFingerprintMismatch) {
		t.Fatalf("expected fingerprint mismatch error, got: %v", err)
	}

	// The escape hatch lets an operator bypass the check.
	t.Setenv("CUBEMASTER_MIGRATION_SKIP_FINGERPRINT_CHECK", "1")
	if err := migrate.Run(ctx, db, "mysql", testSessionLocker()); err != nil {
		t.Fatalf("migrate.Run with skip env should succeed: %v", err)
	}
}

// assertHeadSchema verifies a set of HEAD-only signals: new tables exist,
// new columns exist, deprecated columns are gone, expected indexes are
// present. The intent is to catch drift between the SQL migrations and
// the Go models without coupling the test to every column name.
func assertHeadSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	type expect struct {
		table   string
		columns []string // must all exist
		absent  []string // must NOT exist
		indexes []string // must all exist (by index name)
	}
	cases := []expect{
		{
			table: "t_cube_template_definition",
			columns: []string{
				"kind", "origin_sandbox_id", "origin_node_id",
				"display_name", "storage_backend",
				"rootfs_size_bytes_at_snapshot",
			},
			absent: []string{"retain"},
			indexes: []string{
				"idx_template_kind_status",
				"idx_snapshot_origin_sandbox",
				"idx_snapshot_origin_node",
				"idx_template_storage_backend",
			},
		},
		{
			table:   "t_cube_template_image_job",
			columns: []string{"sandbox_id", "resource_type", "resource_id"},
			indexes: []string{
				"idx_template_image_sandbox_status",
				"idx_template_image_resource_status",
				"idx_template_image_request_operation",
			},
		},
		{
			table:   "t_cube_template_replica",
			columns: []string{"origin_host_facts_json", "origin_machine_type"},
			absent: []string{
				"snapshot_path", "rootfs_vol", "memory_vol",
				"rootfs_kind", "memory_kind", "rootfs_dev",
				"memory_dev", "meta_dir", "build_rootfs_vol",
			},
			indexes: []string{"idx_template_replica_deleted_at"},
		},
		{
			table:   "t_cube_sandbox_spec",
			columns: []string{"sandbox_id", "request_json", "backfilled", "backend"},
			indexes: []string{
				"idx_sandbox_spec_deleted_at",
				"idx_sandbox_spec_backend",
				"idx_sandbox_spec_host_id",
			},
		},
		{
			table:   "t_cube_instance_info",
			indexes: []string{"idx_instance_info_deleted_at"},
		},
		{
			table:   "t_cube_instance_userdata",
			indexes: []string{"idx_instance_userdata_deleted_at"},
		},
		{
			table:   "t_agenthub_snapshot",
			indexes: []string{"idx_agenthub_snapshot_deleted_at"},
		},
		{
			table: "t_cube_snapshot",
			columns: []string{
				"snapshot_id", "origin_sandbox_id", "origin_node_id",
				"backend", "remote_status", "request_json", "export_uuids",
				"rootfs_capture", "origin_machine_type",
			},
			absent: []string{"retain"},
			indexes: []string{
				"uniq_cube_snapshot_id",
				"idx_cube_snapshot_origin_sandbox",
				"idx_cube_snapshot_backend",
			},
		},
		{
			table: "t_cube_pause_snapshot",
			columns: []string{
				"snapshot_id", "sandbox_id", "node_id", "node_ip",
				"backend", "remote_status", "origin_host_facts_json",
				"origin_machine_type", "export_uuids",
			},
			indexes: []string{
				"uniq_pause_snapshot_id",
				"uniq_pause_sandbox_id",
			},
		},
		{
			table:   "t_cube_cluster_global_egress_policy",
			columns: []string{"scope", "revision", "spec_json", "updated_by"},
			indexes: []string{"uniq_global_egress_scope"},
		},
		{
			table:   "t_cube_snapshot_runtime_ref",
			columns: []string{"snapshot_id", "binding_type", "sandbox_gen"},
		},
		{
			table: "t_cube_snapshot_runtime_active",
			columns: []string{
				"sandbox_id", "binding_type", "snapshot_id",
				"node_id", "node_ip", "memory_vol", "rootfs_vol", "sandbox_gen",
			},
			indexes: []string{
				"idx_snapshot_runtime_active_snapshot",
				"idx_snapshot_runtime_active_node",
				"idx_snapshot_runtime_active_node_ip",
			},
		},
		{
			table:   "t_component_warehouse",
			columns: []string{"object_key"},
			absent:  []string{"rel_path"},
		},
	}
	for _, c := range cases {
		cols := tableColumns(ctx, t, db, c.table)
		for _, want := range c.columns {
			if !cols[want] {
				t.Errorf("%s: missing column %q (have: %s)", c.table, want, strings.Join(sortedKeys(cols), ","))
			}
		}
		for _, gone := range c.absent {
			if cols[gone] {
				t.Errorf("%s: deprecated column %q still exists", c.table, gone)
			}
		}
		idx := tableIndexes(ctx, t, db, c.table)
		for _, want := range c.indexes {
			if !idx[want] {
				t.Errorf("%s: missing index %q (have: %s)", c.table, want, strings.Join(sortedKeys(idx), ","))
			}
		}
	}
	assertLegacyTablesUTF8MB4(ctx, t, db)
}

// utf8mb3 tables converted by 20261112035937.
var legacyUTF8MB3Tables = []string{
	"t_cube_instance_info",
	"t_cube_instance_userdata",
	"t_cube_node_registration",
	"t_cube_node_status",
	"t_cube_template_definition",
	"t_cube_template_replica",
	"t_cube_rootfs_artifact",
	"t_cube_template_image_job",
	"t_cube_sandbox_spec",
	"t_cube_snapshot_runtime_ref",
	"t_cube_snapshot_runtime_active",
}

func assertLegacyTablesUTF8MB4(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	placeholders := strings.TrimRight(strings.Repeat("?,", len(legacyUTF8MB3Tables)), ",")
	args := make([]any, len(legacyUTF8MB3Tables))
	for i, name := range legacyUTF8MB3Tables {
		args[i] = name
	}
	rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, COLUMN_NAME, CHARACTER_SET_NAME, COLLATION_NAME
		  FROM INFORMATION_SCHEMA.COLUMNS
		 WHERE TABLE_SCHEMA = DATABASE()
		   AND CHARACTER_SET_NAME IS NOT NULL
		   AND TABLE_NAME IN (`+placeholders+`)`, args...)
	if err != nil {
		t.Fatalf("select converted charsets: %v", err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var table, column, charset, collation string
		if err := rows.Scan(&table, &column, &charset, &collation); err != nil {
			t.Fatalf("scan converted charset: %v", err)
		}
		seen[table]++
		if charset != "utf8mb4" || collation != "utf8mb4_0900_ai_ci" {
			t.Errorf("%s.%s charset/collation = %s/%s, want utf8mb4/utf8mb4_0900_ai_ci", table, column, charset, collation)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("converted charset rows: %v", err)
	}
	for _, table := range legacyUTF8MB3Tables {
		if seen[table] == 0 {
			t.Errorf("%s: no character columns found after conversion", table)
		}
	}
}

func assertSandboxSpecSupplementaryRoundTrip(ctx context.Context, t *testing.T, db *sql.DB) {
	t.Helper()
	const (
		sandboxID   = "charset-probe-supplementary"
		requestJSON = `{"name":"🙂"}`
	)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO t_cube_sandbox_spec (sandbox_id, request_json) VALUES (?, ?)`,
		sandboxID, requestJSON); err != nil {
		t.Fatalf("insert supplementary character into sandbox spec: %v", err)
	}
	var got string
	if err := db.QueryRowContext(ctx,
		`SELECT request_json FROM t_cube_sandbox_spec WHERE sandbox_id = ?`, sandboxID).Scan(&got); err != nil {
		t.Fatalf("read sandbox spec request_json: %v", err)
	}
	if got != requestJSON {
		t.Fatalf("sandbox spec request_json = %q, want %q", got, requestJSON)
	}
}

func tableColumns(ctx context.Context, t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS
		  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table)
	if err != nil {
		t.Fatalf("select columns for %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		out[name] = true
	}
	if len(out) == 0 {
		t.Errorf("table %q has no columns (does it exist?)", table)
	}
	return out
}

func tableIndexes(ctx context.Context, t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT DISTINCT INDEX_NAME FROM INFORMATION_SCHEMA.STATISTICS
		  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table)
	if err != nil {
		t.Fatalf("select indexes for %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index: %v", err)
		}
		out[name] = true
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
