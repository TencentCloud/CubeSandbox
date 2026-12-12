// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package pausesnap

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
)

// setupPauseRootfsArtifactTest mirrors setupPauseDeleteTest but also
// AutoMigrates models.SandboxSpec, since Begin and BackfillRootfsArtifacts
// both resolve the rootfs artifact pin from t_cube_sandbox_spec.
func setupPauseRootfsArtifactTest(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupPauseDeleteTest(t)
	require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}))
	origBatch := rootfsBackfillBatch
	t.Cleanup(func() { rootfsBackfillBatch = origBatch })
	return db
}

func seedSandboxSpec(t *testing.T, db *gorm.DB, sandboxID, requestJSON string) {
	t.Helper()
	require.NoError(t, db.Table(constants.SandboxSpecTableName).Create(&models.SandboxSpec{
		SandboxID:   sandboxID,
		RequestJSON: requestJSON,
	}).Error)
}

func softDeleteSandboxSpec(t *testing.T, db *gorm.DB, sandboxID string) {
	t.Helper()
	require.NoError(t, db.Table(constants.SandboxSpecTableName).
		Where("sandbox_id = ?", sandboxID).
		Delete(&models.SandboxSpec{}).Error)
}

// seedPauseBindingRaw inserts a pause binding directly, bypassing Begin's
// automatic pin resolution, so backfill tests can seed rows exactly as a
// pre-migration binding (or any arbitrary pin state) would look.
func seedPauseBindingRaw(t *testing.T, db *gorm.DB, sandboxID, snapID, status string, rootfsArtifactID *string) {
	t.Helper()
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).Create(&models.PauseSnapshotRecord{
		SnapshotID:       snapID,
		SandboxID:        sandboxID,
		NodeID:           "node-1",
		Status:           status,
		Backend:          constants.SnapshotBackendXFS,
		RootfsArtifactID: rootfsArtifactID,
	}).Error)
}

func rawRootfsArtifactID(t *testing.T, db *gorm.DB, snapID string) *string {
	t.Helper()
	var row models.PauseSnapshotRecord
	require.NoError(t, db.Table(constants.PauseSnapshotTableName).Where("snapshot_id = ?", snapID).First(&row).Error)
	return row.RootfsArtifactID
}

func strPtr(s string) *string { return &s }

