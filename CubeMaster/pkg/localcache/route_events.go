// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

const (
	// routeEventsFieldSandboxID is required; origin and op are optional for
	// rolling upgrades.
	routeEventsFieldSandboxID = "sandbox_id"
	routeEventsFieldOrigin    = "origin"
	routeEventsFieldOp        = "op"

	routeOpInvalidate = "invalidate"
	routeOpDelete     = "delete"

	// routeEventsMaxLen bounds stream growth on Redis.
	routeEventsMaxLen = 100000
	// routeEventsRetryWait is the pause between consumer retries.
	routeEventsRetryWait = time.Second
	// routeEventQueueSize absorbs bursts; a full queue drops.
	routeEventQueueSize = 4096
	// routeEventPublishRetries is the per-event XADD attempt budget.
	routeEventPublishRetries = 2
	// routeEventDropLogEvery spaces the queue-full log.
	routeEventDropLogEvery = 10 * time.Second
)

// routeEventsBlock is the XREAD BLOCK; keep it below the Redis read timeout.
var routeEventsBlock = 3 * time.Second

// routeEventPublishRetryWait separates publication attempts.
const routeEventPublishRetryWait = 50 * time.Millisecond

// routeEventReplicaID lets a consumer skip its own publication.
var routeEventReplicaID = uuid.NewString()

var (
	// routeEventDropped counts drops not yet logged; routeEventDropLogAt is
	// the last log time in unix nanos.
	routeEventDropped   atomic.Int64
	routeEventDropLogAt atomic.Int64

	// redisXAddFn and the range/read functions are test seams.
	redisXAddFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XADD", args...)
	}
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XREAD", args...)
	}
	redisXRevRangeFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XREVRANGE", args...)
	}
	redisXRangeFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XRANGE", args...)
	}
)

// routeEvent is one invalidation hint; an empty Op means invalidate.
type routeEvent struct {
	SandboxID string
	Op        string
	Origin    string
}

// routeEventQueueState coalesces pending IDs and keeps the latest op.
type routeEventQueueState struct {
	mu       sync.Mutex
	order    []string
	head     int
	ops      map[string]string
	capacity int
	notify   chan struct{}
}

func newRouteEventQueue(capacity int) *routeEventQueueState {
	return &routeEventQueueState{
		ops:      make(map[string]string, capacity),
		capacity: capacity,
		notify:   make(chan struct{}, 1),
	}
}

var routeEventQueue = newRouteEventQueue(routeEventQueueSize)

// enqueue records id with op; false means the queue is full.
func (q *routeEventQueueState) enqueue(id, op string) bool {
	q.mu.Lock()
	if _, pending := q.ops[id]; !pending {
		if len(q.order)-q.head >= q.capacity {
			q.mu.Unlock()
			return false
		}
		// Reclaim the consumed prefix.
		if q.head > 0 && q.head*2 >= len(q.order) {
			n := copy(q.order, q.order[q.head:])
			for i := n; i < len(q.order); i++ {
				q.order[i] = ""
			}
			q.order = q.order[:n]
			q.head = 0
		}
		q.order = append(q.order, id)
	}
	q.ops[id] = op
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

// dequeue returns the oldest pending event.
func (q *routeEventQueueState) dequeue() (routeEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.head >= len(q.order) {
		q.order = q.order[:0]
		q.head = 0
		return routeEvent{}, false
	}
	id := q.order[q.head]
	q.order[q.head] = ""
	q.head++
	op := q.ops[id]
	delete(q.ops, id)
	if q.head == len(q.order) {
		// Drained: reuse the backing array.
		q.order = q.order[:0]
		q.head = 0
	}
	return routeEvent{SandboxID: id, Op: op, Origin: routeEventReplicaID}, true
}

func (q *routeEventQueueState) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.order) - q.head
}

// PublishSandboxRouteInvalidate expires the local entry and queues a hint for
// every other replica.
func PublishSandboxRouteInvalidate(ctx context.Context, sandboxID string) {
	publishSandboxRouteEvent(ctx, sandboxID, routeOpInvalidate)
}

// PublishSandboxRouteDelete expires the local entry and asks peers to
// tombstone the ID.
func PublishSandboxRouteDelete(ctx context.Context, sandboxID string) {
	publishSandboxRouteEvent(ctx, sandboxID, routeOpDelete)
}

func publishSandboxRouteEvent(ctx context.Context, sandboxID, op string) {
	if sandboxID == "" {
		return
	}
	ExpireSandboxCache(sandboxID)
	if !routeEventQueue.enqueue(sandboxID, op) {
		recordRouteEventPublish(op, "queue_full")
		if dropped, ok := takeRouteEventDropLog(time.Now()); ok {
			log.G(ctx).Errorf("sandbox route event queue full, dropped %d hints, latest sandbox=%s", dropped, sandboxID)
		}
	}
}

