// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"strconv"
	"strings"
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
	// Sandbox route events use sandbox_id; node_deleted uses node_id/node_ip;
	// template_cache_invalidate uses template_id. origin is optional.
	routeEventsFieldSandboxID  = "sandbox_id"
	routeEventsFieldOrigin     = "origin"
	routeEventsFieldEventType  = "event_type"
	routeEventsFieldNodeID     = "node_id"
	routeEventsFieldNodeIP     = "node_ip"
	routeEventsFieldTemplateID = "template_id"

	routeEventTypeNodeDeleted        = "node_deleted"
	routeEventTypeTemplateInvalidate = "template_cache_invalidate"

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

// routeEventReplicaID lets a consumer skip its own publication.
var routeEventReplicaID = uuid.NewString()

var (
	// routeEventDropped counts drops not yet logged; routeEventDropLogAt is
	// the last log time in unix nanos.
	routeEventDropped   atomic.Int64
	routeEventDropLogAt atomic.Int64

	// redisXAddFn, redisXReadFn and redisXRevRangeFn are test seams.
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

// templateCacheInvalidatedHandler is registered by templatecenter to drop
// local template caches after a peer invalidates a template or snapshot.
var templateCacheInvalidatedHandler atomic.Pointer[func(string)]

// RegisterTemplateCacheInvalidated installs the template cache invalidation
// callback and returns a reset function restoring the previous handler.
func RegisterTemplateCacheInvalidated(fn func(string)) func() {
	var next *func(string)
	if fn != nil {
		f := fn
		next = &f
	}
	prev := templateCacheInvalidatedHandler.Swap(next)
	return func() { templateCacheInvalidatedHandler.Store(prev) }
}

func handleTemplateCacheInvalidated(templateID string) bool {
	fn := templateCacheInvalidatedHandler.Load()
	if fn == nil {
		return false
	}
	(*fn)(templateID)
	return true
}

// routeEvent is one invalidation hint.
type routeEvent struct {
	SandboxID  string
	TemplateID string
	Origin     string
	EventType  string
	NodeID     string
	NodeIP     string
}

// routeEventQueue coalesces bursts by dropping when full.
var routeEventQueue = make(chan routeEvent, routeEventQueueSize)

// PublishSandboxRouteInvalidate expires the local entry and queues a hint for
// every other replica.
func PublishSandboxRouteInvalidate(ctx context.Context, sandboxID string) {
	if sandboxID == "" {
		return
	}
	ExpireSandboxCache(sandboxID)
	select {
	case routeEventQueue <- routeEvent{SandboxID: sandboxID, Origin: routeEventReplicaID}:
	default:
		recordRouteEventPublish("queue_full")
		if dropped, ok := takeRouteEventDropLog(time.Now()); ok {
			log.G(ctx).Errorf("sandbox route event queue full, dropped %d hints, latest sandbox=%s", dropped, sandboxID)
		}
	}
}

// PublishNodeDeleted evicts the node locally and broadcasts the removal to
// every other replica on the existing route-event stream.
func PublishNodeDeleted(ctx context.Context, nodeID, nodeIP string) {
	if nodeID == "" {
		return
	}
	l.evictNode(ctx, nodeID, nodeIP, true)
	select {
	case routeEventQueue <- routeEvent{
		EventType: routeEventTypeNodeDeleted,
		NodeID:    nodeID,
		NodeIP:    nodeIP,
		Origin:    routeEventReplicaID,
	}:
	default:
		recordRouteEventPublish("queue_full")
		if dropped, ok := takeRouteEventDropLog(time.Now()); ok {
			log.G(ctx).Errorf("sandbox route event queue full, dropped %d hints, latest node=%s", dropped, nodeID)
		}
	}
}

// PublishTemplateCacheInvalidate queues a best-effort hint telling peer
// replicas to drop cached template metadata. Callers invalidate locally.
func PublishTemplateCacheInvalidate(ctx context.Context, templateID string) {
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return
	}
	select {
	case routeEventQueue <- routeEvent{
		EventType:  routeEventTypeTemplateInvalidate,
		TemplateID: templateID,
		Origin:     routeEventReplicaID,
	}:
	default:
		recordRouteEventPublish("queue_full")
		if dropped, ok := takeRouteEventDropLog(time.Now()); ok {
			log.G(ctx).Errorf("sandbox route event queue full, dropped %d hints, latest template=%s", dropped, templateID)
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
		case ev := <-routeEventQueue:
			// Recover so a publish panic cannot kill the process.
			recov.WithRecover(func() {
				if err := publishSandboxRouteEventOnce(ctx, ev); err != nil {
					recordRouteEventPublish("error")
					log.G(ctx).Errorf("route event publish failed, event_type=%s sandbox=%s node=%s template=%s: %v",
						ev.EventType, ev.SandboxID, ev.NodeID, ev.TemplateID, err)
					return
				}
				recordRouteEventPublish("ok")
			}, func(panicError interface{}) {
				CubeLog.WithContext(ctx).Errorf("sandbox route event publish panic:%v", panicError)
			})
		}
	}
}

