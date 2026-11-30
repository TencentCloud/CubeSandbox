// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubeproxy

import (
	"context"
	"errors"
	"testing"
	"time"
)

// failingPurge fails the first failures calls and records every call.
func failingPurge(failures int) (func(context.Context, string, string) error, *int) {
	calls := 0
	return func(context.Context, string, string) error {
		calls++
		if calls <= failures {
			return errors.New("blip")
		}
		return nil
	}, &calls
}

// fakeClock drives a queue's backoff without sleeping.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestQueue(purge func(context.Context, string, string) error) (*purgeRetryQueue, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	q := newPurgeRetryQueue(purge, false)
	q.now = clock.now
	return q, clock
}

var keyA = purgeRetryKey{sandboxID: "sb-a", nodeIP: "10.0.0.1"}

func TestPurgeOrQueueQueuesOnlyFailures(t *testing.T) {
	purge, _ := failingPurge(1)
	q, _ := newTestQueue(purge)

	if err := q.purgeOrQueue(context.Background(), "sb-a", "10.0.0.1"); err == nil {
		t.Fatal("a failed purge must be reported to the caller")
	}
	if _, ok := q.pending[keyA]; !ok {
		t.Fatalf("failed purge not queued: %#v", q.pending)
	}
	if err := q.purgeOrQueue(context.Background(), "sb-b", "10.0.0.1"); err != nil {
		t.Fatalf("purgeOrQueue: %v", err)
	}
	if _, ok := q.pending[purgeRetryKey{"sb-b", "10.0.0.1"}]; ok {
		t.Fatal("a successful purge must not be queued")
	}
}

// An idle tick, or one before any backoff elapsed, must not purge anything:
// the worker ticks for the life of the process.
func TestPurgeRetryQueueIdleTickDoesNothing(t *testing.T) {
	q, _ := newTestQueue(func(context.Context, string, string) error {
		t.Fatal("purge called before anything was due")
		return nil
	})
	q.retryDue()
	q.enqueue("sb-a", "10.0.0.1")
	q.retryDue()
}

// Only the process-wide queue starts a worker. A queue built without
// autoStart, as every test builds it, never leaves a goroutine behind.
func TestPurgeRetryQueueWithoutAutoStartStartsNoWorker(t *testing.T) {
	purge, _ := failingPurge(1 << 30)
	q, _ := newTestQueue(purge)
	q.enqueue("sb-a", "10.0.0.1")
	started := true
	q.once.Do(func() { started = false })
	if started {
		t.Fatal("enqueue started a worker on a queue built without autoStart")
	}
}

func TestPurgeRetryQueueRetriesUntilSuccess(t *testing.T) {
	purge, calls := failingPurge(2)
	q, clock := newTestQueue(purge)
	q.enqueue("sb-a", "10.0.0.1")

	for i := 0; i < 3; i++ {
		clock.advance(purgeRetryMaxDelay)
		q.retryDue()
	}
	if *calls != 3 {
		t.Fatalf("purge calls = %d, want 3", *calls)
	}
	if len(q.pending) != 0 {
		t.Fatalf("pending not cleared after success: %#v", q.pending)
	}
}

func TestPurgeRetryDelayBacksOffToCap(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, purgeRetryMaxDelay, purgeRetryMaxDelay}
	for i, w := range want {
		if got := purgeRetryDelay(i + 1); got != w {
			t.Fatalf("purgeRetryDelay(%d) = %s, want %s", i+1, got, w)
		}
	}
}

// The purge keeps retrying with backoff for at least an hour, instead of the
// old five one-second attempts that left the stale entry live after ~5s, and
// is only given up once it is that old.
func TestPurgeRetryQueueGivesUpOnlyAfterMaxAge(t *testing.T) {
	purge, calls := failingPurge(1 << 30)
	q, clock := newTestQueue(purge)
	start := clock.now()
	q.enqueue("sb-a", "10.0.0.1")

	for len(q.pending) > 0 {
		clock.t = q.pending[keyA].next
		q.retryDue()
	}
	if elapsed := clock.now().Sub(start); elapsed < time.Hour || elapsed < purgeRetryMaxAge {
		t.Fatalf("gave up after %s, want at least an hour and %s", elapsed, purgeRetryMaxAge)
	}
	if *calls < 100 {
		t.Fatalf("purge calls = %d, want at least 100 over the retry window", *calls)
	}
}

// A new failure for a pending purge restarts its window but keeps its backoff.
func TestPurgeRetryQueueReenqueueRefreshesWindowKeepsBackoff(t *testing.T) {
	purge, _ := failingPurge(1 << 30)
	q, clock := newTestQueue(purge)
	q.enqueue("sb-a", "10.0.0.1")
	for i := 0; i < 4; i++ {
		clock.t = q.pending[keyA].next
		q.retryDue()
	}
	backoff := q.pending[keyA].next

	clock.advance(purgeRetryMaxAge - time.Minute)
	q.enqueue("sb-a", "10.0.0.1")
	if e := q.pending[keyA]; e.attempts != 4 || !e.next.Equal(backoff) || !e.since.Equal(clock.now()) {
		t.Fatalf("re-enqueue: attempts=%d next=%s since=%s", e.attempts, e.next, e.since)
	}
	clock.advance(2 * time.Minute) // past the original window
	q.retryDue()
	if _, ok := q.pending[keyA]; !ok {
		t.Fatal("re-enqueued purge given up on its original window")
	}

	q.enqueue("sb-b", "10.0.0.1")
	if len(q.pending) != 2 {
		t.Fatalf("pending keys = %d, want 2", len(q.pending))
	}
}
