// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
)

func TestPublishTemplateCacheInvalidateQueuesAndEncodesHint(t *testing.T) {
	server := withStreamOn(t)
	drainRouteEvents(t)
	t.Cleanup(func() { drainRouteEvents(t) })

	PublishTemplateCacheInvalidate(context.Background(), " tpl-cache-hint ")

	var ev routeEvent
	select {
	case ev = <-routeEventQueue:
	default:
		t.Fatal("template cache invalidation event was not queued")
	}
	assert.Equal(t, routeEventTypeTemplateInvalidate, ev.EventType)
	assert.Equal(t, "tpl-cache-hint", ev.TemplateID)
	assert.Equal(t, routeEventReplicaID, ev.Origin)

	require.NoError(t, publishSandboxRouteEventOnce(context.Background(), ev))
	entries, err := server.Stream(rediskey.SandboxRouteEvents())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	fields := entryFields(t, entries[0].Values)
	assert.Equal(t, routeEventTypeTemplateInvalidate, fields[routeEventsFieldEventType])
	assert.Equal(t, "tpl-cache-hint", fields[routeEventsFieldTemplateID])
	assert.Equal(t, routeEventReplicaID, fields[routeEventsFieldOrigin])
	assert.Empty(t, fields[routeEventsFieldSandboxID])
}

func TestPublishTemplateCacheInvalidateIgnoresEmptyID(t *testing.T) {
	drainRouteEvents(t)
	t.Cleanup(func() { drainRouteEvents(t) })

	PublishTemplateCacheInvalidate(context.Background(), "   ")
	select {
	case ev := <-routeEventQueue:
		t.Fatalf("empty template id must not enqueue an event: %+v", ev)
	default:
	}
}

func TestReadSandboxRouteEventsDecodesTemplateInvalidate(t *testing.T) {
	server := withStreamOn(t)
	key := rediskey.SandboxRouteEvents()
	server.XAdd(key, "*", []string{
		routeEventsFieldEventType, routeEventTypeTemplateInvalidate,
		routeEventsFieldTemplateID, "tpl-1",
		routeEventsFieldOrigin, "peer",
	})
	server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-1"})
	// Unknown event types without sandbox_id are ignored but still advance.
	server.XAdd(key, "*", []string{
		routeEventsFieldEventType, "future_event",
		"other", "value",
	})

	events, next, err := readSandboxRouteEvents("0-0", 10*time.Millisecond)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, routeEventTypeTemplateInvalidate, events[0].EventType)
	assert.Equal(t, "tpl-1", events[0].TemplateID)
	assert.Equal(t, "peer", events[0].Origin)
	assert.Equal(t, "sb-1", events[1].SandboxID)
	assert.NotEmpty(t, next)
}

func TestApplyTemplateInvalidateEventInvokesHook(t *testing.T) {
	var invalidated []string
	reset := RegisterTemplateCacheInvalidated(func(templateID string) {
		invalidated = append(invalidated, templateID)
	})
	t.Cleanup(reset)

	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeTemplateInvalidate, TemplateID: "tpl-peer", Origin: "peer",
	})
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeTemplateInvalidate, TemplateID: "tpl-self", Origin: routeEventReplicaID,
	})
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeTemplateInvalidate, Origin: "peer",
	})

	require.Equal(t, []string{"tpl-peer"}, invalidated)
}

func TestConsumeTemplateInvalidateInvalidatesCache(t *testing.T) {
	withStreamOn(t)
	shortRouteEventsBlock(t)
	got := make(chan string, 1)
	reset := RegisterTemplateCacheInvalidated(func(templateID string) {
		select {
		case got <- templateID:
		default:
		}
	})
	t.Cleanup(reset)

	require.NoError(t, publishSandboxRouteEventOnce(context.Background(), routeEvent{
		EventType: routeEventTypeTemplateInvalidate, TemplateID: "tpl-consumed", Origin: "peer",
	}))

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
	select {
	case id := <-got:
		assert.Equal(t, "tpl-consumed", id)
	case <-time.After(5 * time.Second):
		t.Fatal("template cache invalidation event was not consumed")
	}
}

func TestApplyTemplateInvalidateWithoutHandlerRecordsIgnored(t *testing.T) {
	reset := RegisterTemplateCacheInvalidated(nil)
	t.Cleanup(reset)

	before := testutil.ToFloat64(routeEventsTotal.WithLabelValues("consume", "ignored"))
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeTemplateInvalidate, TemplateID: "tpl-nohandler", Origin: "peer",
	})
	assert.Equal(t, before+1, testutil.ToFloat64(routeEventsTotal.WithLabelValues("consume", "ignored")))
}

func TestRegisterTemplateCacheInvalidatedRestoresPreviousHandler(t *testing.T) {
	first := make(chan string, 1)
	resetFirst := RegisterTemplateCacheInvalidated(func(templateID string) { first <- templateID })
	t.Cleanup(resetFirst)

	second := make(chan string, 1)
	resetSecond := RegisterTemplateCacheInvalidated(func(templateID string) { second <- templateID })
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeTemplateInvalidate, TemplateID: "tpl-second", Origin: "peer",
	})
	require.Equal(t, "tpl-second", <-second)

	resetSecond()
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeTemplateInvalidate, TemplateID: "tpl-first", Origin: "peer",
	})
	require.Equal(t, "tpl-first", <-first)
}

func TestPublishTemplateCacheInvalidateDropsWhenQueueFull(t *testing.T) {
	drainRouteEvents(t)
	t.Cleanup(func() { drainRouteEvents(t) })
	for i := 0; i < routeEventQueueSize; i++ {
		routeEventQueue <- routeEvent{SandboxID: "fill"}
	}
	before := testutil.ToFloat64(routeEventsTotal.WithLabelValues("publish", "queue_full"))
	PublishTemplateCacheInvalidate(context.Background(), "tpl-drop")
	assert.Equal(t, before+1, testutil.ToFloat64(routeEventsTotal.WithLabelValues("publish", "queue_full")))
	assert.Len(t, routeEventQueue, routeEventQueueSize)
}
