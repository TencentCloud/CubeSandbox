// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
)

// withStreamOn points the stream seams at a throwaway miniredis.
func withStreamOn(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	origAdd, origRead, origRev, origRange := redisXAddFn, redisXReadFn, redisXRevRangeFn, redisXRangeFn
	t.Cleanup(func() {
		redisXAddFn, redisXReadFn, redisXRevRangeFn, redisXRangeFn = origAdd, origRead, origRev, origRange
	})
	redisXAddFn, redisXReadFn, redisXRevRangeFn, redisXRangeFn =
		doOnServer(server, "XADD"), doOnServer(server, "XREAD"), doOnServer(server, "XREVRANGE"), doOnServer(server, "XRANGE")
	return server
}

// shortRouteEventsBlock shrinks the XREAD BLOCK for the test.
func shortRouteEventsBlock(t *testing.T) {
	t.Helper()
	orig := routeEventsBlock
	routeEventsBlock = 20 * time.Millisecond
	t.Cleanup(func() { routeEventsBlock = orig })
}

// publishSandboxRouteInvalidateOnce writes one invalidate hint.
func publishSandboxRouteInvalidateOnce(ctx context.Context, sandboxID string) {
	_ = publishSandboxRouteEventOnce(ctx, routeEvent{
		SandboxID: sandboxID, Op: routeOpInvalidate, Origin: routeEventReplicaID,
	})
}

// publishPeerRouteEvent writes one entry as another replica would, so the
// local consumer does not skip it as its own echo.
func publishPeerRouteEvent(t *testing.T, ctx context.Context, id, op string) {
	t.Helper()
	require.NoError(t, publishSandboxRouteEventOnce(ctx, routeEvent{
		SandboxID: id, Op: op, Origin: "peer-" + t.Name(),
	}))
}

func drainRouteEventQueue(t *testing.T) {
	t.Helper()
	for {
		if _, ok := routeEventQueue.dequeue(); !ok {
			return
		}
	}
}

func TestPublishSandboxRouteInvalidateOnceXAddsTheID(t *testing.T) {
	server := withStreamOn(t)
	publishSandboxRouteInvalidateOnce(context.Background(), "sb-xadd")

	entries, err := server.Stream(rediskey.SandboxRouteEvents())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	fields := entryFields(t, entries[0].Values)
	assert.Equal(t, "sb-xadd", fields[routeEventsFieldSandboxID])
	assert.Equal(t, routeEventReplicaID, fields[routeEventsFieldOrigin])
	assert.Equal(t, routeOpInvalidate, fields[routeEventsFieldOp])
}

func entryFields(t *testing.T, values []string) map[string]string {
	t.Helper()
	require.Zero(t, len(values)%2, "stream fields must be key/value pairs")
	fields := make(map[string]string, len(values)/2)
	for i := 0; i+1 < len(values); i += 2 {
		fields[values[i]] = values[i+1]
	}
	return fields
}

// TestPublishSandboxRouteInvalidateOnceSwallowsFailure: fan-out is best-effort.
func TestPublishSandboxRouteInvalidateOnceSwallowsFailure(t *testing.T) {
	orig := redisXAddFn
	t.Cleanup(func() { redisXAddFn = orig })
	redisXAddFn = func(...interface{}) (interface{}, error) { return nil, errors.New("i/o timeout") }

	assert.NotPanics(t, func() {
		publishSandboxRouteInvalidateOnce(context.Background(), "sb-fail")
	})
}

