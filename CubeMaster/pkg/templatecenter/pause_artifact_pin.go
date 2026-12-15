// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"gorm.io/gorm"
)

const (
	// pauseRootfsBackfillLockName serializes the backfill across CubeMaster
	// instances. It is distinct from the GC and schema-migration locks.
	pauseRootfsBackfillLockName = "cubemaster_templatecenter_pause_rootfs_backfill_v1"
	pauseRootfsBackfillTimeout  = 2 * time.Minute
)

var (
	// pauseRootfsBackfillDone flips once a backfill has completed in this
	// process and never flips back. Until then, a pause binding written
	// before rootfs_artifact_id existed may pin an artifact without saying
	// so, and no path may reclaim an artifact (see
	// pauseRootfsBackfillComplete).
	pauseRootfsBackfillDone atomic.Bool
	// runPauseRootfsBackfill is a seam so tests can drive the GC gate. It
	// reports whether the backfill ran to completion in this call.
	runPauseRootfsBackfill = runPauseRootfsBackfillLocked
)

// pauseRootfsBackfillComplete reports whether this process has completed a
// pause-pin backfill. Last-owner cleanup and redo treat every artifact as
// referenced until it has, so a template deleted right after startup keeps
// its artifact for a later GC instead of reclaiming one a paused sandbox
// still needs.
func pauseRootfsBackfillComplete() bool {
	return pauseRootfsBackfillDone.Load()
}

// ensurePauseRootfsBackfill backfills the pause bindings whose
// rootfs_artifact_id is still NULL and reports whether this run completed.
// The artifact GC calls it at the start of every pass and reclaims nothing
// in a pass where it returns false: NULL rows can appear at any time (an
// older CubeMaster during a rolling upgrade, or a Begin that could not read
// the sandbox spec), so each pass resolves them before choosing candidates.
// Without NULL rows a run is one indexed query.
func ensurePauseRootfsBackfill(ctx context.Context) bool {
	logger := log.G(ctx).WithFields(map[string]any{"component": "artifact_gc"})
	done, err := runPauseRootfsBackfill(ctx)
	if err != nil {
		logger.Warnf("artifact gc: pass skipped, pause rootfs backfill failed: %v", err)
		return false
	}
	if !done {
		logger.Infof("artifact gc: pass skipped, another instance is running the pause rootfs backfill")
		return false
	}
	pauseRootfsBackfillDone.Store(true)
	return true
}

// runPauseRootfsBackfillLocked runs pausesnap.BackfillRootfsArtifacts on the
// connection that holds a cross-instance session lock, so it needs no second
// connection from the pool. It returns false without error when another
// instance holds the lock.
func runPauseRootfsBackfillLocked(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, pauseRootfsBackfillTimeout)
	defer cancel()
	var result pausesnap.RootfsBackfillResult
	acquired, err := withSessionLock(ctx, pauseRootfsBackfillLockName, func(sess *gorm.DB) error {
		var runErr error
		result, runErr = pausesnap.BackfillRootfsArtifacts(ctx, pinnedSessionWithContext(sess, ctx))
		return runErr
	})
	if err != nil {
		return false, err
	}
	if acquired && result.Resolved > 0 {
		log.G(ctx).WithFields(map[string]any{"component": "artifact_gc"}).
			Infof("pause rootfs backfill: pinned %d binding(s), %d unresolved", result.Resolved, result.Unresolved)
	}
	return acquired, nil
}
