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
	purgeRetryTick      = time.Second
	purgeRetryBaseDelay = time.Second
	purgeRetryMaxDelay  = 30 * time.Second
	// purgeRetryMaxAge bounds how long a failed purge is retried. Until it
	// succeeds, a cache hit keeps renewing the stale entry, so traffic for the
	// purged sandbox may still reach the new owner of its addresses: retry
	// for a long time rather than a few seconds. The bound exists because a
	// replica that never answers (e.g. a stale static admin URL) would
	// otherwise keep every purge, including every destroy, queued forever.
	// Giving up is counted for alerting.
	purgeRetryMaxAge  = time.Hour
	purgeRetryTimeout = 10 * time.Second
)

var (
	purgeFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cube_route_owner_purge_failures_total",
		Help: "CubeProxy cache purges that failed after a sandbox route lost its dial fields or was deleted.",
	})
	purgeAbandonedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cube_route_owner_purge_abandoned_total",
		Help: "Failed CubeProxy cache purges given up after retrying for an hour. A replica that still holds the entry routes the sandbox's traffic to its former addresses until it restarts.",
	})
)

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

type purgeRetryEntry struct {
	attempts int       // background attempts made so far
	since    time.Time // last time a caller's purge failed
	next     time.Time // earliest next attempt
}

// purgeRetryQueue retries failed CubeProxy cache purges in the background
// with capped exponential backoff, deduplicated by sandbox and node.
type purgeRetryQueue struct {
	// purge is fixed at construction, so the worker never reads a package
	// variable that tests may be swapping.
	purge     func(context.Context, string, string) error
	now       func() time.Time
	autoStart bool
	once      sync.Once

	mu      sync.Mutex
	pending map[purgeRetryKey]*purgeRetryEntry
}

func newPurgeRetryQueue(purge func(context.Context, string, string) error, autoStart bool) *purgeRetryQueue {
	return &purgeRetryQueue{
		purge:     purge,
		now:       time.Now,
		autoStart: autoStart,
		pending:   make(map[purgeRetryKey]*purgeRetryEntry),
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
	now := q.now()
	q.mu.Lock()
	if e, exists := q.pending[key]; exists {
		// A new failure may cover a newly warmed cache entry, so it gets the
		// full retry window again. The backoff is kept: repeated failures
		// must not make the queue hammer an unreachable replica.
		e.since = now
	} else {
		q.pending[key] = &purgeRetryEntry{since: now, next: now.Add(purgeRetryBaseDelay)}
	}
	q.mu.Unlock()
	if q.autoStart {
		q.once.Do(func() { go q.worker() })
	}
}

// worker drains pending purges for the life of the process.
func (q *purgeRetryQueue) worker() {
	ticker := time.NewTicker(purgeRetryTick)
	defer ticker.Stop()
	for range ticker.C {
		q.retryDue()
	}
}

// retryDue makes one attempt for every purge whose backoff has elapsed. It
// never holds the lock while calling CubeProxy, so a slow replica cannot
// stall enqueues.
func (q *purgeRetryQueue) retryDue() {
	now := q.now()
	q.mu.Lock()
	var due []purgeRetryKey
	for k, e := range q.pending {
		if !now.Before(e.next) {
			due = append(due, k)
		}
	}
	q.mu.Unlock()
	if len(due) == 0 {
		return
	}

	for _, key := range due {
		ctx, cancel := context.WithTimeout(context.Background(), purgeRetryTimeout)
		err := q.purge(ctx, key.sandboxID, key.nodeIP)
		cancel()

		q.mu.Lock()
		e, ok := q.pending[key]
		if !ok {
			q.mu.Unlock()
			continue
		}
		e.attempts++
		attempts := e.attempts
		if err == nil {
			delete(q.pending, key)
			q.mu.Unlock()
			log.G(ctx).Infof("cubeproxy: background purge of sandbox %s succeeded after %d attempts",
				key.sandboxID, attempts)
			continue
		}
		now := q.now()
		if age := now.Sub(e.since); age >= purgeRetryMaxAge {
			delete(q.pending, key)
			q.mu.Unlock()
			purgeAbandonedTotal.Inc()
			log.G(ctx).Errorf("cubeproxy: gave up purging cache of sandbox %s after %d attempts over %s; "+
				"restart any CubeProxy replica that still routes it: %v", key.sandboxID, attempts, age, err)
			continue
		}
		e.next = now.Add(purgeRetryDelay(attempts))
		q.mu.Unlock()
	}
}

// purgeRetryDelay doubles from purgeRetryBaseDelay after each failed
// attempt, capped at purgeRetryMaxDelay.
func purgeRetryDelay(attempts int) time.Duration {
	d := purgeRetryBaseDelay
	for i := 1; i < attempts && d < purgeRetryMaxDelay; i++ {
		d *= 2
	}
	if d > purgeRetryMaxDelay {
		d = purgeRetryMaxDelay
	}
	return d
}
