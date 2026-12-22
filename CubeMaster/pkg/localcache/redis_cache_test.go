// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package localcache

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
)

var (
	testMiniredisOnce sync.Once
	testMiniredis     *miniredis.Miniredis
	testMiniredisErr  error
)

// ensureTestMiniredis starts a single process-wide miniredis instance because
// wrapredis.GetRedis() caches its connection pool by process singleton.
func ensureTestMiniredis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	testMiniredisOnce.Do(func() {
		testMiniredis, testMiniredisErr = miniredis.Run()
		if testMiniredisErr != nil {
			return
		}
		cfg := config.GetConfig()
		cfg.RedisConf = &config.RedisConf{
			Nodes:       testMiniredis.Addr(),
			MaxActive:   4,
			MaxIdle:     1,
			MaxRetry:    1,
			DbNo:        0,
			IdleTimeout: 30,
		}
	})
	if testMiniredisErr != nil {
		t.Fatalf("start miniredis: %v", testMiniredisErr)
	}
	testMiniredis.FlushAll()
	return testMiniredis
}

func TestSandboxProxyMapMetadataRoundTrip(t *testing.T) {
	mr := ensureTestMiniredis(t)

	cache := &local{}
	key := "test:sandbox:proxy:sandbox-1"
	want := &proxytypes.SandboxProxyMap{
		HostIP:             "10.0.0.1",
		SandboxIP:          "192.168.0.2",
		SandboxPort:        "9090",
		CreatedAt:          "123",
		AllowPublicTraffic: true,
		MaskRequestHost:    "localhost:${PORT}",
		ContainerToHostPorts: map[string]string{
			"3000": "23000",
		},
	}

	if err := cache.setByPassProsyToRedis(context.Background(), key, want); err != nil {
		t.Fatalf("setByPassProsyToRedis failed: %v", err)
	}
	if got := mr.HGet(key, "SandboxPort"); got != "" {
		t.Fatalf("writers must not introduce SandboxPort to older masters: %q", got)
	}
	// Keep a pre-existing value readable and intact across route rewrites.
	mr.HSet(key, "SandboxPort", want.SandboxPort)
	if err := cache.setByPassProsyToRedis(context.Background(), key, want); err != nil {
		t.Fatalf("rewrite route: %v", err)
	}
	got, err := cache.getByPassProsyFromRedis(context.Background(), key)
	if err != nil {
		t.Fatalf("getByPassProsyFromRedis failed: %v", err)
	}
	if got.MaskRequestHost != want.MaskRequestHost {
		t.Fatalf("MaskRequestHost=%q, want %q", got.MaskRequestHost, want.MaskRequestHost)
	}
	if got.SandboxPort != want.SandboxPort {
		t.Fatalf("SandboxPort=%q, want %q", got.SandboxPort, want.SandboxPort)
	}
	if len(got.ContainerToHostPorts) != 1 || got.ContainerToHostPorts["3000"] != "23000" {
		t.Fatalf("unexpected ContainerToHostPorts: %#v", got.ContainerToHostPorts)
	}
	if _, leaked := got.ContainerToHostPorts["MaskRequestHost"]; leaked {
		t.Fatal("MaskRequestHost leaked into ContainerToHostPorts")
	}
}