// TestRunSandboxRouteEventsPublisherSurvivesPanic: a panicking publish must
// not stop later hints.
func TestRunSandboxRouteEventsPublisherSurvivesPanic(t *testing.T) {
	server := withStreamOn(t)
	add := redisXAddFn
	redisXAddFn = func(args ...interface{}) (interface{}, error) {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == routeEventsFieldSandboxID && args[i+1] == "sb-panic" {
				panic("redis conf is nil")
			}
		}
		return add(args...)
	}
	drainRouteEventQueue(t)
	t.Cleanup(func() { drainRouteEventQueue(t) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&local{}).runSandboxRouteEventsPublisher(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	routeEventQueue.enqueue("sb-panic", routeOpInvalidate)
	routeEventQueue.enqueue("sb-after", routeOpInvalidate)
	require.Eventually(t, func() bool {
		entries, _ := server.Stream(rediskey.SandboxRouteEvents())
		for _, e := range entries {
			for i := 0; i+1 < len(e.Values); i += 2 {
				if e.Values[i] == routeEventsFieldSandboxID && e.Values[i+1] == "sb-after" {
					return true
				}
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "the publisher must outlive a panic")
}

// TestPublishSandboxRouteInvalidateExpiresLocally: the writer must not keep
// serving the route it just declared stale.
func TestPublishSandboxRouteInvalidateExpiresLocally(t *testing.T) {
	const id = "sb-local-expire"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })
	t.Cleanup(func() { drainRouteEventQueue(t) })

	PublishSandboxRouteInvalidate(context.Background(), id)
	assert.Nil(t, GetFreshSandboxCache(id), "the publishing replica must drop freshness")
	assert.Equal(t, "10.0.0.1", GetSandboxCache(id).HostIP, "the stale value stays as a fallback")
}

func TestReadSandboxRouteEventsDecodesAndAdvancesCursor(t *testing.T) {
	server := withStreamOn(t)
	key := rediskey.SandboxRouteEvents()
	server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-a"})
	server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-b"})

	events, next, err := readSandboxRouteEvents("$", 10*time.Millisecond)
	require.NoError(t, err)
	assert.Empty(t, events, "reading from $ waits for new entries")
	assert.Empty(t, next)

	events, next, err = readSandboxRouteEvents("0-0", 10*time.Millisecond)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "sb-a", events[0].SandboxID)
	assert.Equal(t, "sb-b", events[1].SandboxID)
	assert.NotEmpty(t, next)

	// Resuming from the returned cursor must not replay the same entries.
	events, _, err = readSandboxRouteEvents(next, 10*time.Millisecond)
	require.NoError(t, err)
	assert.Empty(t, events)
}

func TestReadSandboxRouteEventsContinuesAfterTrim(t *testing.T) {
	server := withStreamOn(t)
	key := rediskey.SandboxRouteEvents()
	first, err := server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-a"})
	require.NoError(t, err)
	_, err = server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-b"})
	require.NoError(t, err)
	third, err := server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-c"})
	require.NoError(t, err)
	_, err = doOnServer(server, "XTRIM")(key, "MAXLEN", 2)
	require.NoError(t, err)

	events, next, err := readSandboxRouteEvents(first, 10*time.Millisecond)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "sb-b", events[0].SandboxID)
	assert.Equal(t, "sb-c", events[1].SandboxID)
	assert.Equal(t, third, next)
}

// TestReadSandboxRouteEventsAdvancesPastMalformedEntry: one bad field set must
// not wedge the consumer on the same ID forever.
func TestReadSandboxRouteEventsAdvancesPastMalformedEntry(t *testing.T) {
	server := withStreamOn(t)
	server.XAdd(rediskey.SandboxRouteEvents(), "*", []string{"unrelated", "x"})

	events, next, err := readSandboxRouteEvents("0-0", 10*time.Millisecond)
	require.NoError(t, err)
	assert.Empty(t, events)
	assert.NotEmpty(t, next, "cursor must still advance")
}

// TestConsumeSandboxRouteEventsExpiresTheLocalEntry covers an event appended
// while the consumer is blocked, from a cold start and from behind the tip.
func TestConsumeSandboxRouteEventsExpiresTheLocalEntry(t *testing.T) {
	tests := []struct {
		name   string
		cursor func(t *testing.T, server *miniredis.Miniredis) string
	}{
		{name: "from the start", cursor: func(*testing.T, *miniredis.Miniredis) string { return "0-0" }},
		{name: "behind the tip", cursor: func(t *testing.T, server *miniredis.Miniredis) string {
			id, err := server.XAdd(rediskey.SandboxRouteEvents(), "*", []string{routeEventsFieldSandboxID, "sb-old"})
			require.NoError(t, err)
			return id
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const id = "sb-consumed"
			server := withStreamOn(t)
			shortRouteEventsBlock(t)
			cursor := tt.cursor(t, server)
			SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
			t.Cleanup(func() { DeleteSandboxCache(id) })
			require.NotNil(t, GetFreshSandboxCache(id))

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				consumeSandboxRouteEvents(ctx, &cursor)
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			require.Eventually(t, func() bool { return server.CommandCount() > 0 }, time.Second, 5*time.Millisecond)
			publishPeerRouteEvent(t, ctx, id, routeOpInvalidate)

			require.Eventually(t, func() bool {
				return GetFreshSandboxCache(id) == nil
			}, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, "10.0.0.1", GetSandboxCache(id).HostIP, "expiry keeps the value as a fallback")
			cancel()
			<-done
		})
	}
}

