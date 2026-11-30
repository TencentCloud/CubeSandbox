// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubeproxy

import (
	"context"
	"errors"
	"testing"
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

func TestPurgeOrQueueQueuesOnlyFailures(t *testing.T) {
	purge, _ := failingPurge(1)
	q := newPurgeRetryQueue(purge, false)

	if err := q.purgeOrQueue(context.Background(), "sb-a", "10.0.0.1"); err == nil {
		t.Fatal("a failed purge must be reported to the caller")
	}
	if _, ok := q.pending[purgeRetryKey{"sb-a", "10.0.0.1"}]; !ok {
		t.Fatalf("failed purge not queued: %#v", q.pending)
	}
	if err := q.purgeOrQueue(context.Background(), "sb-b", "10.0.0.1"); err != nil {
		t.Fatalf("purgeOrQueue: %v", err)
	}
	if _, ok := q.pending[purgeRetryKey{"sb-b", "10.0.0.1"}]; ok {
		t.Fatal("a successful purge must not be queued")
	}
}

// An idle queue must not purge anything: the worker ticks for the life of
// the process.
func TestPurgeRetryQueueIdleTickDoesNothing(t *testing.T) {
	q := newPurgeRetryQueue(func(context.Context, string, string) error {
		t.Fatal("idle queue called purge")
		return nil
	}, false)
	q.retryPending()
}

// Only the process-wide queue starts a worker. A queue built without
// autoStart, as every test builds it, never leaves a goroutine behind.
func TestPurgeRetryQueueWithoutAutoStartStartsNoWorker(t *testing.T) {
	purge, _ := failingPurge(1 << 30)
	q := newPurgeRetryQueue(purge, false)
	q.enqueue("sb-a", "10.0.0.1")
	started := true
	q.once.Do(func() { started = false })
	if started {
		t.Fatal("enqueue started a worker on a queue built without autoStart")
	}
}

func TestPurgeRetryQueueRetriesUntilSuccess(t *testing.T) {
	purge, calls := failingPurge(2)
	q := newPurgeRetryQueue(purge, false)
	q.enqueue("sb-a", "10.0.0.1")

	q.retryPending() // fails, attempts=1
	q.retryPending() // fails, attempts=2
	q.retryPending() // succeeds

	if *calls != 3 {
		t.Fatalf("purge calls = %d, want 3", *calls)
	}
	if len(q.pending) != 0 {
		t.Fatalf("pending not cleared after success: %#v", q.pending)
	}
}

func TestPurgeRetryQueueGivesUpAfterMax(t *testing.T) {
	purge, calls := failingPurge(1 << 30)
	q := newPurgeRetryQueue(purge, false)
	q.enqueue("sb-a", "10.0.0.1")
	for i := 0; i < purgeRetryMax; i++ {
		q.retryPending()
	}
	if *calls != purgeRetryMax {
		t.Fatalf("purge calls = %d, want %d", *calls, purgeRetryMax)
	}
	if len(q.pending) != 0 {
		t.Fatalf("pending not dropped after giving up: %#v", q.pending)
	}
}

func TestPurgeRetryQueueDeduplicatesAndKeepsLargestAttempts(t *testing.T) {
	purge, _ := failingPurge(1 << 30)
	q := newPurgeRetryQueue(purge, false)
	q.enqueue("sb-a", "10.0.0.1")
	q.retryPending()              // attempts=1
	q.enqueue("sb-a", "10.0.0.1") // must not reset to 0
	q.retryPending()
	if got := q.pending[purgeRetryKey{"sb-a", "10.0.0.1"}]; got != 2 {
		t.Fatalf("attempts after re-enqueue = %d, want 2", got)
	}
	q.enqueue("sb-b", "10.0.0.1")
	if len(q.pending) != 2 {
		t.Fatalf("pending keys = %d, want 2", len(q.pending))
	}
}
