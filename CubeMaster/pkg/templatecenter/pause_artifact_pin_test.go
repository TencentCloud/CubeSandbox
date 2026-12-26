// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// resetPauseRootfsBackfillSeam restores the package-level backfill seam so
// one test's manipulation never leaks into another.
func resetPauseRootfsBackfillSeam(t *testing.T) {
	t.Helper()
	origSeam := runPauseRootfsBackfill
	t.Cleanup(func() { runPauseRootfsBackfill = origSeam })
}

func TestEnsurePauseRootfsBackfillSeamError(t *testing.T) {
	resetPauseRootfsBackfillSeam(t)
	calls := 0
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return false, errors.New("backfill query failed")
	}
	require.False(t, ensurePauseRootfsBackfill(context.Background()))
	// A failed run must be retried on the next pass.
	require.False(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 2, calls)
}

func TestEnsurePauseRootfsBackfillAnotherInstanceHoldsLock(t *testing.T) {
	resetPauseRootfsBackfillSeam(t)
	calls := 0
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return false, nil
	}
	require.False(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 1, calls)
}

func TestEnsurePauseRootfsBackfillCompletes(t *testing.T) {
	resetPauseRootfsBackfillSeam(t)
	calls := 0
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return true, nil
	}
	require.True(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 1, calls)
}

// ensurePauseRootfsBackfill runs the seam on every call: every GC pass
// re-backfills any NULL rows that appeared since, so the GC gate reflects
// this pass's own result.
func TestEnsurePauseRootfsBackfillSeamRunsEveryCall(t *testing.T) {
	resetPauseRootfsBackfillSeam(t)
	calls := 0
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return true, nil
	}
	require.True(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 1, calls)

	// A later pass whose own backfill call errors must still report false
	// for THIS pass.
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return false, errors.New("backfill query failed")
	}
	require.False(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 2, calls)

	// Likewise when another instance holds the lock this pass.
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return false, nil
	}
	require.False(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 3, calls)

	// A later successful pass reports true again; the seam runs every time.
	runPauseRootfsBackfill = func(context.Context) (bool, error) {
		calls++
		return true, nil
	}
	require.True(t, ensurePauseRootfsBackfill(context.Background()))
	require.Equal(t, 4, calls)
}

// newGCGateTestDB gives isReady() a non-nil store.db without requiring a real
// session-lock-capable dialect; the gate tests below patch the
// lock-dependent functions directly instead of exercising sqlite locking.
func newGCGateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "gc-gate.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	oldDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldDB })
	return db
}

func TestRunArtifactGCPassBlockedUntilBackfillGateOpens(t *testing.T) {
	newGCGateTestDB(t)
	resetPauseRootfsBackfillSeam(t)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	candidateCalls := 0
	patches.ApplyFunc(listArtifactGCCandidatesLocked, func(context.Context) ([]models.RootfsArtifact, bool) {
		candidateCalls++
		return []models.RootfsArtifact{{ArtifactID: "rfs-gate-probe"}}, true
	})
	deferredCalls := 0
	patches.ApplyFunc(reconcileDeferredArtifactPlacements, func(context.Context) {
		deferredCalls++
	})
	var cleanupCalls atomic.Int64
	oldCleanup := cleanupArtifactFullyGC
	cleanupArtifactFullyGC = func(context.Context, string, string, string) error {
		cleanupCalls.Add(1)
		return nil
	}
	defer func() { cleanupArtifactFullyGC = oldCleanup }()

	// Gate closed: another instance holds the backfill lock.
	runPauseRootfsBackfill = func(context.Context) (bool, error) { return false, nil }
	runArtifactGCPass(context.Background())
	require.Zero(t, candidateCalls, "GC must not list candidates while the pause rootfs backfill is incomplete")
	require.Zero(t, deferredCalls, "GC must not reconcile deferred placements while the backfill is incomplete")
	require.Zero(t, cleanupCalls.Load())

	// Gate opens: this pass completes the backfill and proceeds.
	runPauseRootfsBackfill = func(context.Context) (bool, error) { return true, nil }
	runArtifactGCPass(context.Background())
	require.Equal(t, 1, candidateCalls)
	require.Equal(t, 1, deferredCalls)
	require.Eventually(t, func() bool { return cleanupCalls.Load() == 1 }, time.Second, 5*time.Millisecond)

	// The next pass's own backfill call fails: that pass must still skip
	// candidates/deferred placements (the gate reflects THIS pass's result).
	runPauseRootfsBackfill = func(context.Context) (bool, error) { return false, errors.New("boom") }
	runArtifactGCPass(context.Background())
	require.Equal(t, 1, candidateCalls, "a failed backfill this pass must still skip listing candidates")
	require.Equal(t, 1, deferredCalls)

	// A later pass whose backfill succeeds again resumes processing.
	runPauseRootfsBackfill = func(context.Context) (bool, error) { return true, nil }
	runArtifactGCPass(context.Background())
	require.Equal(t, 2, candidateCalls)
	require.Equal(t, 2, deferredCalls)
}