// publishSandboxRouteEventOnce XADDs one hint; origin is optional.
func publishSandboxRouteEventOnce(ctx context.Context, ev routeEvent) error {
	args := []interface{}{
		rediskey.SandboxRouteEvents(),
		"MAXLEN", "~", strconv.Itoa(routeEventsMaxLen), "*",
	}
	switch ev.EventType {
	case routeEventTypeNodeDeleted:
		args = append(args,
			routeEventsFieldEventType, ev.EventType,
			routeEventsFieldNodeID, ev.NodeID,
		)
		if ev.NodeIP != "" {
			args = append(args, routeEventsFieldNodeIP, ev.NodeIP)
		}
	case routeEventTypeTemplateInvalidate:
		args = append(args,
			routeEventsFieldEventType, ev.EventType,
			routeEventsFieldTemplateID, ev.TemplateID,
		)
	default:
		args = append(args, routeEventsFieldSandboxID, ev.SandboxID)
	}
	if ev.Origin != "" {
		args = append(args, routeEventsFieldOrigin, ev.Origin)
	}
	_, err := redisXAddFn(args...)
	return err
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
		failing = false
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
	if ev.EventType == routeEventTypeTemplateInvalidate {
		if ev.TemplateID == "" {
			recordRouteEventConsume("invalid")
			return
		}
		if ev.Origin == routeEventReplicaID {
			recordRouteEventConsume("self_skipped")
			return
		}
		if !handleTemplateCacheInvalidated(ev.TemplateID) {
			recordRouteEventConsume("ignored")
			return
		}
		log.G(context.Background()).Infof("template cache invalidated, template=%s origin=%s", ev.TemplateID, ev.Origin)
		recordRouteEventConsume("applied")
		return
	}
	if ev.EventType == routeEventTypeNodeDeleted {
		if ev.NodeID == "" {
			recordRouteEventConsume("invalid")
			return
		}
		if ev.Origin == routeEventReplicaID {
			recordRouteEventConsume("self_skipped")
			return
		}
		l.evictNode(context.Background(), ev.NodeID, ev.NodeIP, true)
		recordRouteEventConsume("applied")
		return
	}
	if ev.SandboxID == "" {
		recordRouteEventConsume("invalid")
		return
	}
	if ev.Origin == routeEventReplicaID {
		recordRouteEventConsume("self_skipped")
		return
	}
	ExpireSandboxCache(ev.SandboxID)
	recordRouteEventConsume("applied")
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
			switch fields[routeEventsFieldEventType] {
			case routeEventTypeNodeDeleted:
				if nodeID := fields[routeEventsFieldNodeID]; nodeID != "" {
					events = append(events, routeEvent{
						EventType: routeEventTypeNodeDeleted,
						NodeID:    nodeID,
						NodeIP:    fields[routeEventsFieldNodeIP],
						Origin:    fields[routeEventsFieldOrigin],
					})
				}
				continue
			case routeEventTypeTemplateInvalidate:
				if templateID := fields[routeEventsFieldTemplateID]; templateID != "" {
					events = append(events, routeEvent{
						EventType:  routeEventTypeTemplateInvalidate,
						TemplateID: templateID,
						Origin:     fields[routeEventsFieldOrigin],
					})
				}
				continue
			}
			sandboxID := fields[routeEventsFieldSandboxID]
			if sandboxID == "" {
				continue
			}
			events = append(events, routeEvent{
				SandboxID: sandboxID,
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
