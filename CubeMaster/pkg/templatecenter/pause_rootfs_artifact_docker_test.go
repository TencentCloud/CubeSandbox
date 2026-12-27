// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"gorm.io/gorm"
)

func TestPauseRootfsArtifactBackfillMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testPauseRootfsArtifactBackfillAndReferenceCounting(t, db)
}

func TestPauseRootfsArtifactBackfillPostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testPauseRootfsArtifactBackfillAndReferenceCounting(t, db)
}

// testPauseRootfsArtifactBackfillAndReferenceCounting exercises
// pausesnap.BackfillRootfsArtifacts against the real migrated schema (the
// "IS NULL" conditional update is the part a sqlite AutoMigrate cannot prove),
// then verifies countArtifactReferencesTx sees the pinned bindings.
func testPauseRootfsArtifactBackfillAndReferenceCounting(t *testing.T, db *gorm.DB) {
	ctx := context.Background()
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const (
		sandboxWithArtifact = "sb-pause-pin-with-artifact"
		sandboxNoArtifact   = "sb-pause-pin-no-artifact"
		sandboxNoSpec       = "sb-pause-pin-no-spec"
		artifactID          = "rfs-pause-backfill"
	)
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxWithArtifact,
		RequestJSON: `{"annotations":{"cube.master.rootfs.artifact.id":"` + artifactID + `"}}`,
	}).Error)
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxNoArtifact,
		RequestJSON: `{}`,
	}).Error)

	snapWithArtifact, err := pausesnap.Begin(ctx, sandboxWithArtifact, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	_, err = pausesnap.Begin(ctx, sandboxNoArtifact, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	_, err = pausesnap.Begin(ctx, sandboxNoSpec, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)

	// Begin already resolved these pins since the specs exist; simulate the
	// pre-migration state (NULL) directly to exercise the startup backfill
	// path, the same way an upgraded cluster's existing rows would look.
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Where("sandbox_id IN ?", []string{sandboxWithArtifact, sandboxNoArtifact, sandboxNoSpec}).
		Update("rootfs_artifact_id", nil).Error)

	result, err := pausesnap.BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 2, result.Resolved)
	require.Equal(t, 1, result.Unresolved)

	recWith, err := pausesnap.GetBySnapshotID(ctx, snapWithArtifact)
	require.NoError(t, err)
	require.Equal(t, artifactID, recWith.RootfsArtifactID)

	recNoSpec, err := pausesnap.GetBySandbox(ctx, sandboxNoSpec)
	require.NoError(t, err)
	require.Empty(t, recNoSpec.RootfsArtifactID, "unresolved binding reports empty until a later run resolves it")
	var rawPin sql.NullString
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("rootfs_artifact_id").Where("sandbox_id = ?", sandboxNoSpec).Row().Scan(&rawPin))
	require.False(t, rawPin.Valid, "an unresolved binding must stay NULL, not empty string")

	// Idempotent: nothing left to resolve.
	result2, err := pausesnap.BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 0, result2.Resolved)
	require.Equal(t, 1, result2.Unresolved)

	// countArtifactReferencesTx must see the pinned binding as a live
	// reference against the real schema's columns and types. The unresolved
	// NULL binding counts too: it may pin any artifact until a later run
	// resolves it, so a delete or redo between backfills cannot reclaim one
	// its sandbox still needs.
	count, err := countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 2, count)

	// An artifact nothing pins stays unreferenced except for the NULL
	// binding, which holds every artifact.
	other, err := countArtifactReferencesTx(ctx, db, "rfs-pause-backfill-other", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, other)
}

func TestPauseRootfsBackfillLockContentionMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testPauseRootfsBackfillLockContention(t, db, "mysql")
}

func TestPauseRootfsBackfillLockContentionPostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testPauseRootfsBackfillLockContention(t, db, "postgres")
}

// testPauseRootfsBackfillLockContention proves runPauseRootfsBackfillLocked
// defers to a concurrent CubeMaster instance that already holds the backfill
// session lock, then completes once that instance releases it.
func testPauseRootfsBackfillLockContention(t *testing.T, db *gorm.DB, dialect string) {
	ctx := context.Background()
	oldStoreDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldStoreDB })
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const sandboxID = "sb-pause-backfill-lock-contention"
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxID,
		RequestJSON: `{"annotations":{"cube.master.rootfs.artifact.id":"rfs-pause-backfill-lock-contention"}}`,
	}).Error)
	_, err := pausesnap.Begin(ctx, sandboxID, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).Where("sandbox_id = ?", sandboxID).
		Update("rootfs_artifact_id", nil).Error)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	acquirePauseRootfsBackfillLock(t, conn, dialect)

	done, err := runPauseRootfsBackfillLocked(ctx)
	require.NoError(t, err)
	require.False(t, done, "must defer while another instance holds the backfill lock")
	var pin sql.NullString
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("rootfs_artifact_id").Where("sandbox_id = ?", sandboxID).Row().Scan(&pin))
	require.False(t, pin.Valid, "backfill must not run while the lock is contended")

	releasePauseRootfsBackfillLock(t, conn, dialect)

	done, err = runPauseRootfsBackfillLocked(ctx)
	require.NoError(t, err)
	require.True(t, done)
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("rootfs_artifact_id").Where("sandbox_id = ?", sandboxID).Row().Scan(&pin))
	require.True(t, pin.Valid)
	require.Equal(t, "rfs-pause-backfill-lock-contention", pin.String)
}

