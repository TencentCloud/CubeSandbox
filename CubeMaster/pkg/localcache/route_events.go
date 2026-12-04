// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gomodule/redigo/redis"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

const (
	// routeEventsFieldSandboxID is the only field an entry carries.
	routeEventsFieldSandboxID = "sandbox_id"
	// routeEventsMaxLen bounds stream growth on Redis.
	routeEventsMaxLen = 100000
	// routeEventsRetryWait is the pause between consumer retries.
	routeEventsRetryWait = time.Second
	// routeEventQueueSize absorbs bursts; a full queue drops.
	routeEventQueueSize = 4096
	// routeEventDropLogEvery spaces the queue-full log.
	routeEventDropLogEvery = 10 * time.Second
)

// routeEventsBlock is the XREAD BLOCK; keep it below the Redis read timeout.
var routeEventsBlock = 3 * time.Second

var (
	routeEventQueue = make(chan string, routeEventQueueSize)

	// routeEventDropped counts drops not yet logged; routeEventDropLogAt is
	// the last log time in unix nanos.
	routeEventDropped   atomic.Int64
	routeEventDropLogAt atomic.Int64

	// redisXAddFn and redisXReadFn are test seams.
	redisXAddFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XADD", args...)
	}
	redisXReadFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XREAD", args...)
	}
	redisXRevRangeFn = func(args ...interface{}) (interface{}, error) {
		return wrapredis.GetRedis().Do("XREVRANGE", args...)
	}
)

// PublishSandboxRouteInvalidate expires the local entry and queues a hint for
// every other replica.
func PublishSandboxRouteInvalidate(ctx context.Context, sandboxID string) {
	if sandboxID == "" {
		return
	}
	ExpireSandboxCache(sandboxID)
	select {
	case routeEventQueue <- sandboxID:
	default:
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
		case sandboxID := <-routeEventQueue:
			// Recover so a publish panic cannot kill the process.
			recov.WithRecover(func() {
				publishSandboxRouteInvalidateOnce(ctx, sandboxID)
			}, func(panicError interface{}) {
				CubeLog.WithContext(ctx).Errorf("sandbox route event publish panic:%v", panicError)
			})
		}
	}
}

// publishSandboxRouteInvalidateOnce XADDs one hint; failure only logs.
func publishSandboxRouteInvalidateOnce(ctx context.Context, sandboxID string) {
	_, err := redisXAddFn(rediskey.SandboxRouteEvents(),
		"MAXLEN", "~", strconv.Itoa(routeEventsMaxLen), "*",
		routeEventsFieldSandboxID, sandboxID)
	if err != nil {
		log.G(ctx).Errorf("sandbox route event publish failed, sandbox=%s: %v", sandboxID, err)
	}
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
			consumeSandboxRouteEvents(ctx, cursor)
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

// consumeSandboxRouteEvents expires the local entry for every sandbox ID an
// event names, reading forward from startCursor.
func consumeSandboxRouteEvents(ctx context.Context, startCursor string) {
	cursor := startCursor
	failing := false
	for {
		if ctx.Err() != nil {
			return
		}
		sandboxIDs, next, err := readSandboxRouteEvents(cursor, routeEventsBlock)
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
		failing = false
		for _, sandboxID := range sandboxIDs {
			ExpireSandboxCache(sandboxID)
		}
		if next != "" {
			cursor = next
		}
	}
}

// latestSandboxRouteEventID returns the last entry ID, or "0-0" for an absent
// stream. Errors never select a replay cursor.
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

// routeEventEntry decodes one stream entry. An empty ID means malformed; fields
// are nil when only the ID is readable.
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

// readSandboxRouteEvents runs one XREAD BLOCK and decodes the sandbox IDs.
// next is "" when nothing arrived, so the caller keeps its cursor.
func readSandboxRouteEvents(cursor string, block time.Duration) ([]string, string, error) {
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
	var sandboxIDs []string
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
			if sandboxID := fields[routeEventsFieldSandboxID]; sandboxID != "" {
				sandboxIDs = append(sandboxIDs, sandboxID)
			}
		}
	}
	return sandboxIDs, next, nil
}