// The route writer replaces the dial fields in one step: a port or SandboxIP
// the new route no longer carries is deleted, identity and access fields are
// kept, HostID is cleared when absent, and the safety TTL is refreshed.
func TestSetByPassProsyToRedisReplacesDialFields(t *testing.T) {
	mr := ensureTestMiniredis(t)
	cfg := config.GetConfig()
	oldTTL := cfg.RedisConf.SandboxProxyTTLSec
	cfg.RedisConf.SandboxProxyTTLSec = 3600
	t.Cleanup(func() { cfg.RedisConf.SandboxProxyTTLSec = oldTTL })

	cache := &local{}
	key := "test:sandbox:proxy:sandbox-replace"
	if err := cache.setByPassProsyToRedis(context.Background(), key, &proxytypes.SandboxProxyMap{
		HostID:               "node-1",
		HostIP:               "10.0.0.1",
		SandboxIP:            "192.168.0.2",
		CreatedAt:            "123",
		TrafficAccessToken:   "tok",
		ContainerToHostPorts: map[string]string{"8080": "20000", "49983": "20001"},
	}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := cache.setByPassProsyToRedis(context.Background(), key, &proxytypes.SandboxProxyMap{
		HostIP:               "10.0.0.2",
		CreatedAt:            "124",
		ContainerToHostPorts: map[string]string{"8080": "20005"},
	}); err != nil {
		t.Fatalf("second write: %v", err)
	}

	fields, err := mr.HKeys(key)
	if err != nil {
		t.Fatalf("HKEYS: %v", err)
	}
	got := map[string]string{}
	for _, f := range fields {
		got[f] = mr.HGet(key, f)
	}
	want := map[string]string{
		"HostIP":             "10.0.0.2",
		"CreatedAt":          "124",
		"AllowPublicTraffic": "false",
		"TrafficAccessToken": "tok", // access field: kept when the new route omits it
		"8080":               "20005",
	}
	if len(got) != len(want) {
		t.Fatalf("route = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("route[%s] = %q, want %q (route %#v)", k, got[k], v, got)
		}
	}
	if ttl := mr.TTL(key); ttl != time.Hour {
		t.Fatalf("TTL = %s, want 1h", ttl)
	}
}

func TestSandboxProxyMapHostIDRoundTripAndLiveResolution(t *testing.T) {
	setupIsolatedNodeCache(t)
	ensureTestMiniredis(t)

	UpsertNode(&node.Node{
		InsID:   "k8s-node-proxy-1",
		IP:      "10.3.0.10",
		Healthy: true,
	})

	want := &proxytypes.SandboxProxyMap{
		HostID:             "k8s-node-proxy-1",
		HostIP:             "10.3.0.10",
		SandboxID:          "sandbox-hostid-1",
		SandboxIP:          "192.168.0.2",
		CreatedAt:          "123",
		AllowPublicTraffic: true,
		ContainerToHostPorts: map[string]string{
			"8080": "28080",
		},
	}

	if _, err := ClaimSandboxProxyMap(context.Background(), want); err != nil {
		t.Fatalf("ClaimSandboxProxyMap failed: %v", err)
	}

	// Simulate BigPod recreate with a new Pod IP under the same NodeID.
	UpsertNode(&node.Node{
		InsID:   "k8s-node-proxy-1",
		IP:      "10.3.0.99",
		Healthy: true,
	})

	got, ok := GetSandboxProxyMap(context.Background(), "sandbox-hostid-1")
	if !ok || got == nil {
		t.Fatal("expected GetSandboxProxyMap hit")
	}
	if got.HostID != "k8s-node-proxy-1" {
		t.Fatalf("HostID=%q, want k8s-node-proxy-1", got.HostID)
	}
	if got.HostIP != "10.3.0.99" {
		t.Fatalf("HostIP=%q, want 10.3.0.99 (resolved live IP)", got.HostIP)
	}
	if _, leaked := got.ContainerToHostPorts["HostID"]; leaked {
		t.Fatal("HostID leaked into ContainerToHostPorts")
	}
	if len(got.ContainerToHostPorts) != 1 || got.ContainerToHostPorts["8080"] != "28080" {
		t.Fatalf("unexpected ContainerToHostPorts: %#v", got.ContainerToHostPorts)
	}

	// Rewriting the same sandbox without HostID must clear the old HostID so a
	// cross-node move cannot keep resolving back to the previous node.
	rewritten := &proxytypes.SandboxProxyMap{
		HostIP:             "10.4.0.77",
		SandboxID:          "sandbox-hostid-1",
		SandboxIP:          "192.168.0.3",
		CreatedAt:          "123",
		AllowPublicTraffic: true,
		ContainerToHostPorts: map[string]string{
			"8080": "28081",
		},
	}
	if _, err := ClaimSandboxProxyMap(context.Background(), rewritten); err != nil {
		t.Fatalf("rewrite ClaimSandboxProxyMap failed: %v", err)
	}
	got2, ok := GetSandboxProxyMap(context.Background(), "sandbox-hostid-1")
	if !ok || got2 == nil {
		t.Fatal("expected GetSandboxProxyMap hit after rewrite")
	}
	if got2.HostID != "" {
		t.Fatalf("stale HostID survived rewrite: %q", got2.HostID)
	}
	if got2.HostIP != "10.4.0.77" {
		t.Fatalf("HostIP=%q after rewrite, want 10.4.0.77", got2.HostIP)
	}
}

func seedNodeMetricHash(mr *miniredis.Miniredis, key, nodeID string, cpu int64, mem int64, mvm int64, updateAt time.Time) {
	ts, _ := updateAt.MarshalText()
	mr.HSet(key,
		"ins_id", nodeID,
		"quota_cpu_usage", fmt.Sprintf("%d", cpu),
		"quota_mem_mb_usage", fmt.Sprintf("%d", mem),
		"cpu_util", "33.5",
		"cpu_load_usage", "2.25",
		"mem_load_mb_usage", "4096",
		"data_disk_usage_per", "11.5",
		"storage_disk_usage_per", "22.5",
		"sys_disk_usage_per", "33.5",
		"mvm_num", fmt.Sprintf("%d", mvm),
		"update_at", string(ts),
		"realtime_create_num", "3",
		"nic_queues", "5",
	)
}

func TestSyncNodeMetricsPrimaryKeys(t *testing.T) {
	setupIsolatedNodeCache(t)
	mr := ensureTestMiniredis(t)

	metricTime := time.Unix(1700001000, 0).UTC()
	for _, id := range []string{"node-p1", "node-p2"} {
		UpsertNode(&node.Node{InsID: id, IP: "10.0.0.1", Healthy: true})
	}
	seedNodeMetricHash(mr, rediskey.NodeMetric("node-p1"), "node-p1", 1500, 2048, 4, metricTime)
	seedNodeMetricHash(mr, rediskey.NodeMetric("node-p2"), "node-p2", 3500, 8192, 9, metricTime)

	if err := l.loadMetricFromRedis(); err != nil {
		t.Fatalf("loadMetricFromRedis failed: %v", err)
	}

	got1, ok := GetNode("node-p1")
	if !ok {
		t.Fatal("node-p1 missing")
	}
	if got1.QuotaCpuUsage != 1500 || got1.QuotaMemUsage != 2048 || got1.MvmNum != 4 ||
		got1.CpuUtil != 33.5 || got1.CpuLoadUsage != 2.25 || got1.MemUsage != 4096 ||
		got1.DataDiskUsagePer != 11.5 || got1.StorageDiskUsagePer != 22.5 || got1.SysDiskUsagePer != 33.5 ||
		got1.RealTimeCreateNum != 3 || got1.NicQueues != 5 || !got1.MetricUpdate.Equal(metricTime) {
		t.Fatalf("node-p1 metric mismatch: %+v", got1)
	}

	got2, ok := GetNode("node-p2")
	if !ok {
		t.Fatal("node-p2 missing")
	}
	if got2.QuotaCpuUsage != 3500 || got2.QuotaMemUsage != 8192 || got2.MvmNum != 9 {
		t.Fatalf("node-p2 metric mismatch: %+v", got2)
	}
}

func TestSyncNodeMetricsLegacyFallbackAndPrecedence(t *testing.T) {
	setupIsolatedNodeCache(t)
	mr := ensureTestMiniredis(t)

	metricTime := time.Unix(1700002000, 0).UTC()
	UpsertNode(&node.Node{InsID: "node-legacy-only", IP: "10.0.0.1", Healthy: true})
	UpsertNode(&node.Node{InsID: "node-both", IP: "10.0.0.2", Healthy: true})

	// Legacy-only node has no primary key.
	seedNodeMetricHash(mr, rediskey.LegacyNodeMetric("node-legacy-only"), "node-legacy-only", 1200, 1024, 2, metricTime)
	// Node with both primary and legacy must use primary.
	seedNodeMetricHash(mr, rediskey.NodeMetric("node-both"), "node-both", 9000, 16384, 12, metricTime)
	seedNodeMetricHash(mr, rediskey.LegacyNodeMetric("node-both"), "node-both", 100, 128, 1, metricTime)

	if err := l.loadMetricFromRedis(); err != nil {
		t.Fatalf("loadMetricFromRedis failed: %v", err)
	}

	gotLegacy, _ := GetNode("node-legacy-only")
	if gotLegacy.QuotaCpuUsage != 1200 || gotLegacy.QuotaMemUsage != 1024 || gotLegacy.MvmNum != 2 {
		t.Fatalf("legacy fallback not applied: %+v", gotLegacy)
	}
	gotBoth, _ := GetNode("node-both")
	if gotBoth.QuotaCpuUsage != 9000 || gotBoth.QuotaMemUsage != 16384 || gotBoth.MvmNum != 12 {
		t.Fatalf("primary key did not take precedence over legacy: %+v", gotBoth)
	}
}

func TestSyncNodeMetricsPartialMissing(t *testing.T) {
	setupIsolatedNodeCache(t)
	mr := ensureTestMiniredis(t)

	metricTime := time.Unix(1700003000, 0).UTC()
	UpsertNode(&node.Node{InsID: "node-present", IP: "10.0.0.1", Healthy: true})
	UpsertNode(&node.Node{InsID: "node-missing", IP: "10.0.0.2", Healthy: true, QuotaCpuUsage: 777})

	seedNodeMetricHash(mr, rediskey.NodeMetric("node-present"), "node-present", 2222, 4096, 5, metricTime)

	if err := l.loadMetricFromRedis(); err != nil {
		t.Fatalf("loadMetricFromRedis failed on partial missing keys: %v", err)
	}
	gotPresent, _ := GetNode("node-present")
	if gotPresent.QuotaCpuUsage != 2222 {
		t.Fatalf("present node not updated: %+v", gotPresent)
	}
	gotMissing, _ := GetNode("node-missing")
	if gotMissing.QuotaCpuUsage != 777 {
		t.Fatalf("missing node should keep prior value 777, got %d", gotMissing.QuotaCpuUsage)
	}
}

func TestSyncNodeMetricsMalformedEntriesAndErrorModes(t *testing.T) {
	setupIsolatedNodeCache(t)
	mr := ensureTestMiniredis(t)

	metricTime := time.Unix(1700004000, 0).UTC()
	UpsertNode(&node.Node{InsID: "node-healthy", IP: "10.0.0.1", Healthy: true})
	UpsertNode(&node.Node{InsID: "node-malformed", IP: "10.0.0.2", Healthy: true})
	UpsertNode(&node.Node{InsID: "node-wrongtype", IP: "10.0.0.3", Healthy: true})

	seedNodeMetricHash(mr, rediskey.NodeMetric("node-healthy"), "node-healthy", 4444, 8192, 6, metricTime)
	mr.HSet(rediskey.NodeMetric("node-malformed"), "ins_id", "node-malformed", "quota_cpu_usage", "not-an-int")
	if err := mr.Set(rediskey.NodeMetric("node-wrongtype"), "plain-string-not-hash"); err != nil {
		t.Fatalf("mr.Set: %v", err)
	}

	// Startup path (loadMetricFromRedis / failFast=true) returns error to caller.
	if err := l.loadMetricFromRedis(); err == nil {
		t.Fatal("expected loadMetricFromRedis to return error on malformed/WRONGTYPE entry")
	}

	// Reset healthy node to verify loopUpdateMetric path (failFast=false) updates
	// healthy nodes despite malformed and WRONGTYPE siblings.
	UpsertNode(&node.Node{InsID: "node-healthy", IP: "10.0.0.1", Healthy: true, QuotaCpuUsage: 0})
	if err := l.syncMetricsFromRedis(context.Background(), false); err != nil {
		t.Fatalf("loopUpdateMetric path should not return error, got: %v", err)
	}
	gotHealthy, _ := GetNode("node-healthy")
	if gotHealthy.QuotaCpuUsage != 4444 || gotHealthy.QuotaMemUsage != 8192 || gotHealthy.MvmNum != 6 {
		t.Fatalf("healthy node not updated when siblings failed: %+v", gotHealthy)
	}
}

func TestSyncNodeMetricsEmptyCache(t *testing.T) {
	setupIsolatedNodeCache(t)

	var calls atomic.Int64
	origFn := redisBatchHGetAllFn
	redisBatchHGetAllFn = func(keys []string) ([]wrapredis.BatchHashResult, error) {
		calls.Add(1)
		return origFn(keys)
	}
	t.Cleanup(func() { redisBatchHGetAllFn = origFn })

	if err := l.loadMetricFromRedis(); err != nil {
		t.Fatalf("loadMetricFromRedis on empty cache: %v", err)
	}
	if err := l.syncMetricsFromRedis(context.Background(), false); err != nil {
		t.Fatalf("syncMetricsFromRedis on empty cache: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 Redis batch calls on empty cache, got %d", calls.Load())
	}
}

type flushCountingConn struct {
	redis.Conn
	flushes *atomic.Int64
	doCalls *atomic.Int64
}

func (c *flushCountingConn) Do(commandName string, args ...interface{}) (interface{}, error) {
	if commandName != "" {
		c.doCalls.Add(1)
	}
	return c.Conn.Do(commandName, args...)
}

func (c *flushCountingConn) Flush() error {
	c.flushes.Add(1)
	return c.Conn.Flush()
}

func TestSyncNodeMetricsRoundTripScaling(t *testing.T) {
	cases := []struct {
		name           string
		totalNodes     int
		legacyNodes    int
		wantMaxFlushes int64
	}{
		{
			name:           "500 primary nodes",
			totalNodes:     500,
			legacyNodes:    0,
			wantMaxFlushes: int64((500 + wrapredis.DefaultBatchHGetAllSize - 1) / wrapredis.DefaultBatchHGetAllSize),
		},
		{
			name:        "500 nodes with 50 legacy fallback",
			totalNodes:  500,
			legacyNodes: 50,
			// Phase 1: ceil(500/200) = 3; Phase 2: ceil(50/200) = 1 => 4 flushes total.
			wantMaxFlushes: int64((500+wrapredis.DefaultBatchHGetAllSize-1)/wrapredis.DefaultBatchHGetAllSize) +
				int64((50+wrapredis.DefaultBatchHGetAllSize-1)/wrapredis.DefaultBatchHGetAllSize),
		},
		{
			name:           "2000 primary nodes (<= 20 round-trips)",
			totalNodes:     2000,
			legacyNodes:    0,
			wantMaxFlushes: int64((2000 + wrapredis.DefaultBatchHGetAllSize - 1) / wrapredis.DefaultBatchHGetAllSize),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupIsolatedNodeCache(t)
			mr := miniredis.RunT(t)

			metricTime := time.Unix(1700005000, 0).UTC()
			for i := 0; i < tc.totalNodes; i++ {
				id := fmt.Sprintf("scale-node-%04d", i)
				UpsertNode(&node.Node{InsID: id, IP: "10.0.0.1", Healthy: true})
				key := rediskey.NodeMetric(id)
				if i < tc.legacyNodes {
					key = rediskey.LegacyNodeMetric(id)
				}
				seedNodeMetricHash(mr, key, id, int64(1000+i), 2048, 3, metricTime)
			}

			var flushes, doCalls atomic.Int64
			rw := &wrapredis.RedisWrap{
				ModuleName: "scale-test",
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
						return &flushCountingConn{Conn: raw, flushes: &flushes, doCalls: &doCalls}, nil
					},
				},
			}
			t.Cleanup(func() { _ = rw.RedisConnPool.Close() })

			origFn := redisBatchHGetAllFn
			redisBatchHGetAllFn = rw.BatchHGetAll
			t.Cleanup(func() { redisBatchHGetAllFn = origFn })

			if err := l.syncMetricsFromRedis(context.Background(), true); err != nil {
				t.Fatalf("syncMetricsFromRedis failed: %v", err)
			}

			if doCalls.Load() != 0 {
				t.Fatalf("expected 0 unbatched Do calls, got %d", doCalls.Load())
			}
			if flushes.Load() > tc.wantMaxFlushes {
				t.Fatalf("flushes = %d, want <= %d (O(N/batchSize), not O(N))", flushes.Load(), tc.wantMaxFlushes)
			}
			if tc.totalNodes == 2000 && flushes.Load() > 20 {
				t.Fatalf("2000 nodes used %d flushes, exceeds 20 round-trip budget", flushes.Load())
			}
			if active := rw.RedisConnPool.ActiveCount(); active > 1 {
				t.Fatalf("active pool connections = %d, want <= 1", active)
			}

			// Spot-check first (possibly legacy) and last (primary) node updates.
			first, ok := GetNode("scale-node-0000")
			if !ok || first.QuotaCpuUsage != 1000 {
				t.Fatalf("scale-node-0000 not synced: %+v", first)
			}
			lastID := fmt.Sprintf("scale-node-%04d", tc.totalNodes-1)
			last, ok := GetNode(lastID)
			if !ok || last.QuotaCpuUsage != int64(1000+tc.totalNodes-1) {
				t.Fatalf("%s not synced: %+v", lastID, last)
			}
		})
	}
}
