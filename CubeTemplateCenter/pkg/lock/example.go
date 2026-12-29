// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package lock

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"gorm.io/gorm"
)

const (
	sessionLockReleaseTimeout = 5 * time.Second
	sessionLockPingTimeout    = 5 * time.Second
	jobLockKeepaliveInterval  = 30 * time.Second
)

// withSessionLock runs fn while holding a lock on a pinned database session.
// On contention it skips fn and returns busyErr; nil means a successful skip.
// The label identifies the lock in errors and warnings.
//
// When keepaliveInterval > 0, a background goroutine periodically pings the
// pinned connection so idle LB/proxy timeouts do not drop the session lock
// during long-running callbacks. The goroutine is stopped and joined before
// the lock is released or the connection is closed.
//
// Unlock has its own bounded timeout independent of caller cancellation.
// Release-stage anomalies never change fn's result: they are logged as
// warnings, and an unlock error discards the pinned session so a still-held
// lock cannot re-enter the connection pool.
func withSessionLock(
	ctx context.Context,
	db *gorm.DB,
	label, lockName string,
	busyErr error,
	keepaliveInterval time.Duration,
	fn func() error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}

	conn, sess, err := pinConnContext(ctx, db)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	defer func() { _ = conn.Close() }()

	ok, err := TrySessionLock(sess, lockName)
	if err != nil {
		// Lock state uncertain — discard the conn so MySQL/PG release anything held.
		if discardErr := DiscardPinnedSession(sess); discardErr != nil {
			return errors.Join(fmt.Errorf("%s: %w", label, err), discardErr)
		}
		return fmt.Errorf("%s: %w", label, err)
	}
	if !ok {
		return busyErr
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionLockReleaseTimeout)
		defer cancel()
		releaseSess := PinnedSessionWithContext(sess, releaseCtx)
		released, releaseErr := ReleaseSessionLock(releaseSess, lockName)
		if releaseErr != nil {
			// Lock state unknown after a release failure: discard the physical
			// session so a still-held lock cannot re-enter the connection pool.
			if discardErr := DiscardPinnedSession(sess); discardErr != nil {
				log.G(releaseCtx).Warnf("%s: unlock failed (%v) and discarding pinned session failed: %v", label, releaseErr, discardErr)
				return
			}
			log.G(releaseCtx).Warnf("%s: unlock failed, discarded pinned session: %v", label, releaseErr)
		} else if !released {
			log.G(releaseCtx).Warnf("%s: session did not hold lock at release", label)
		}
	}()

	if keepaliveInterval > 0 {
		pingCtx, stopPing := context.WithCancel(context.WithoutCancel(ctx))
		pingDone := make(chan struct{})
		go func() {
			defer close(pingDone)
			ticker := time.NewTicker(keepaliveInterval)
			defer ticker.Stop()
			for {
				select {
				case <-pingCtx.Done():
					return
				case <-ticker.C:
					pCtx, cancel := context.WithTimeout(pingCtx, sessionLockPingTimeout)
					_ = conn.PingContext(pCtx)
					cancel()
				}
			}
		}()
		// LIFO defer: stop and join keepalive BEFORE ReleaseSessionLock/conn.Close.
		defer func() {
			stopPing()
			<-pingDone
		}()
	}

	return fn()
}

// WithBuildLock serializes ext4 builds for a given artifactID across
// multiple template center replicas.
//
// Mirrors design §9.2: replaces the per-process sync.Map[artifactID]*sync.Mutex
// (CubeMaster/pkg/templatecenter/artifact_build.go:56) with a cross-instance
// DB session lock.
//
// Lock name: "tc_build_<artifactID>" — scoped per artifact, so different
// artifacts still build in parallel across replicas.
//
// Returns ErrBuildInProgress when another replica holds the lock. The caller
// should poll the rootfs_artifacts row until it becomes READY (then reuse)
// or FAILED (then return), per design §9.2.
func WithBuildLock(ctx context.Context, db *gorm.DB, artifactID string, fn func() error) error {
	lockName := "tc_build_" + artifactID
	return withSessionLock(ctx, db, fmt.Sprintf("build lock %q", lockName), lockName, ErrBuildInProgress, 0, fn)
}

// ErrBuildInProgress means another replica holds the build lock for this
// artifact. The caller should poll the artifact row until it converges.
var ErrBuildInProgress = fmt.Errorf("another template center replica is building this artifact")

// WithReconcileLock serializes the background reconciler sweep across
// replicas. Global lock name — only one replica reconciles at a time.
func WithReconcileLock(ctx context.Context, db *gorm.DB, fn func() error) error {
	const lockName = "tc_reconcile_v1"
	return withSessionLock(ctx, db, "reconcile lock", lockName, nil, 0, fn)
}

// ErrJobLockHeld means another replica currently holds the per-job liveness
// lock for this build job.
var ErrJobLockHeld = fmt.Errorf("another template center replica holds this build job")

// WithJobLock holds a per-job DB session lock for the lifetime of an active
// template image build. If the CubeTemplateCenter process exits or crashes,
// the database automatically releases the session lock on connection drop.
func WithJobLock(ctx context.Context, db *gorm.DB, jobID string, fn func() error) error {
	lockName := "tc_job_" + jobID
	return withSessionLock(ctx, db, fmt.Sprintf("job lock %q", lockName), lockName, ErrJobLockHeld, jobLockKeepaliveInterval, fn)
}
