// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
)

func TestPublishNodeDeletedEvictsLocalAndBroadcasts(t *testing.T) {
	restore := ResetNodeCacheForTest()
	t.Cleanup(restore)
	drainRouteEvents(t)
	server := withStreamOn(t)

	prevOnRemoved := OnNodeRemoved
	var removedIDs []string
	OnNodeRemoved = func(nodeID, nodeIP string) {
		removedIDs = append(removedIDs, nodeID+"|"+nodeIP)
	}
	t.Cleanup(func() { OnNodeRemoved = prevOnRemoved })

	SetNodeForTest(&node.Node{InsID: "node-del", IP: "10.0.0.5", Healthy: true})
	RegisterTemplateReplica("tpl-1", "node-del", 1)
	SetSnapshotStorageState(SnapshotStorageState{
		NodeID: "node-del", NodeIP: "10.0.0.5", Mode: "healthy",
	})
	l.synced.Store(true)
	l.absence.withLock(func() {
		l.absence.noteAbsentLocked("node-del", time.Now())
	})

	PublishNodeDeleted(context.Background(), "node-del", "10.0.0.5")

	if _, ok := GetNode("node-del"); ok {
		t.Fatal("node must be evicted from the local view")
	}
	if GetImageStateByNode("tpl-1", "node-del") != nil {
		t.Fatal("template locality for the deleted node must be dropped")
	}
	if _, ok := GetSnapshotStorageState("node-del", "10.0.0.5"); ok {
		t.Fatal("snapshot storage state for the deleted node must be dropped")
	}
	l.absence.withLock(func() {
		if _, ok := l.absence.since["node-del"]; ok {
			t.Fatal("permanent deletion must clear the absence tracker")
		}
	})
	require.Contains(t, removedIDs, "node-del|10.0.0.5")

	var ev routeEvent
	select {
	case ev = <-routeEventQueue:
	default:
		t.Fatal("node_deleted event was not queued")
	}
	assert.Equal(t, routeEventTypeNodeDeleted, ev.EventType)
	assert.Equal(t, "node-del", ev.NodeID)
	assert.Equal(t, "10.0.0.5", ev.NodeIP)
	require.NoError(t, publishSandboxRouteEventOnce(context.Background(), ev))
	entries, err := server.Stream(rediskey.SandboxRouteEvents())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	fields := entryFields(t, entries[0].Values)
	assert.Equal(t, routeEventTypeNodeDeleted, fields[routeEventsFieldEventType])
	assert.Equal(t, "node-del", fields[routeEventsFieldNodeID])
	assert.Equal(t, "10.0.0.5", fields[routeEventsFieldNodeIP])
	assert.Equal(t, routeEventReplicaID, fields[routeEventsFieldOrigin])
	assert.Empty(t, fields[routeEventsFieldSandboxID])

	// A peer event evicts the node; a self-origin echo is skipped.
	SetNodeForTest(&node.Node{InsID: "node-del", IP: "10.0.0.5", Healthy: true})
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeNodeDeleted, NodeID: "node-del", NodeIP: "10.0.0.5", Origin: "peer",
	})
	if _, ok := GetNode("node-del"); ok {
		t.Fatal("peer node_deleted event must evict the node")
	}

	SetNodeForTest(&node.Node{InsID: "node-del", IP: "10.0.0.5", Healthy: true})
	applySandboxRouteEvent(routeEvent{
		EventType: routeEventTypeNodeDeleted, NodeID: "node-del", NodeIP: "10.0.0.5", Origin: routeEventReplicaID,
	})
	if _, ok := GetNode("node-del"); !ok {
		t.Fatal("self-origin node_deleted event must be skipped")
	}
}

func TestReadSandboxRouteEventsDecodesNodeDeleted(t *testing.T) {
	server := withStreamOn(t)
	key := rediskey.SandboxRouteEvents()
	server.XAdd(key, "*", []string{
		routeEventsFieldEventType, routeEventTypeNodeDeleted,
		routeEventsFieldNodeID, "node-1",
		routeEventsFieldNodeIP, "10.0.0.1",
		routeEventsFieldOrigin, "peer",
	})
	server.XAdd(key, "*", []string{routeEventsFieldSandboxID, "sb-1"})

	events, next, err := readSandboxRouteEvents("0-0", 10*time.Millisecond)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, routeEventTypeNodeDeleted, events[0].EventType)
	assert.Equal(t, "node-1", events[0].NodeID)
	assert.Equal(t, "10.0.0.1", events[0].NodeIP)
	assert.Equal(t, "peer", events[0].Origin)
	assert.Equal(t, "sb-1", events[1].SandboxID)
	assert.NotEmpty(t, next)
}

