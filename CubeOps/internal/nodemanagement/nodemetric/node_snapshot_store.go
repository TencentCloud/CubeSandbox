// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package nodemetric

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

const (
	nodeSnapshotKeyPrefix = "cube:v1:cubeops:node:snapshot:"
	nodeSnapshotTTLSec    = 30

	// nodeEndpointHashKey is the shared NodeID -> HostIP Hash read by CubeProxy
	// to dereference sandbox routing entries across compute-node IP changes.
	nodeEndpointHashKey = "cube:v1:shared:node:endpoint"
)

func nodeSnapshotKey(nodeID string) string {
	return nodeSnapshotKeyPrefix + nodeID
}

// WriteNodeSnapshot stores the node snapshot as a short-TTL JSON blob and keeps
// the shared NodeID -> HostIP endpoint mapping in sync. Best-effort: errors are
// logged, not returned, so a Redis hiccup does not break registration.
func WriteNodeSnapshot(snap *model.NodeSnapshot) {
	writeNodeSnapshot(snap, nil)
}

// Two heartbeats can start from the same snapshot on different replicas.
// On contention neither copy is guaranteed to contain every accepted sample.
// Invalidate the cache so the next read rebuilds from DB and the metric hash.
const writeHeartbeatScript = `
local current = redis.call("GET", KEYS[1])
if not current then return 0 end
local ok, prior = pcall(cjson.decode, current)
if not ok or type(prior) ~= "table" or prior.heartbeat_received_at ~= ARGV[1] then
 redis.call("DEL", KEYS[1])
 return 0
end
redis.call("SET", KEYS[1], ARGV[2], "EX", ARGV[3])
return 1
`

func WriteHeartbeatSnapshot(snap *model.NodeSnapshot, previous time.Time) {
	writeNodeSnapshot(snap, &previous)
}

func writeNodeSnapshot(snap *model.NodeSnapshot, previous *time.Time) {
	if snap != nil && snap.NodeID != "" && writeNodeSnapshotHook != nil {
		writeNodeSnapshotHook(snap)
		return
	}
	if snap == nil || snap.NodeID == "" || pool == nil {
		return
	}
	data, err := json.Marshal(snap)
	if err != nil {
		logging.G(context.Background()).Warnf("nodesnapshot: marshal failed: node=%s: %v", snap.NodeID, err)
		return
	}
	conn := pool.Get()
	defer conn.Close()
	if previous == nil {
		_, err = conn.Do("SET", nodeSnapshotKey(snap.NodeID), data, "EX", nodeSnapshotTTLSec)
	} else {
		var written int
		written, err = redis.Int(conn.Do("EVAL", writeHeartbeatScript, 1, nodeSnapshotKey(snap.NodeID),
			previous.Format(time.RFC3339Nano), data, nodeSnapshotTTLSec))
		if err == nil && written == 0 {
			return
		}
	}
	if err != nil {
		logging.G(context.Background()).Warnf("nodesnapshot: redis SET failed: node=%s: %v", snap.NodeID, err)
	}
	if snap.HostIP != "" {
		// Intentionally written on every heartbeat as well as registration so
		// cube:v1:shared:node:endpoint self-heals after a Redis restart or flush.
		if _, err := conn.Do("HSET", nodeEndpointHashKey, snap.NodeID, snap.HostIP); err != nil {
			logging.G(context.Background()).Warnf("nodesnapshot: redis HSET endpoint failed: node=%s: %v", snap.NodeID, err)
		}
	}
}

// ReadNodeSnapshot fetches a node snapshot from Redis. Returns (nil, nil) on miss.
func ReadNodeSnapshot(nodeID string) (*model.NodeSnapshot, error) {
	if nodeID != "" && readNodeSnapshotHook != nil {
		return readNodeSnapshotHook(nodeID)
	}
	if nodeID == "" || pool == nil {
		return nil, nil
	}
	conn := pool.Get()
	defer conn.Close()
	data, err := redis.Bytes(conn.Do("GET", nodeSnapshotKey(nodeID)))
	if err == redis.ErrNil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("nodesnapshot: redis GET: %w", err)
	}
	var snap model.NodeSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("nodesnapshot: unmarshal: %w", err)
	}
	return &snap, nil
}

// Test hooks that replace the Redis snapshot store for single-node reads and
// writes.
var (
	readNodeSnapshotHook  func(nodeID string) (*model.NodeSnapshot, error)
	writeNodeSnapshotHook func(snap *model.NodeSnapshot)
)