func TestSandboxRouteInvalidateFlowsFromProxyWriteToConsumer(t *testing.T) {
	ensureTestMiniredis(t)
	withStreamOn(t)
	shortRouteEventsBlock(t)
	const id = "sb-route-events-e2e"
	DeleteSandboxCache(id)
	t.Cleanup(func() { DeleteSandboxCache(id) })
	t.Cleanup(func() { drainRouteEventQueue(t) })

	ctx, cancel := context.WithCancel(context.Background())
	consumerDone := make(chan struct{})
	// Tip discovery precedes the first read; publishing after it keeps the
	// cursor behind the event.
	firstRead := make(chan struct{}, 1)
	read := redisXReadFn
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		select {
		case firstRead <- struct{}{}:
		default:
		}
		return read(args...)
	}
	t.Cleanup(func() { redisXReadFn = read })
	go func() {
		(&local{}).runSandboxRouteEventsConsumer(ctx)
		close(consumerDone)
	}()
	t.Cleanup(func() {
		cancel()
		<-consumerDone
	})
	select {
	case <-firstRead:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not reach its first read")
	}

	// Model a peer replica's cache first; the event must expire it.
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	require.NotNil(t, GetFreshSandboxCache(id))
	// Model another replica's publication; this process's own events are
	// skipped as self-echo.
	publishPeerRouteEvent(t, ctx, id, routeOpInvalidate)

	publisherDone := make(chan struct{})
	go func() {
		(&local{}).runSandboxRouteEventsPublisher(ctx)
		close(publisherDone)
	}()
	t.Cleanup(func() {
		cancel()
		<-publisherDone
	})

	require.Eventually(t, func() bool { return GetFreshSandboxCache(id) == nil },
		5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "10.0.0.1", GetSandboxCache(id).HostIP)
}

func TestConsumeSandboxRouteEventsRecoversAfterReadError(t *testing.T) {
	withStreamOn(t)
	shortRouteEventsBlock(t)
	read := redisXReadFn
	calls := 0
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("temporary read failure")
		}
		return read(args...)
	}
	const id = "sb-route-events-retry"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })
	publishPeerRouteEvent(t, context.Background(), id, routeOpInvalidate)

	ctx, cancel := context.WithCancel(context.Background())
	cursor := "0-0"
	done := make(chan struct{})
	go func() {
		consumeSandboxRouteEvents(ctx, &cursor)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool { return GetFreshSandboxCache(id) == nil },
		5*time.Second, 10*time.Millisecond)
}

// TestRunSandboxRouteEventsConsumerSurvivesPanic: a Redis panic must not end
// the consumer, whether it hits tip discovery or a read.
func TestRunSandboxRouteEventsConsumerSurvivesPanic(t *testing.T) {
	tests := []struct {
		name string
		hook func(t *testing.T) *atomic.Int32
	}{
		{name: "tip discovery", hook: func(t *testing.T) *atomic.Int32 {
			var calls atomic.Int32
			orig := redisXRevRangeFn
			t.Cleanup(func() { redisXRevRangeFn = orig })
			redisXRevRangeFn = func(...interface{}) (interface{}, error) {
				calls.Add(1)
				panic("redis conf is nil")
			}
			return &calls
		}},
		{name: "read", hook: func(t *testing.T) *atomic.Int32 {
			var calls atomic.Int32
			orig := redisXReadFn
			t.Cleanup(func() { redisXReadFn = orig })
			redisXReadFn = func(...interface{}) (interface{}, error) {
				calls.Add(1)
				panic("redis conf is nil")
			}
			return &calls
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStreamOn(t)
			calls := tt.hook(t)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				(&local{}).runSandboxRouteEventsConsumer(ctx)
				close(done)
			}()

			require.Eventually(t, func() bool { return calls.Load() >= 2 },
				5*time.Second, 10*time.Millisecond, "the consumer must retry after a panic")
			cancel()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("consumer did not stop after cancel")
			}
		})
	}
}