func TestEvictNodeClearsSnapshotStorageAndAbsence(t *testing.T) {
	restore := ResetNodeCacheForTest()
	t.Cleanup(restore)
	l.synced.Store(true)

	SetNodeForTest(&node.Node{InsID: "node-del", IP: "10.0.0.7", Healthy: true})
	SetSnapshotStorageState(SnapshotStorageState{
		NodeID: "node-del", NodeIP: "10.0.0.7", Mode: "healthy",
	})
	l.delNodeCache(context.Background(), &node.Node{InsID: "node-del", IP: "10.0.0.7"})
	l.absence.withLock(func() {
		if _, ok := l.absence.since["node-del"]; !ok {
			t.Fatal("transient eviction should record absence")
		}
	})
	if _, ok := GetSnapshotStorageState("node-del", "10.0.0.7"); ok {
		t.Fatal("snapshot storage state must be cleared on eviction")
	}

	SetNodeForTest(&node.Node{InsID: "node-del", IP: "10.0.0.7", Healthy: true})
	l.evictNode(context.Background(), "node-del", "10.0.0.7", true)
	l.absence.withLock(func() {
		if _, ok := l.absence.since["node-del"]; ok {
			t.Fatal("permanent eviction must clear absence")
		}
	})
}

func TestEvictNodeRespectsReusedIP(t *testing.T) {
	restore := ResetNodeCacheForTest()
	t.Cleanup(restore)

	SetNodeForTest(&node.Node{InsID: "node-old", IP: "10.0.0.9", Healthy: true})
	SetNodeForTest(&node.Node{InsID: "node-new", IP: "10.0.0.9", Healthy: true})
	SetSnapshotStorageState(SnapshotStorageState{NodeID: "node-old", NodeIP: "10.0.0.9", Mode: "healthy"})
	SetSnapshotStorageState(SnapshotStorageState{NodeID: "node-new", NodeIP: "10.0.0.9", Mode: "healthy"})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	var closed []string
	patches.ApplyFunc(grpcconn.CloseWorkerConn, func(addr string) {
		closed = append(closed, addr)
	})

	l.evictNode(context.Background(), "node-old", "10.0.0.9", true)
	require.Empty(t, closed, "a reused IP must not close the new node's gRPC connection")
	if _, ok := GetSnapshotStorageState("node-new", "10.0.0.9"); !ok {
		t.Fatal("new node snapshot storage state must survive old node eviction")
	}
	snapshotStorageStateCache.RLock()
	_, oldStillThere := snapshotStorageStateCache.byNode["node-old"]
	newIPState, newIPOK := snapshotStorageStateCache.byNode["10.0.0.9"]
	snapshotStorageStateCache.RUnlock()
	if oldStillThere {
		t.Fatal("old node snapshot storage state must be removed")
	}
	if !newIPOK || newIPState.NodeID != "node-new" {
		t.Fatal("reused IP cache entry must still belong to the new node")
	}
	if _, ok := GetNode("node-new"); !ok {
		t.Fatal("new node sharing the IP must remain in the node cache")
	}
}

func TestIsNodeMarkedDownFallsBackToIP(t *testing.T) {
	restore := ResetNodeCacheForTest()
	t.Cleanup(restore)

	SetNodeForTest(&node.Node{
		InsID: "node-down", IP: "10.0.0.9", Healthy: true,
		NodeLabels: map[string]string{constants.NodeDispositionLabel: constants.NodeDispositionDown},
	})
	if !IsNodeMarkedDown("node-down", "") {
		t.Fatal("ID lookup must report marked-down node")
	}
	if !IsNodeMarkedDown("missing-id", "10.0.0.9") {
		t.Fatal("IP fallback must report marked-down node")
	}
	if IsNodeMarkedDown("missing-id", "10.0.0.99") {
		t.Fatal("unknown node must not be marked down")
	}
}