// takeRouteEventDropLog counts one drop and reports the batch to log, at most
// once per routeEventDropLogEvery.
func takeRouteEventDropLog(now time.Time) (int64, bool) {
	routeEventDropped.Add(1)
	last := routeEventDropLogAt.Load()
	if now.UnixNano()-last < int64(routeEventDropLogEvery) ||
		!routeEventDropLogAt.CompareAndSwap(last, now.UnixNano()) {
		return 0, false
	}
	return routeEventDropped.Swap(0), true
}

// runSandboxRouteEventsPublisher drains the queue until ctx ends.
func (l *local) runSandboxRouteEventsPublisher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-routeEventQueue.notify:
			for {
				ev, ok := routeEventQueue.dequeue()
				if !ok {
					break
				}
				// Recover so a publish panic cannot kill the process.
				recov.WithRecover(func() {
					publishSandboxRouteEventWithRetry(ctx, ev)
				}, func(panicError interface{}) {
					CubeLog.WithContext(ctx).Errorf("sandbox route event publish panic:%v", panicError)
				})
				if ctx.Err() != nil {
					return
				}
			}
		}
	}
}

// publishSandboxRouteEventWithRetry retries a transient XADD failure once.
func publishSandboxRouteEventWithRetry(ctx context.Context, ev routeEvent) {
	var err error
	for attempt := 0; attempt < routeEventPublishRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(routeEventPublishRetryWait):
			}
		}
		if err = publishSandboxRouteEventOnce(ctx, ev); err == nil {
			recordRouteEventPublish(ev.Op, "ok")
			return
		}
		recordRouteEventPublish(ev.Op, "error")
	}
	recordRouteEventPublish(ev.Op, "retry_exhausted")
	log.G(ctx).Errorf("sandbox route event publish failed, sandbox=%s op=%s: %v",
		ev.SandboxID, opLabel(ev.Op), err)
}

func opLabel(op string) string {
	if op == "" {
		return routeOpInvalidate
	}
	return op
}

// publishSandboxRouteEventOnce XADDs one hint; origin and op are optional.
func publishSandboxRouteEventOnce(ctx context.Context, ev routeEvent) error {
	args := []interface{}{
		rediskey.SandboxRouteEvents(),
		"MAXLEN", "~", strconv.Itoa(routeEventsMaxLen), "*",
		routeEventsFieldSandboxID, ev.SandboxID,
	}
	if ev.Origin != "" {
		args = append(args, routeEventsFieldOrigin, ev.Origin)
	}
	if ev.Op != "" {
		args = append(args, routeEventsFieldOp, ev.Op)
	}
	_, err := redisXAddFn(args...)
	return err
}

// publishSandboxRouteInvalidateOnce publishes one invalidate hint.
func publishSandboxRouteInvalidateOnce(ctx context.Context, sandboxID string) {
	_ = publishSandboxRouteEventOnce(ctx, routeEvent{
		SandboxID: sandboxID, Op: routeOpInvalidate, Origin: routeEventReplicaID,
	})
}

// runSandboxRouteEventsConsumer retries tip discovery and survives a read panic.
func (l *local) runSandboxRouteEventsConsumer(ctx context.Context) {
	cursor := ""
	for ctx.Err() == nil {
		recov.WithRecover(func() {
			if cursor == "" {
				id, err := latestSandboxRouteEventID()
				if err != nil {
					CubeLog.WithContext(ctx).Errorf("sandbox route event cursor: %v", err)
					return
				}
				cursor = id
			}
			consumeSandboxRouteEvents(ctx, &cursor)
		}, func(panicError interface{}) {
			CubeLog.WithContext(ctx).Errorf("sandbox route event consumer panic: %v", panicError)
		})
		if !waitSandboxRouteEvents(ctx) {
			return
		}
	}
}

// waitSandboxRouteEvents pauses between attempts; false means cancelled.
func waitSandboxRouteEvents(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(routeEventsRetryWait):
		return true
	}
}

// consumeSandboxRouteEvents applies events forward from *cursor; it is updated
// in place so a panic does not replay the stream.
func consumeSandboxRouteEvents(ctx context.Context, cursor *string) {
	failing := false
	for {
		if ctx.Err() != nil {
			return
		}
		events, next, err := readSandboxRouteEvents(*cursor, routeEventsBlock)
		if err != nil {
			if !failing {
				CubeLog.WithContext(ctx).Errorf("sandbox route event consume: %v", err)
			}
			failing = true
			select {
			case <-ctx.Done():
				return
			case <-time.After(routeEventsRetryWait):
			}
			continue
		}
		if failing {
			failing = false
			if reset, reason, ok := resyncSandboxRouteCursor(*cursor); ok {
				*cursor = reset
				recordRouteResync(reason)
			}
		}
		for _, ev := range events {
			applySandboxRouteEvent(ev)
		}
		if next != "" {
			*cursor = next
		}
	}
}

// applySandboxRouteEvent applies one hint locally.
func applySandboxRouteEvent(ev routeEvent) {
	if ev.SandboxID == "" {
		recordRouteEventConsume(ev.Op, "invalid")
		return
	}
	if ev.Origin != "" && ev.Origin == routeEventReplicaID {
		recordRouteEventConsume(ev.Op, "self_skipped")
		return
	}
	if ev.Op == routeOpDelete {
		TombstoneSandboxCacheIfPresent(ev.SandboxID)
	} else {
		ExpireSandboxCache(ev.SandboxID)
	}
	recordRouteEventConsume(ev.Op, "applied")
}

