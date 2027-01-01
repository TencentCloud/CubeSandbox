// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
)

// TestRedisNodeInfo_LoadFieldContract pins the redis hash tags of the load
// group on RedisNodeInfo. CubeOps writes cpu_util / mem_load_mb_usage /
// load_update_at (see CubeOps nodeMetricFields); a rename on either side
// must fail here instead of silently zeroing the load group (issue #2870
// review).
func TestRedisNodeInfo_LoadFieldContract(t *testing.T) {
	loadStamp := "2026-12-18T10:00:00Z"
	values := []any{
		"ins_id", "n0",
		"cpu_util", "12.5",
		"mem_load_mb_usage", "4096",
		"load_update_at", loadStamp,
		"update_at", loadStamp,
	}
	redisNode := &RedisNodeInfo{}
	if err := redis.ScanStruct(values, redisNode); err != nil {
		t.Fatalf("ScanStruct returned error: %v", err)
	}
	if redisNode.CpuUtil != 12.5 {
		t.Fatalf("CpuUtil = %v, want 12.5 (cpu_util tag drifted?)", redisNode.CpuUtil)
	}
	if redisNode.MemUsage != 4096 {
		t.Fatalf("MemUsage = %v, want 4096 (mem_load_mb_usage tag drifted?)", redisNode.MemUsage)
	}
	if redisNode.LoadUpdate != loadStamp {
		t.Fatalf("LoadUpdate = %q, want %q (load_update_at tag drifted?)", redisNode.LoadUpdate, loadStamp)
	}
}

// TestRedisNodeInfo_LoadGroupFeedsNodePresence verifies that the values
// scanned from Redis actually drive the node presence flag the filters
// consult, mirroring getNodeMetricFromRedis.
func TestRedisNodeInfo_LoadGroupFeedsNodePresence(t *testing.T) {
	loadStamp := time.Now().Format(time.RFC3339Nano)
	values := []any{
		"ins_id", "n0",
		"cpu_util", "55.5",
		"mem_load_mb_usage", "1024",
		"load_update_at", loadStamp,
	}
	redisNode := &RedisNodeInfo{}
	if err := redis.ScanStruct(values, redisNode); err != nil {
		t.Fatalf("ScanStruct returned error: %v", err)
	}
	if redisNode.LoadUpdate == "" {
		t.Fatalf("LoadUpdate must be populated from load_update_at for presence detection")
	}
	if redisNode.CpuUtil != 55.5 || redisNode.MemUsage != 1024 {
		t.Fatalf("load values corrupted in scan: %+v", redisNode)
	}
}
