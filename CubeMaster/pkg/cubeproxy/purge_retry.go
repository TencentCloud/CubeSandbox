// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubeproxy

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

const (
	purgeRetryInterval = time.Second
	// purgeRetryMax caps background attempts after the synchronous purge in
	// InvalidateBackendCache already failed.
	purgeRetryMax     = 5
	purgeRetryTimeout = 10 * time.Second
)

var purgeFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "cube_route_owner_purge_failures_total",
	Help: "CubeProxy cache purges that failed after a sandbox route lost its dial fields or was deleted.",
})

var defaultPurgeRetry = newPurgeRetryQueue(InvalidateBackendCache, true)

// PurgeBackendCacheOrQueue drops sandboxID's CubeProxy cache entries like
// InvalidateBackendCache, for a route whose addresses Cubelet may already
// have handed to another sandbox. A cache hit renews the entry's TTL, so a
// missed purge would keep that traffic on the new owner until the proxy
// restarts: a failure is counted and retried in the background. The error is
// still returned so the caller can log it.
func PurgeBackendCacheOrQueue(ctx context.Context, sandboxID, nodeIP string) error {
	return defaultPurgeRetry.purgeOrQueue(ctx, sandboxID, nodeIP)
}

// purgeRetryKey identifies one failed purge. The node IP is part of the key
// because the fallback replica is resolved per node.
type purgeRetryKey struct {
	sandboxID string
	nodeIP    string
}

// purgeRetryQueue retries failed CubeProxy cache purges in the background,
// deduplicated by sandbox and node.
type purgeRetryQueue struct {
	// purge is fixed at construction, so the worker never reads a package
	// variable that tests may be swapping.
	purge     func(context.Context, string, string) error
	autoStart bool
	once      sync.Once

	mu      sync.Mutex
	pending map[purgeRetryKey]int
}

func newPurgeRetryQueue(purge func(context.Context, string, string) error, autoStart bool) *purgeRetryQueue {
	return &purgeRetryQueue{
		purge:     purge,
		autoStart: autoStart,
		pending:   make(map[purgeRetryKey]int),
	}
}

func (q *purgeRetryQueue) purgeOrQueue(ctx context.Context, sandboxID, nodeIP string) error {
	err := q.purge(ctx, sandboxID, nodeIP)
	if err != nil {
		purgeFailuresTotal.Inc()
		q.enqueue(sandboxID, nodeIP)
	}
	return err
}

// enqueue schedules a background retry. The first enqueue starts the worker
// of a queue built with autoStart.
func (q *purgeRetryQueue) enqueue(sandboxID, nodeIP string) {
	key := purgeRetryKey{sandboxID: sandboxID, nodeIP: nodeIP}
	q.mu.Lock()
	// An already-pending entry keeps its attempt count: repeated failures must
	// not reset the retry budget.
	if _, exists := q.pending[key]; !exists {
		q.pending[key] = 0
	}
	q.mu.Unlock()
	if q.autoStart {
		q.once.Do(func() { go q.worker() })
	}
}

// worker drains pending purges for the life of the process.
func (q *purgeRetryQueue) worker() {
	ticker := time.NewTicker(purgeRetryInterval)
	defer ticker.Stop()
	for range ticker.C {
		q.retryPending()
	}
}

// retryPending makes one attempt for every pending purge. It never holds the
// lock while calling CubeProxy, so a slow replica cannot stall enqueues.
func (q *purgeRetryQueue) retryPending() {
	q.mu.Lock()
	batch := make(map[purgeRetryKey]int, len(q.pending))
	for k, attempts := range q.pending {
		batch[k] = attempts
	}
	q.mu.Unlock()
	if len(batch) == 0 {
		return
	}

	for key, attempts := range batch {
		ctx, cancel := context.WithTimeout(context.Background(), purgeRetryTimeout)
		err := q.purge(ctx, key.sandboxID, key.nodeIP)
		cancel()

		q.mu.Lock()
		current, stillPending := q.pending[key]
		if err == nil || !stillPending {
			delete(q.pending, key)
			q.mu.Unlock()
			if err == nil {
				log.G(ctx).Infof("cubeproxy: background purge of sandbox %s succeeded after %d retries",
					key.sandboxID, attempts)
			}
			continue
		}
		if attempts > current {
			current = attempts
		}
		current++
		if current >= purgeRetryMax {
			delete(q.pending, key)
			q.mu.Unlock()
			log.G(ctx).Errorf("cubeproxy: gave up purging cache of sandbox %s after %d background retries",
				key.sandboxID, current)
			continue
		}
		q.pending[key] = current
		q.mu.Unlock()
	}
}