func TestBeginPinsRootfsArtifactFromSpec(t *testing.T) {
	db := setupPauseRootfsArtifactTest(t)
	ctx := context.Background()

	// Top-level annotation.
	seedSandboxSpec(t, db, "sb-top", `{"annotations":{"cube.master.rootfs.artifact.id":" rfs-top "}}`)
	snapTop, err := Begin(ctx, "sb-top", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	rec, err := GetBySandbox(ctx, "sb-top")
	require.NoError(t, err)
	require.Equal(t, "rfs-top", rec.RootfsArtifactID)
	require.Equal(t, strPtr("rfs-top"), rawRootfsArtifactID(t, db, snapTop))

	// Container image annotation.
	seedSandboxSpec(t, db, "sb-image", `{"containers":[{"image":{"annotations":{"cube.master.rootfs.artifact.id":"rfs-image"}}}]}`)
	_, err = Begin(ctx, "sb-image", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	rec, err = GetBySandbox(ctx, "sb-image")
	require.NoError(t, err)
	require.Equal(t, "rfs-image", rec.RootfsArtifactID)

	// Spec exists but names no artifact: pinned to "", not NULL.
	seedSandboxSpec(t, db, "sb-none", `{"annotations":{"other":"value"}}`)
	snapNone, err := Begin(ctx, "sb-none", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	rec, err = GetBySandbox(ctx, "sb-none")
	require.NoError(t, err)
	require.Empty(t, rec.RootfsArtifactID)
	require.NotNil(t, rawRootfsArtifactID(t, db, snapNone), "spec with no artifact must pin empty string, not NULL")
	require.Equal(t, "", *rawRootfsArtifactID(t, db, snapNone))

	// No spec at all: left NULL for the startup backfill.
	snapNoSpec, err := Begin(ctx, "sb-nospec", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	rec, err = GetBySandbox(ctx, "sb-nospec")
	require.NoError(t, err)
	require.Empty(t, rec.RootfsArtifactID)
	require.Nil(t, rawRootfsArtifactID(t, db, snapNoSpec))

	// Spec JSON does not decode: treated like no spec, left NULL.
	seedSandboxSpec(t, db, "sb-corrupt", `{not-json`)
	snapCorrupt, err := Begin(ctx, "sb-corrupt", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	require.Nil(t, rawRootfsArtifactID(t, db, snapCorrupt))

	// Soft-deleted spec is invisible to the lookup: left NULL.
	seedSandboxSpec(t, db, "sb-deleted", `{"annotations":{"cube.master.rootfs.artifact.id":"rfs-deleted"}}`)
	softDeleteSandboxSpec(t, db, "sb-deleted")
	snapDeleted, err := Begin(ctx, "sb-deleted", "node-1", "10.0.0.1", "cubebox", "xfs")
	require.NoError(t, err)
	require.Nil(t, rawRootfsArtifactID(t, db, snapDeleted))
}

func TestBackfillRootfsArtifactsResolvesNullBindings(t *testing.T) {
	db := setupPauseRootfsArtifactTest(t)
	ctx := context.Background()

	seedSandboxSpec(t, db, "sb-id", `{"annotations":{"cube.master.rootfs.artifact.id":"rfs-id"}}`)
	seedPauseBindingRaw(t, db, "sb-id", "snap-id", StatusReady, nil)

	seedSandboxSpec(t, db, "sb-empty", `{}`)
	seedPauseBindingRaw(t, db, "sb-empty", "snap-empty", StatusReady, nil)

	// Already has a value (including ""): must not be touched.
	seedPauseBindingRaw(t, db, "sb-already-id", "snap-already-id", StatusReady, strPtr("rfs-existing"))
	seedPauseBindingRaw(t, db, "sb-already-empty", "snap-already-empty", StatusReady, strPtr(""))

	// DELETE_FAILED NULL row: skipped, stays NULL.
	seedSandboxSpec(t, db, "sb-deletefailed", `{"annotations":{"cube.master.rootfs.artifact.id":"rfs-deletefailed"}}`)
	seedPauseBindingRaw(t, db, "sb-deletefailed", "snap-deletefailed", StatusDeleteFailed, nil)

	// No readable spec: stays NULL, counted Unresolved.
	seedPauseBindingRaw(t, db, "sb-nospec", "snap-nospec", StatusReady, nil)

	before, err := GetBySnapshotID(ctx, "snap-id")
	require.NoError(t, err)
	updatedAtBefore := before.UpdatedAt
	time.Sleep(10 * time.Millisecond)

	result, err := BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 2, result.Resolved)
	require.Equal(t, 1, result.Unresolved)

	require.Equal(t, strPtr("rfs-id"), rawRootfsArtifactID(t, db, "snap-id"))
	require.Equal(t, strPtr(""), rawRootfsArtifactID(t, db, "snap-empty"))
	require.Equal(t, strPtr("rfs-existing"), rawRootfsArtifactID(t, db, "snap-already-id"))
	require.Equal(t, strPtr(""), rawRootfsArtifactID(t, db, "snap-already-empty"))
	require.Nil(t, rawRootfsArtifactID(t, db, "snap-deletefailed"), "DELETE_FAILED bindings must be skipped, not pinned")
	require.Nil(t, rawRootfsArtifactID(t, db, "snap-nospec"))

	// snap-id was actually backfilled (NULL -> "rfs-id"); its updated_at must
	// not move, so List/GetBySandbox ordering by updated_at is unaffected.
	after, err := GetBySnapshotID(ctx, "snap-id")
	require.NoError(t, err)
	require.True(t, updatedAtBefore.Equal(after.UpdatedAt), "backfill must not reorder bindings by touching updated_at")

	// Idempotent: a second run resolves nothing new.
	result2, err := BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 0, result2.Resolved)
	require.Equal(t, 1, result2.Unresolved)
}

func TestBackfillRootfsArtifactsCrossesBatchesWithoutStalling(t *testing.T) {
	db := setupPauseRootfsArtifactTest(t)
	ctx := context.Background()
	rootfsBackfillBatch = 2

	// 5 rows: resolvable rows interleaved with an unresolvable one, so a small
	// batch size must still walk past it instead of stalling.
	for i := 0; i < 5; i++ {
		sandboxID := fmt.Sprintf("sb-batch-%d", i)
		snapID := fmt.Sprintf("snap-batch-%d", i)
		if i == 2 {
			// No spec: unresolvable, must not block batches after it.
			seedPauseBindingRaw(t, db, sandboxID, snapID, StatusReady, nil)
			continue
		}
		seedSandboxSpec(t, db, sandboxID, fmt.Sprintf(`{"annotations":{"cube.master.rootfs.artifact.id":"rfs-%d"}}`, i))
		seedPauseBindingRaw(t, db, sandboxID, snapID, StatusReady, nil)
	}

	result, err := BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 4, result.Resolved)
	require.Equal(t, 1, result.Unresolved)
	for i := 0; i < 5; i++ {
		snapID := fmt.Sprintf("snap-batch-%d", i)
		if i == 2 {
			require.Nil(t, rawRootfsArtifactID(t, db, snapID))
			continue
		}
		require.Equal(t, strPtr(fmt.Sprintf("rfs-%d", i)), rawRootfsArtifactID(t, db, snapID))
	}
}

func TestBackfillRootfsArtifactsNotReady(t *testing.T) {
	_, err := BackfillRootfsArtifacts(context.Background(), nil)
	require.ErrorIs(t, err, ErrNotReady)
}

// BackfillRootfsArtifacts must run entirely on the *gorm.DB it is given,
// never reaching back into the connection pool for a second connection --
// that is what lets a caller holding a session lock (one pinned connection)
// pass that same connection in without deadlocking a pool of size 1.
func TestBackfillRootfsArtifactsOnPinnedSessionIgnoresStaleStatement(t *testing.T) {
	db := setupPauseRootfsArtifactTest(t)
	ctx := context.Background()
	seedSandboxSpec(t, db, "sb-pinned", `{"annotations":{"cube.master.rootfs.artifact.id":"rfs-pinned"}}`)
	seedPauseBindingRaw(t, db, "sb-pinned", "snap-pinned", StatusReady, nil)

	require.NoError(t, db.Connection(func(sess *gorm.DB) error {
		// Simulate the lock-acquisition query a real caller runs on this
		// same pinned connection before handing it to the backfill: it
		// leaves statement state on sess that a naive WithContext would
		// otherwise carry into the backfill's own queries.
		var probe int
		if err := sess.Raw("SELECT 1").Scan(&probe).Error; err != nil {
			return err
		}
		result, err := BackfillRootfsArtifacts(ctx, sess)
		if err != nil {
			return err
		}
		require.Equal(t, 1, result.Resolved)
		return nil
	}))
	require.Equal(t, strPtr("rfs-pinned"), rawRootfsArtifactID(t, db, "snap-pinned"))
}

// A session lock pins exactly one connection; if BackfillRootfsArtifacts ever
// asked the pool for another one, a pool capped at 1 would deadlock while
// that same connection is held pinned. It must not.
func TestBackfillRootfsArtifactsOnPinnedSessionDoesNotNeedASecondConnection(t *testing.T) {
	db := setupPauseRootfsArtifactTest(t)
	ctx := context.Background()
	seedSandboxSpec(t, db, "sb-onepool", `{"annotations":{"cube.master.rootfs.artifact.id":"rfs-onepool"}}`)
	seedPauseBindingRaw(t, db, "sb-onepool", "snap-onepool", StatusReady, nil)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	origMaxOpen := 0 // 0 means unlimited; restoring it keeps other tests unaffected.
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.SetMaxOpenConns(origMaxOpen) })

	done := make(chan error, 1)
	go func() {
		done <- db.Connection(func(sess *gorm.DB) error {
			_, err := BackfillRootfsArtifacts(ctx, sess)
			return err
		})
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("BackfillRootfsArtifacts deadlocked waiting for a second connection from a pool of 1")
	}
	require.Equal(t, strPtr("rfs-onepool"), rawRootfsArtifactID(t, db, "snap-onepool"))
}

