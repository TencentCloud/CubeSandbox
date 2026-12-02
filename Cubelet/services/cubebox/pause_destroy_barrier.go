// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
)

// pauseDestroyBarrier serializes a fire-and-forget pause destroy with a
// same-sandbox resume.
//
// Pause returns before its keep_tombstone Destroy finishes (the snapshot is
// already sealed and durable, so the caller must not pay ~220 ms of s3lvol
// reactor time for pure runtime/storage cleanup). But that cleanup is exactly
// what frees the sandbox's storage bucket and runtime records, and a resume
// Create for the SAME sandbox id must not start allocating until it is gone —
// otherwise it collides on the bucket (409) and, worse, a failed paused-replace
// can fail over into destroying the very snapshot the user is resuming.
//
// The pause handler registers a barrier for the sandbox id while it still
// holds the sandbox lifecycle lock; the background destroy closes it when the
// sandbox is fully gone. A resume Create, after it acquires the same lifecycle
// lock, waits on the barrier before it allocates anything. This moves the wait
// the old synchronous destroy used to impose onto the resume side, where it
// belongs, and only a fast same-sandbox resume ever pays it.
type pauseDestroyBarrier struct {
	inflight sync.Map // sandboxID -> chan struct{} (closed when destroy done)
}

func newPauseDestroyBarrier() *pauseDestroyBarrier {
	return &pauseDestroyBarrier{}
}

// begin registers a barrier for sandboxID and returns its done channel. The
// caller MUST hold the sandbox lifecycle lock for sandboxID so there can be no
// concurrent begin for the same id; it must close the returned channel via
// finish exactly once when the background destroy completes.
func (b *pauseDestroyBarrier) begin(sandboxID string) chan struct{} {
	if b == nil || sandboxID == "" {
		return nil
	}
	done := make(chan struct{})
	b.inflight.Store(sandboxID, done)
	return done
}

// finish marks the background destroy for sandboxID as complete, unblocking any
// resume waiting on it. Closing precedes deletion so a waiter can only observe
// either a closed channel or no entry, never an open channel for finished work.
func (b *pauseDestroyBarrier) finish(sandboxID string, done chan struct{}) {
	if b == nil || sandboxID == "" || done == nil {
		return
	}
	close(done)
	// Delete only the entry this finish belongs to. A stalled destroy can
	// outlive the wait cap (resume gave up, sandbox paused again): the second
	// begin overwrote the entry, and an unconditional Delete here would drop
	// that newer barrier — unprotecting the next resume exactly when the
	// pattern the barrier exists for recurs. The identity check keeps the
	// deletion scoped to the registration being finished.
	if v, ok := b.inflight.Load(sandboxID); ok {
		if cur, _ := v.(chan struct{}); cur == done {
			b.inflight.Delete(sandboxID)
		}
	}
}

// wait blocks until the in-flight background destroy for sandboxID (if any) has
// finished, or until ctx is cancelled, or until the safety cap elapses. It is a
// no-op when no destroy is in flight. The cap prevents a stuck destroy from
// hanging resume forever; on cap/ctx expiry it proceeds best-effort, which is no
// worse than if the barrier did not exist.
func (b *pauseDestroyBarrier) wait(ctx context.Context, sandboxID string) {
	if b == nil || sandboxID == "" {
		return
	}
	v, ok := b.inflight.Load(sandboxID)
	if !ok {
		return
	}
	done, _ := v.(chan struct{})
	if done == nil {
		return
	}
	start := time.Now()
	timer := time.NewTimer(pauseDestroyBarrierCap)
	defer timer.Stop()
	select {
	case <-done:
		if waited := time.Since(start); waited > 5*time.Millisecond {
			log.G(ctx).Warnf("resume %s waited %s for background pause destroy to finish",
				sandboxID, waited.Round(time.Millisecond))
		}
	case <-ctx.Done():
		log.G(ctx).Warnf("resume %s stopped waiting for background pause destroy (%v); proceeding",
			sandboxID, ctx.Err())
	case <-timer.C:
		log.G(ctx).Warnf("resume %s background pause destroy exceeded %s; proceeding best-effort",
			sandboxID, pauseDestroyBarrierCap)
	}
}

// pauseDestroyBarrierCap bounds how long a resume waits for a background pause
// destroy. It matches replaceGateTimeout so the two runtime-cleanup waits a
// resume may face have the same ceiling.
const pauseDestroyBarrierCap = 30 * time.Second