// resyncSandboxRouteCursor detects a reset stream or a trim gap on reconnect
// and expires routable entries.
func resyncSandboxRouteCursor(cursor string) (nextCursor, reason string, ok bool) {
	if cursor == "" {
		return "", "", false
	}
	tip, err := latestSandboxRouteEventID()
	if err != nil {
		return "", "", false
	}
	if tip == "0-0" || streamIDLess(tip, cursor) {
		ExpireAllSandboxCache()
		return tip, "stream_reset", true
	}
	oldest, err := oldestSandboxRouteEventID()
	if err != nil || oldest == "" {
		return "", "", false
	}
	if streamIDLess(cursor, oldest) {
		// Entries between the cursor and the oldest survivor are gone.
		ExpireAllSandboxCache()
		return cursor, "trim_gap", true
	}
	return "", "", false
}

// streamIDLess reports a < b for Redis stream IDs ("ms-seq").
func streamIDLess(a, b string) bool {
	am, as, aok := splitStreamID(a)
	bm, bs, bok := splitStreamID(b)
	if !aok || !bok {
		return false
	}
	if am != bm {
		return am < bm
	}
	return as < bs
}

func splitStreamID(id string) (int64, int64, bool) {
	for i := 0; i < len(id); i++ {
		if id[i] == '-' {
			ms, err1 := strconv.ParseInt(id[:i], 10, 64)
			seq, err2 := strconv.ParseInt(id[i+1:], 10, 64)
			return ms, seq, err1 == nil && err2 == nil
		}
	}
	return 0, 0, false
}

// readSandboxRouteEvents runs one XREAD BLOCK and decodes the events.
// next is "" when nothing arrived, so the caller keeps its cursor.
func readSandboxRouteEvents(cursor string, block time.Duration) ([]routeEvent, string, error) {
	reply, err := redisXReadFn("COUNT", 100, "BLOCK", block.Milliseconds(),
		"STREAMS", rediskey.SandboxRouteEvents(), cursor)
	if err != nil {
		if errors.Is(err, redis.ErrNil) {
			return nil, "", nil
		}
		return nil, "", err
	}
	if reply == nil {
		// BLOCK timed out: server replied with a null multi-bulk.
		return nil, "", nil
	}
	streams, err := redis.Values(reply, nil)
	if err != nil {
		return nil, "", err
	}
	var events []routeEvent
	next := ""
	for _, rawStream := range streams {
		stream, err := redis.Values(rawStream, nil)
		if err != nil || len(stream) != 2 {
			continue
		}
		messages, err := redis.Values(stream[1], nil)
		if err != nil {
			continue
		}
		for _, rawMessage := range messages {
			id, fields := routeEventEntry(rawMessage)
			if id == "" {
				continue
			}
			// Advance past a malformed entry so it cannot wedge the loop.
			next = id
			sandboxID := fields[routeEventsFieldSandboxID]
			if sandboxID == "" {
				continue
			}
			events = append(events, routeEvent{
				SandboxID: sandboxID,
				Op:        fields[routeEventsFieldOp],
				Origin:    fields[routeEventsFieldOrigin],
			})
		}
	}
	return events, next, nil
}

// latestSandboxRouteEventID returns the last entry ID, or "0-0".
func latestSandboxRouteEventID() (string, error) {
	reply, err := redisXRevRangeFn(rediskey.SandboxRouteEvents(), "+", "-", "COUNT", 1)
	if err != nil {
		return "", err
	}
	if reply == nil {
		return "0-0", nil
	}
	entries, err := redis.Values(reply, nil)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "0-0", nil
	}
	id, _ := routeEventEntry(entries[0])
	if id == "" {
		return "", errors.New("invalid sandbox route event tip")
	}
	return id, nil
}

// oldestSandboxRouteEventID returns the first surviving entry ID, or "".
func oldestSandboxRouteEventID() (string, error) {
	reply, err := redisXRangeFn(rediskey.SandboxRouteEvents(), "-", "+", "COUNT", 1)
	if err != nil {
		return "", err
	}
	if reply == nil {
		return "", nil
	}
	entries, err := redis.Values(reply, nil)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	id, _ := routeEventEntry(entries[0])
	if id == "" {
		return "", errors.New("invalid sandbox route event head")
	}
	return id, nil
}

// routeEventEntry decodes one stream entry.
func routeEventEntry(raw interface{}) (string, map[string]string) {
	entry, err := redis.Values(raw, nil)
	if err != nil || len(entry) != 2 {
		return "", nil
	}
	id, err := redis.String(entry[0], nil)
	if err != nil || id == "" {
		return "", nil
	}
	fields, err := redis.StringMap(entry[1], nil)
	if err != nil {
		return id, nil
	}
	return id, fields
}