func TestReportUnresolvedPins(t *testing.T) {
	origReported := unresolvedPinsReported
	t.Cleanup(func() {
		unresolvedPinsMu.Lock()
		unresolvedPinsReported = origReported
		unresolvedPinsMu.Unlock()
	})
	unresolvedPinsMu.Lock()
	unresolvedPinsReported = map[string]struct{}{}
	unresolvedPinsMu.Unlock()
	ctx := context.Background()

	require.Equal(t, 2, reportUnresolvedPins(ctx, []string{"a", "b"}), "both are new, first run")
	require.Equal(t, 0, reportUnresolvedPins(ctx, []string{"a", "b"}), "same set again: nothing new")
	require.Equal(t, 1, reportUnresolvedPins(ctx, []string{"b", "c"}), "only c is new; a dropped off the set")
	require.Equal(t, 0, reportUnresolvedPins(ctx, nil), "nothing unresolved this run clears the set")
	require.Equal(t, 1, reportUnresolvedPins(ctx, []string{"a"}), "a was forgotten by the empty run, so it is new again")
}

// A binding that stays unresolved across two consecutive backfill runs (no
// spec appears for it) must only be freshly reported the first time.
func TestBackfillRootfsArtifactsNewlyUnresolvedOnlyOnFirstRun(t *testing.T) {
	db := setupPauseRootfsArtifactTest(t)
	ctx := context.Background()
	origReported := unresolvedPinsReported
	t.Cleanup(func() {
		unresolvedPinsMu.Lock()
		unresolvedPinsReported = origReported
		unresolvedPinsMu.Unlock()
	})
	unresolvedPinsMu.Lock()
	unresolvedPinsReported = map[string]struct{}{}
	unresolvedPinsMu.Unlock()

	seedPauseBindingRaw(t, db, "sb-stays-unresolved", "snap-stays-unresolved", StatusReady, nil)

	result, err := BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 1, result.Unresolved)
	require.Equal(t, 1, result.NewlyUnresolved, "first run must report the binding as newly unresolved (logged at Warn)")

	result2, err := BackfillRootfsArtifacts(ctx, db)
	require.NoError(t, err)
	require.Equal(t, 1, result2.Unresolved)
	require.Equal(t, 0, result2.NewlyUnresolved, "a still-unresolved binding is not newly unresolved on the second run (logged at Debug)")
}
