// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

// routePurgeRetryKey identifies one CubeProxy cache purge that failed. The
// node IP is part of the key because a replica set is resolved per node.
type routePurgeRetryKey struct {
	sandboxID string
	nodeIP    string
}

const (
	routePurgeRetryInterval = time.Second
	// routePurgeRetryMax caps background attempts after the synchronous purge
	// in InvalidateBackendCache already failed. A stale cache entry is renewed
	// on every hit, so giving up silently would keep cross-tenant routing open
	// until the proxy restarts.
	routePurgeRetryMax     = 5
	routePurgeRetryTimeout = 10 * time.Second
)

// routePurgeRetryQueue retries failed CubeProxy cache purges in the
// background. It deduplicates by sandbox: a later eviction or resume of the
// same sandbox replaces the pending attempt count, so repeated failures do not
// spawn unbounded work and a resume re-purge supersedes older entries.
type routePurgeRetryQueue struct {
	mu      sync.Mutex
	pending map[routePurgeRetryKey]int
	once    sync.Once
	stop    chan struct{}

	// purgeFn is overridable in tests; nil means use the package-level
	// purgeProxyBackendCacheFn so stubs on that variable are honoured.
	purgeFn func(context.Context, string, string) error
}

var routePurgeRetry = newRoutePurgeRetryQueue()

func newRoutePurgeRetryQueue() *routePurgeRetryQueue {
	return &routePurgeRetryQueue{
		pending: make(map[routePurgeRetryKey]int),
		stop:    make(chan struct{}),
	}
}

// enqueue schedules a background retry. The first enqueue starts the worker.
func (q *routePurgeRetryQueue) enqueue(sandboxID, nodeIP string) {
	key := routePurgeRetryKey{sandboxID: sandboxID, nodeIP: nodeIP}
	q.mu.Lock()
	if _, exists := q.pending[key]; !exists {
		q.pending[key] = 0
	}
	// An already-pending entry keeps its attempt count: repeated failures must
	// not reset the retry budget and spin forever.
	q.mu.Unlock()
	q.once.Do(func() { go q.worker() })
}

// worker drains pending purges periodically. It never holds the lock while
// calling CubeProxy so a slow replica cannot stall new enqueues.
func (q *routePurgeRetryQueue) worker() {
	ticker := time.NewTicker(routePurgeRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-q.stop:
			return
		case <-ticker.C:
			q.retryPending()
		}
	}
}

// retryPending makes one attempt for every pending purge. Exported to the
// package only so tests can drive it deterministically.
func (q *routePurgeRetryQueue) retryPending() {
	q.mu.Lock()
	batch := make(map[routePurgeRetryKey]int, len(q.pending))
	for k, attempts := range q.pending {
		batch[k] = attempts
	}
	q.mu.Unlock()

	purgeFn := q.purgeFn
	if purgeFn == nil {
		purgeFn = purgeProxyBackendCacheFn
	}
	for key, attempts := range batch {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), routePurgeRetryTimeout)
		err := purgeFn(ctx, key.sandboxID, key.nodeIP)
		cancel()

		q.mu.Lock()
		current, stillPending := q.pending[key]
		if err == nil || !stillPending {
			delete(q.pending, key)
			q.mu.Unlock()
			if err == nil {
				log.G(ctx).Infof("route owner: background purge of sandbox %s succeeded after %d retries",
					key.sandboxID, attempts)
			}
			continue
		}
		// A concurrent enqueue may have reset the counter; keep the larger
		// attempt count so a resumed route cannot reset our retry budget.
		if attempts > current {
			current = attempts
		}
		current++
		if current >= routePurgeRetryMax {
			delete(q.pending, key)
			q.mu.Unlock()
			log.G(ctx).Errorf("route owner: gave up purging CubeProxy cache of sandbox %s after %d background retries",
				key.sandboxID, current)
			continue
		}
		q.pending[key] = current
		q.mu.Unlock()
	}
}