// TestRunSandboxRouteEventsConsumerStopsOnCancel: shutdown must not hang.
func TestRunSandboxRouteEventsConsumerStopsOnCancel(t *testing.T) {
	withStreamOn(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&local{}).runSandboxRouteEventsConsumer(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("consumer did not stop after cancel")
	}
}

// TestLatestSandboxRouteEventID: the cursor must be a concrete ID, not "$".
func TestLatestSandboxRouteEventID(t *testing.T) {
	server := withStreamOn(t)

	cursor, err := latestSandboxRouteEventID()
	require.NoError(t, err)
	assert.Equal(t, "0-0", cursor, "an absent stream starts at 0-0")

	first, err := server.XAdd(rediskey.SandboxRouteEvents(), "*", []string{routeEventsFieldSandboxID, "sb-a"})
	require.NoError(t, err)
	second, err := server.XAdd(rediskey.SandboxRouteEvents(), "*", []string{routeEventsFieldSandboxID, "sb-b"})
	require.NoError(t, err)
	assert.NotEqual(t, first, second)

	cursor, err = latestSandboxRouteEventID()
	require.NoError(t, err)
	assert.Equal(t, second, cursor)
}

func TestConsumerDoesNotReplayAfterTipReadError(t *testing.T) {
	server := withStreamOn(t)
	shortRouteEventsBlock(t)
	const id = "sb-tip-retry"
	_, err := server.XAdd(rediskey.SandboxRouteEvents(), "*", []string{routeEventsFieldSandboxID, id})
	require.NoError(t, err)
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	revRange := redisXRevRangeFn
	revCalls := 0
	redisXRevRangeFn = func(args ...interface{}) (interface{}, error) {
		revCalls++
		if revCalls == 1 {
			return nil, errors.New("temporary tip failure")
		}
		return revRange(args...)
	}
	read := redisXReadFn
	readCalls := 0
	settled := make(chan struct{})
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		reply, err := read(args...)
		readCalls++
		if readCalls == 2 {
			close(settled)
		}
		return reply, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&local{}).runSandboxRouteEventsConsumer(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not finish two read rounds")
	}
	assert.NotNil(t, GetFreshSandboxCache(id), "a tip lookup failure must not replay history")
}

func TestTakeRouteEventDropLogRateLimits(t *testing.T) {
	routeEventDropped.Store(0)
	routeEventDropLogAt.Store(0)
	t.Cleanup(func() {
		routeEventDropped.Store(0)
		routeEventDropLogAt.Store(0)
	})

	now := time.Unix(1000, 0)
	if _, ok := takeRouteEventDropLog(now); !ok {
		t.Fatal("the first drop should log")
	}
	n, ok := takeRouteEventDropLog(now.Add(time.Second))
	assert.False(t, ok, "a second drop within the window must not log")
	assert.Zero(t, n)

	_, ok = takeRouteEventDropLog(now.Add(routeEventDropLogEvery + time.Second))
	assert.True(t, ok, "the window must reopen")
}

// TestRouteEventsSkipsSelfOrigin: a replica must not re-expire the entry it
// just wrote when its own hint comes back through the stream.
func TestRouteEventsSkipsSelfOrigin(t *testing.T) {
	const id = "sb-self-origin"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	applySandboxRouteEvent(routeEvent{
		SandboxID: id, Op: routeOpInvalidate, Origin: routeEventReplicaID,
	})
	require.NotNil(t, GetFreshSandboxCache(id), "the writer's own event must be skipped")

	applySandboxRouteEvent(routeEvent{
		SandboxID: id, Op: routeOpInvalidate, Origin: "another-replica",
	})
	assert.Nil(t, GetFreshSandboxCache(id), "a peer event must expire the entry")
}

// TestRouteEventsDeleteOpTombstonesExistingOnly: a delete hint tombstones a
// cached ID and never allocates an entry for an unknown one.
func TestRouteEventsDeleteOpTombstonesExistingOnly(t *testing.T) {
	const id = "sb-delete-op"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	applySandboxRouteEvent(routeEvent{SandboxID: id, Op: routeOpDelete, Origin: "peer"})
	assert.True(t, IsTombstone(GetSandboxCache(id)))

	const unknown = "sb-delete-unknown"
	DeleteSandboxCache(unknown)
	applySandboxRouteEvent(routeEvent{SandboxID: unknown, Op: routeOpDelete, Origin: "peer"})
	assert.Nil(t, GetSandboxCache(unknown), "an unknown ID must not gain an entry")
}

