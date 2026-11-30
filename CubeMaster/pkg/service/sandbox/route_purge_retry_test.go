// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"sync"
	"testing"

	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

func TestRoutePurgeRetryQueueRetriesUntilSuccess(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	q := &routePurgeRetryQueue{
		pending: make(map[routePurgeRetryKey]int),
		stop:    make(chan struct{}),
		purgeFn: func(context.Context, string, string) error {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if calls < 3 {
				return errors.New("blip")
			}
			return nil
		},
	}
	q.enqueue("sb-a", "10.0.0.1")

	q.retryPending() // fails, attempts=1
	q.retryPending() // fails, attempts=2
	q.retryPending() // succeeds

	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Fatalf("purge calls = %d, want 3", calls)
	}
	if len(q.pending) != 0 {
		t.Fatalf("pending not cleared after success: %#v", q.pending)
	}
}

func TestRoutePurgeRetryQueueGivesUpAfterMax(t *testing.T) {
	calls := 0
	q := &routePurgeRetryQueue{
		pending: make(map[routePurgeRetryKey]int),
		stop:    make(chan struct{}),
		purgeFn: func(context.Context, string, string) error {
			calls++
			return errors.New("still down")
		},
	}
	q.enqueue("sb-a", "10.0.0.1")
	for i := 0; i < routePurgeRetryMax; i++ {
		q.retryPending()
	}
	if calls != routePurgeRetryMax {
		t.Fatalf("purge calls = %d, want %d", calls, routePurgeRetryMax)
	}
	if len(q.pending) != 0 {
		t.Fatalf("pending not dropped after giving up: %#v", q.pending)
	}
}

func TestRoutePurgeRetryQueueDeduplicatesAndKeepsLargestAttempts(t *testing.T) {
	q := &routePurgeRetryQueue{
		pending: make(map[routePurgeRetryKey]int),
		stop:    make(chan struct{}),
		purgeFn: func(context.Context, string, string) error { return errors.New("blip") },
	}
	q.enqueue("sb-a", "10.0.0.1")
	q.retryPending()              // attempts=1
	q.enqueue("sb-a", "10.0.0.1") // must not reset to 0
	q.retryPending()
	got := q.pending[routePurgeRetryKey{sandboxID: "sb-a", nodeIP: "10.0.0.1"}]
	if got != 2 {
		t.Fatalf("attempts after re-enqueue = %d, want 2", got)
	}
	// Different sandbox is tracked separately.
	q.enqueue("sb-b", "10.0.0.1")
	if len(q.pending) != 2 {
		t.Fatalf("pending keys = %d, want 2", len(q.pending))
	}
}

// A failed purge during route publication must be queued for background
// retry, otherwise the stale cache entry keeps cross-tenant routing open.
func TestPublishSandboxProxyMapQueuesFailedPurge(t *testing.T) {
	// Reset the singleton queue so this test is independent. Consume its
	// start-once so no background worker goroutine leaks into later tests.
	routePurgeRetry.once.Do(func() {})
	routePurgeRetry.mu.Lock()
	routePurgeRetry.pending = make(map[routePurgeRetryKey]int)
	routePurgeRetry.mu.Unlock()
	defer func() {
		routePurgeRetry.mu.Lock()
		routePurgeRetry.pending = make(map[routePurgeRetryKey]int)
		routePurgeRetry.mu.Unlock()
	}()

	oldClaim, oldPurge := claimSandboxProxyMapFn, purgeProxyBackendCacheFn
	defer func() { claimSandboxProxyMapFn, purgeProxyBackendCacheFn = oldClaim, oldPurge }()
	claimSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) ([]localcache.RouteEviction, error) {
		return []localcache.RouteEviction{{SandboxID: "sb-victim", NodeIP: "10.0.0.1"}}, nil
	}
	purgeProxyBackendCacheFn = func(context.Context, string, string) error { return errors.New("blip") }

	_ = publishSandboxProxyMap(context.Background(), &proxytypes.SandboxProxyMap{SandboxID: "sb-new"})

	routePurgeRetry.mu.Lock()
	defer routePurgeRetry.mu.Unlock()
	key := routePurgeRetryKey{sandboxID: "sb-victim", nodeIP: "10.0.0.1"}
	if _, ok := routePurgeRetry.pending[key]; !ok {
		t.Fatalf("failed purge not queued: %#v", routePurgeRetry.pending)
	}
}
