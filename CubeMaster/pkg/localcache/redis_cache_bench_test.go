// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package localcache

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
	"github.com/patrickmn/go-cache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// rttConn wraps a redigo connection to simulate a fixed network round-trip
// latency per logical round-trip (Do or Flush) and count round-trips.
type rttConn struct {
	redis.Conn
	rtt        time.Duration
	roundTrips *atomic.Int64
}

func (c *rttConn) Do(commandName string, args ...interface{}) (interface{}, error) {
	if commandName != "" {
		c.roundTrips.Add(1)
		if c.rtt > 0 {
			time.Sleep(c.rtt)
		}
	}
	return c.Conn.Do(commandName, args...)
}

func (c *rttConn) Flush() error {
	c.roundTrips.Add(1)
	if c.rtt > 0 {
		time.Sleep(c.rtt)
	}
	return c.Conn.Flush()
}

func newBenchRedisWrap(b *testing.B, mr *miniredis.Miniredis, rtt time.Duration, roundTrips *atomic.Int64) *wrapredis.RedisWrap {
	b.Helper()
	rw := &wrapredis.RedisWrap{
		ModuleName: "bench",
		Addr:       mr.Addr(),
		RedisConnPool: &redis.Pool{
			MaxIdle:     4,
			MaxActive:   32,
			IdleTimeout: 30 * time.Second,
			Wait:        true,
			Dial: func() (redis.Conn, error) {
				raw, err := redis.Dial("tcp", mr.Addr())
				if err != nil {
					return nil, err
				}
				return &rttConn{Conn: raw, rtt: rtt, roundTrips: roundTrips}, nil
			},
		},
	}
	b.Cleanup(func() { _ = rw.RedisConnPool.Close() })
	return rw
}

func setupBenchNodesAndRedis(b *testing.B, count int) (*miniredis.Miniredis, *local) {
	b.Helper()
	prevLevel := CubeLog.GetLevel()
	CubeLog.SetLevel(CubeLog.StringToLevel("INFO"))
	b.Cleanup(func() { CubeLog.SetLevel(prevLevel) })

	mr := miniredis.RunT(b)
	loc := &local{
		cache:                 cache.New(0, 0),
		locality:              newTemplateLocality(),
		sortedNodesByClusters: map[string]node.NodeList{},
	}
	ts, _ := time.Unix(1700000000, 0).UTC().MarshalText()
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("bench-node-%04d", i)
		loc.cache.SetDefault(id, &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true})
		key := rediskey.NodeMetric(id)
		mr.HSet(key,
			"ins_id", id,
			"quota_cpu_usage", "1000",
			"quota_mem_mb_usage", "2048",
			"cpu_util", "12.5",
			"cpu_load_usage", "1.5",
			"mem_load_mb_usage", "1024",
			"data_disk_usage_per", "20.0",
			"storage_disk_usage_per", "30.0",
			"sys_disk_usage_per", "40.0",
			"mvm_num", "4",
			"update_at", string(ts),
			"realtime_create_num", "1",
			"nic_queues", "2",
		)
	}
	return mr, loc
}

// benchmarkSequentialSync simulates the pre-optimization per-node Do("HGETALL", ...) loop.
func benchmarkSequentialSync(b *testing.B, nodeCount int, rtt time.Duration) {
	mr, loc := setupBenchNodesAndRedis(b, nodeCount)
	var roundTrips atomic.Int64
	rw := newBenchRedisWrap(b, mr, rtt, &roundTrips)
	// Ensure config is non-nil for RedisConf lookups.
	_ = config.GetConfig()

	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		elems := loc.cache.Items()
		for k := range elems {
			key := rediskey.NodeMetric(k)
			vals, err := redis.Values(rw.Do("HGETALL", key))
			if err != nil {
				b.Fatalf("sequential HGETALL %s: %v", key, err)
			}
			if len(vals) == 0 {
				continue
			}
			n, err := decodeNodeMetric(ctx, key, vals)
			if err != nil {
				b.Fatalf("decode %s: %v", key, err)
			}
			if err := loc.updateNodeMetric(n); err != nil {
				b.Fatalf("updateNodeMetric %s: %v", key, err)
			}
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(roundTrips.Load())/float64(b.N), "rtt/op")
}

func benchmarkBatchedSync(b *testing.B, nodeCount int, rtt time.Duration) {
	mr, loc := setupBenchNodesAndRedis(b, nodeCount)
	var roundTrips atomic.Int64
	rw := newBenchRedisWrap(b, mr, rtt, &roundTrips)

	origFn := redisBatchHGetAllFn
	redisBatchHGetAllFn = rw.BatchHGetAll
	b.Cleanup(func() { redisBatchHGetAllFn = origFn })

	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := loc.syncMetricsFromRedis(ctx, true); err != nil {
			b.Fatalf("syncMetricsFromRedis: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(roundTrips.Load())/float64(b.N), "rtt/op")
}

func BenchmarkSyncNodeMetrics500SequentialRTT1ms(b *testing.B) {
	benchmarkSequentialSync(b, 500, time.Millisecond)
}

func BenchmarkSyncNodeMetrics500BatchedRTT1ms(b *testing.B) {
	benchmarkBatchedSync(b, 500, time.Millisecond)
}

func BenchmarkSyncNodeMetrics2000SequentialRTT1ms(b *testing.B) {
	benchmarkSequentialSync(b, 2000, time.Millisecond)
}

func BenchmarkSyncNodeMetrics2000BatchedRTT1ms(b *testing.B) {
	benchmarkBatchedSync(b, 2000, time.Millisecond)
}