// TestRouteEventsCoalescingLatestOpWins: a pending ID keeps only its newest op
// and is queued once.
func TestRouteEventsCoalescingLatestOpWins(t *testing.T) {
	q := newRouteEventQueue(4)
	require.True(t, q.enqueue("sb-a", routeOpDelete))
	require.True(t, q.enqueue("sb-a", routeOpInvalidate))
	assert.Equal(t, 1, q.pending())

	ev, ok := q.dequeue()
	require.True(t, ok)
	assert.Equal(t, "sb-a", ev.SandboxID)
	assert.Equal(t, routeOpInvalidate, ev.Op, "the later invalidate must win")
	assert.Zero(t, q.pending())

	small := newRouteEventQueue(1)
	require.True(t, small.enqueue("sb-1", routeOpInvalidate))
	assert.False(t, small.enqueue("sb-2", routeOpInvalidate), "a full queue must refuse a new ID")
	assert.True(t, small.enqueue("sb-1", routeOpDelete), "an already pending ID still merges when full")
}

// TestRouteEventsConsumerPanicPreservesCursor: a panic between reads must not
// drop the consumer back to the startup cursor.
func TestRouteEventsConsumerPanicPreservesCursor(t *testing.T) {
	server := withStreamOn(t)
	shortRouteEventsBlock(t)
	id, err := server.XAdd(rediskey.SandboxRouteEvents(), "*", []string{routeEventsFieldSandboxID, "sb-cursor"})
	require.NoError(t, err)

	read := redisXReadFn
	reads := 0
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		reads++
		if reads > 1 {
			panic("panic after the first batch")
		}
		return read(args...)
	}

	cursor := "0-0"
	func() {
		defer func() { _ = recover() }()
		consumeSandboxRouteEvents(context.Background(), &cursor)
	}()
	redisXReadFn = read
	assert.Equal(t, id, cursor, "the cursor must keep the last consumed ID")

	// The panic is recovered by the caller loop; the next read starts after
	// the consumed entry and must not replay it.
	events, _, err := readSandboxRouteEvents(cursor, 10*time.Millisecond)
	require.NoError(t, err)
	assert.Empty(t, events)
}

// TestRouteEventsStreamResetExpiresAllCache: a reset stream (empty or a tip
// behind the cursor) expires routable entries but keeps tombstones.
func TestRouteEventsStreamResetExpiresAllCache(t *testing.T) {
	withStreamOn(t)
	const id = "sb-reset"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })
	const gone = "sb-reset-tombstone"
	TombstoneSandboxCache(gone)
	t.Cleanup(func() { DeleteSandboxCache(gone) })

	reset, reason, ok := resyncSandboxRouteCursor("9999999999999-0")
	require.True(t, ok)
	assert.Equal(t, "0-0", reset)
	assert.Equal(t, "stream_reset", reason)
	assert.Nil(t, GetFreshSandboxCache(id), "a reset must expire routable entries")
	assert.True(t, IsTombstone(GetSandboxCache(gone)), "tombstones must survive a reset")
}

// TestRouteEventsTrimGapExpiresAllCache covers a reconnect after MAXLEN
// trimmed the entries the cursor would have resumed from.
func TestRouteEventsTrimGapExpiresAllCache(t *testing.T) {
	server := withStreamOn(t)
	key := rediskey.SandboxRouteEvents()
	const id = "sb-trim-gap"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	first, err := server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-old"})
	require.NoError(t, err)
	_, err = server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-mid"})
	require.NoError(t, err)
	_, err = server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-new"})
	require.NoError(t, err)
	_, err = doOnServer(server, "XTRIM")(key, "MAXLEN", 1)
	require.NoError(t, err)

	next, reason, ok := resyncSandboxRouteCursor(first)
	require.True(t, ok)
	assert.Equal(t, first, next, "the surviving entries must still be consumed")
	assert.Equal(t, "trim_gap", reason)
	assert.Nil(t, GetFreshSandboxCache(id), "a trim gap must expire routable entries")
}