// SetNodeSnapshotHooks registers test hooks for ReadNodeSnapshot and
// WriteNodeSnapshot; cleanup restores the prior ones.
func SetNodeSnapshotHooks(read func(nodeID string) (*model.NodeSnapshot, error), write func(snap *model.NodeSnapshot)) func() {
	prevRead, prevWrite := readNodeSnapshotHook, writeNodeSnapshotHook
	readNodeSnapshotHook, writeNodeSnapshotHook = read, write
	return func() { readNodeSnapshotHook, writeNodeSnapshotHook = prevRead, prevWrite }
}

// scanNodeSnapshotsHook is set by tests to intercept Redis snapshot scans.
var scanNodeSnapshotsHook func() ([]*model.NodeSnapshot, error)

// SetScanNodeSnapshotsHook registers a test hook; cleanup restores the prior one.
func SetScanNodeSnapshotsHook(hook func() ([]*model.NodeSnapshot, error)) func() {
	prev := scanNodeSnapshotsHook
	scanNodeSnapshotsHook = hook
	return func() { scanNodeSnapshotsHook = prev }
}

// ScanNodeSnapshots returns all node snapshots in Redis, iterating SCAN to completion.
func ScanNodeSnapshots() ([]*model.NodeSnapshot, error) {
	if scanNodeSnapshotsHook != nil {
		return scanNodeSnapshotsHook()
	}
	if pool == nil {
		return nil, nil
	}
	conn := pool.Get()
	defer conn.Close()

	var keys []string
	if clusterClient != nil {
		var err error
		keys, err = clusterClient.ScanKeys(nodeSnapshotKeyPrefix + "*")
		if err != nil {
			return nil, fmt.Errorf("nodesnapshot: redis SCAN: %w", err)
		}
	} else {
		cursor := 0
		for {
			// SCAN replies [cursor, [key ...]]; unpack the outer tuple first.
			reply, err := redis.Values(conn.Do("SCAN", cursor, "MATCH", nodeSnapshotKeyPrefix+"*", "COUNT", 200))
			if err != nil {
				return nil, fmt.Errorf("nodesnapshot: redis SCAN: %w", err)
			}
			if len(reply) != 2 {
				return nil, fmt.Errorf("nodesnapshot: redis SCAN: unexpected reply shape: %v", reply)
			}
			next, err := redis.Int(reply[0], nil)
			if err != nil {
				return nil, fmt.Errorf("nodesnapshot: redis SCAN: parse cursor: %w", err)
			}
			keysInBatch, err := redis.Strings(reply[1], nil)
			if err != nil {
				return nil, fmt.Errorf("nodesnapshot: redis SCAN: parse keys: %w", err)
			}
			keys = append(keys, keysInBatch...)
			if next == 0 {
				break
			}
			cursor = next
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	values, err := redis.ByteSlices(conn.Do("MGET", redis.Args{}.AddFlat(keys)...))
	if err != nil {
		return nil, fmt.Errorf("nodesnapshot: redis MGET: %w", err)
	}
	out := make([]*model.NodeSnapshot, 0, len(values))
	for _, data := range values {
		if len(data) == 0 {
			continue
		}
		var snap model.NodeSnapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			continue
		}
		out = append(out, &snap)
	}
	return out, nil
}

// DeleteNodeSnapshot removes a node snapshot and its shared endpoint entry from Redis.
func DeleteNodeSnapshot(nodeID string) {
	if nodeID == "" || pool == nil {
		return
	}
	conn := pool.Get()
	defer conn.Close()
	if _, err := conn.Do("DEL", nodeSnapshotKey(nodeID)); err != nil {
		logging.G(context.Background()).Warnf("nodesnapshot: redis DEL failed: node=%s: %v", nodeID, err)
	}
	if _, err := conn.Do("HDEL", nodeEndpointHashKey, nodeID); err != nil {
		logging.G(context.Background()).Warnf("nodesnapshot: redis HDEL endpoint failed: node=%s: %v", nodeID, err)
	}
}

// SnapshotKeyForTest exposes the key prefix for tests.
func SnapshotKeyForTest(nodeID string) string {
	return nodeSnapshotKey(nodeID)
}

// NodeEndpointHashKeyForTest exposes the shared NodeID -> HostIP hash key for tests.
func NodeEndpointHashKeyForTest() string {
	return nodeEndpointHashKey
}