func acquirePauseRootfsBackfillLock(t *testing.T, conn *sql.Conn, dialect string) {
	t.Helper()
	ctx := context.Background()
	if dialect == "postgres" {
		var acquired bool
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT pg_try_advisory_lock(hashtext($1))", pauseRootfsBackfillLockName).Scan(&acquired))
		require.True(t, acquired)
		return
	}
	var got sql.NullInt64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", pauseRootfsBackfillLockName).Scan(&got))
	require.True(t, got.Valid && got.Int64 == 1)
}

func releasePauseRootfsBackfillLock(t *testing.T, conn *sql.Conn, dialect string) {
	t.Helper()
	ctx := context.Background()
	if dialect == "postgres" {
		var released bool
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT pg_advisory_unlock(hashtext($1))", pauseRootfsBackfillLockName).Scan(&released))
		require.True(t, released)
		return
	}
	var released sql.NullInt64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", pauseRootfsBackfillLockName).Scan(&released))
	require.True(t, released.Valid && released.Int64 == 1)
}

func TestEnsurePauseRootfsBackfillRepeatsEveryGCPassMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testEnsurePauseRootfsBackfillRepeatsEveryGCPass(t, db)
}

func TestEnsurePauseRootfsBackfillRepeatsEveryGCPassPostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testEnsurePauseRootfsBackfillRepeatsEveryGCPass(t, db)
}

// A process that has already completed one backfill must still backfill a
// NULL row that appears afterward (an older CubeMaster, or a Begin whose
// spec read failed, writing it at any later time) the next time the GC
// gate runs -- ensurePauseRootfsBackfill is not a run-once latch.
func testEnsurePauseRootfsBackfillRepeatsEveryGCPass(t *testing.T, db *gorm.DB) {
	ctx := context.Background()
	oldStoreDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldStoreDB })
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	const (
		sandboxFirst   = "sb-pause-gate-repeats-first"
		sandboxSecond  = "sb-pause-gate-repeats-second"
		artifactFirst  = "rfs-pause-gate-repeats-first"
		artifactSecond = "rfs-pause-gate-repeats-second"
	)
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxFirst,
		RequestJSON: `{"annotations":{"cube.master.rootfs.artifact.id":"` + artifactFirst + `"}}`,
	}).Error)
	_, err := pausesnap.Begin(ctx, sandboxFirst, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).Where("sandbox_id = ?", sandboxFirst).
		Update("rootfs_artifact_id", nil).Error)

	require.True(t, ensurePauseRootfsBackfill(ctx))
	var pin sql.NullString
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("rootfs_artifact_id").Where("sandbox_id = ?", sandboxFirst).Row().Scan(&pin))
	require.True(t, pin.Valid)
	require.Equal(t, artifactFirst, pin.String)

	// A second NULL row appears after the first backfill completed.
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxSecond,
		RequestJSON: `{"annotations":{"cube.master.rootfs.artifact.id":"` + artifactSecond + `"}}`,
	}).Error)
	_, err = pausesnap.Begin(ctx, sandboxSecond, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).Where("sandbox_id = ?", sandboxSecond).
		Update("rootfs_artifact_id", nil).Error)

	require.True(t, ensurePauseRootfsBackfill(ctx), "done being true already must not skip the seam")
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("rootfs_artifact_id").Where("sandbox_id = ?", sandboxSecond).Row().Scan(&pin))
	require.True(t, pin.Valid, "a NULL row created after the first backfill must be resolved by a later pass")
	require.Equal(t, artifactSecond, pin.String)
}

func TestRunPauseRootfsBackfillLockedSingleConnectionPoolMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testRunPauseRootfsBackfillLockedSingleConnectionPool(t, db)
}

func TestRunPauseRootfsBackfillLockedSingleConnectionPoolPostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testRunPauseRootfsBackfillLockedSingleConnectionPool(t, db)
}

// withSessionLock pins exactly one connection for the whole backfill, so a
// pool capped at 1 must still let runPauseRootfsBackfillLocked finish inside
// its timeout instead of deadlocking on a second connection.
func testRunPauseRootfsBackfillLockedSingleConnectionPool(t *testing.T, db *gorm.DB) {
	ctx := context.Background()
	oldStoreDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldStoreDB })
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const sandboxID = "sb-pause-backfill-single-pool"
	const artifactID = "rfs-pause-backfill-single-pool"
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxID,
		RequestJSON: `{"annotations":{"cube.master.rootfs.artifact.id":"` + artifactID + `"}}`,
	}).Error)
	_, err := pausesnap.Begin(ctx, sandboxID, "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).Where("sandbox_id = ?", sandboxID).
		Update("rootfs_artifact_id", nil).Error)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.SetMaxOpenConns(0) })

	done := make(chan struct {
		ok  bool
		err error
	}, 1)
	go func() {
		ok, err := runPauseRootfsBackfillLocked(ctx)
		done <- struct {
			ok  bool
			err error
		}{ok, err}
	}()
	select {
	case res := <-done:
		require.NoError(t, res.err)
		require.True(t, res.ok)
	case <-time.After(10 * time.Second):
		t.Fatal("runPauseRootfsBackfillLocked deadlocked with a connection pool of 1")
	}

	var pin sql.NullString
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).
		Select("rootfs_artifact_id").Where("sandbox_id = ?", sandboxID).Row().Scan(&pin))
	require.True(t, pin.Valid)
	require.Equal(t, artifactID, pin.String)
}