// TestPublishSandboxRouteEventRetryMetrics covers the success and exhaustion
// counters for the bounded publication retry.
func TestPublishSandboxRouteEventRetryMetrics(t *testing.T) {
	orig := redisXAddFn
	t.Cleanup(func() { redisXAddFn = orig })

	calls := 0
	redisXAddFn = func(...interface{}) (interface{}, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("transient")
		}
		return "1-1", nil
	}
	beforeOK := testutil.ToFloat64(routeEventsTotal.WithLabelValues("publish", "invalidate", "ok"))
	publishSandboxRouteEventWithRetry(context.Background(), routeEvent{
		SandboxID: "sb-retry-ok", Op: routeOpInvalidate, Origin: routeEventReplicaID,
	})
	assert.Equal(t, 2, calls)
	assert.Greater(t, testutil.ToFloat64(routeEventsTotal.WithLabelValues("publish", "invalidate", "ok")), beforeOK)

	calls = 0
	redisXAddFn = func(...interface{}) (interface{}, error) {
		calls++
		return nil, errors.New("down")
	}
	beforeExhausted := testutil.ToFloat64(routeEventsTotal.WithLabelValues("publish", "invalidate", "retry_exhausted"))
	publishSandboxRouteEventWithRetry(context.Background(), routeEvent{
		SandboxID: "sb-retry-fail", Op: routeOpInvalidate, Origin: routeEventReplicaID,
	})
	assert.Equal(t, routeEventPublishRetries, calls)
	assert.Greater(t, testutil.ToFloat64(routeEventsTotal.WithLabelValues("publish", "invalidate", "retry_exhausted")), beforeExhausted)
}

// TestRouteEventQueueReusesHead covers the head index reset across a full
// drain so the backing array is reused.
func TestRouteEventQueueReusesHead(t *testing.T) {
	q := newRouteEventQueue(4)
	for round := 0; round < 3; round++ {
		for _, id := range []string{"a", "b", "c"} {
			require.True(t, q.enqueue(id, routeOpInvalidate))
		}
		for _, want := range []string{"a", "b", "c"} {
			ev, ok := q.dequeue()
			require.True(t, ok)
			assert.Equal(t, want, ev.SandboxID)
		}
		_, ok := q.dequeue()
		assert.False(t, ok)
		assert.Zero(t, q.head)
	}
	assert.True(t, q.enqueue("d", routeOpDelete))
}

// TestRouteEventsLegacyEntryInvalidates: an entry without origin or op still
// invalidates the route.
func TestRouteEventsLegacyEntryInvalidates(t *testing.T) {
	const id = "sb-legacy-event"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	applySandboxRouteEvent(routeEvent{SandboxID: id})
	assert.Nil(t, GetFreshSandboxCache(id), "a legacy entry must invalidate the route")
}

// TestConsumerTrimGapExpiresCache: a cursor behind trimmed entries expires the
// cache on reconnect.
func TestConsumerTrimGapExpiresCache(t *testing.T) {
	server := withStreamOn(t)
	shortRouteEventsBlock(t)
	key := rediskey.SandboxRouteEvents()
	const id = "sb-consumer-trim"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	first, err := server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-old"})
	require.NoError(t, err)
	_, err = server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-mid"})
	require.NoError(t, err)
	_, err = server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-new"})
	require.NoError(t, err)

	before := testutil.ToFloat64(routeEventsTotal.WithLabelValues("resync", "cursor", "trim_gap"))
	read := redisXReadFn
	reads := 0
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		reads++
		if reads == 1 {
			return nil, errors.New("transient")
		}
		if reads == 2 {
			if _, err := doOnServer(server, "XTRIM")(key, "MAXLEN", 1); err != nil {
				t.Errorf("trim stream: %v", err)
			}
		}
		return read(args...)
	}
	t.Cleanup(func() { redisXReadFn = read })

	cursor := first
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		consumeSandboxRouteEvents(ctx, &cursor)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool { return GetFreshSandboxCache(id) == nil },
		5*time.Second, 10*time.Millisecond)
	assert.Greater(t, testutil.ToFloat64(routeEventsTotal.WithLabelValues("resync", "cursor", "trim_gap")), before)
}
