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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
)

// withStreamOn points the stream seams at a throwaway miniredis.
func withStreamOn(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	origAdd, origRead, origRev := redisXAddFn, redisXReadFn, redisXRevRangeFn
	t.Cleanup(func() { redisXAddFn, redisXReadFn, redisXRevRangeFn = origAdd, origRead, origRev })
	redisXAddFn, redisXReadFn, redisXRevRangeFn =
		doOnServer(server, "XADD"), doOnServer(server, "XREAD"), doOnServer(server, "XREVRANGE")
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
		SandboxID: sandboxID, Origin: routeEventReplicaID,
	})
}

// publishPeerRouteEvent writes one entry as another replica would, so the
// local consumer does not skip it as its own echo.
func publishPeerRouteEvent(t *testing.T, ctx context.Context, id string) {
	t.Helper()
	require.NoError(t, publishSandboxRouteEventOnce(ctx, routeEvent{
		SandboxID: id, Origin: "peer-" + t.Name(),
	}))
}

func drainRouteEvents(t *testing.T) {
	t.Helper()
	for {
		select {
		case <-routeEventQueue:
		default:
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
	drainRouteEvents(t)
	t.Cleanup(func() { drainRouteEvents(t) })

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

	routeEventQueue <- routeEvent{SandboxID: "sb-panic", Origin: routeEventReplicaID}
	routeEventQueue <- routeEvent{SandboxID: "sb-after", Origin: routeEventReplicaID}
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
	t.Cleanup(func() { drainRouteEvents(t) })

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
			publishPeerRouteEvent(t, ctx, id)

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
	t.Cleanup(func() { drainRouteEvents(t) })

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
	publishPeerRouteEvent(t, ctx, id)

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
	publishPeerRouteEvent(t, context.Background(), id)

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

	applySandboxRouteEvent(routeEvent{SandboxID: id, Origin: routeEventReplicaID})
	require.NotNil(t, GetFreshSandboxCache(id), "the writer's own event must be skipped")

	applySandboxRouteEvent(routeEvent{SandboxID: id, Origin: "another-replica"})
	assert.Nil(t, GetFreshSandboxCache(id), "a peer event must expire the entry")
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

// TestRouteEventsLegacyEntryInvalidates: an entry without origin still
// invalidates the route.
func TestRouteEventsLegacyEntryInvalidates(t *testing.T) {
	const id = "sb-legacy-event"
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	t.Cleanup(func() { DeleteSandboxCache(id) })

	applySandboxRouteEvent(routeEvent{SandboxID: id})
	assert.Nil(t, GetFreshSandboxCache(id), "a legacy entry must invalidate the route")
}
