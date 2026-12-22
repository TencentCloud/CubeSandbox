// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package localcache

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/patrickmn/go-cache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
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

func TestNodeMetricHostCPUUtil(t *testing.T) {
	mr := ensureTestMiniredis(t)
	key := rediskey.NodeMetric("cpu-test")
	mr.HSet(key, "ins_id", "cpu-test", "quota_cpu_usage", "4096")
	for _, tc := range []struct {
		raw  string
		want float64
	}{{"", 0}, {"85.5", 85.5}, {"0", 0}} {
		if tc.raw != "" {
			mr.HSet(key, "cpu_util", tc.raw)
		}
		n, ok, err := new(local).getNodeMetricWithFallback(context.Background(), "cpu-test")
		if err != nil || !ok || n == nil || n.CpuUtil != tc.want || n.QuotaCpuUsage != 4096 {
			t.Fatalf("cpu_util=%q: node=%+v ok=%v err=%v", tc.raw, n, ok, err)
		}
	}
}

func TestHostMetricOrder(t *testing.T) {
	mr := ensureTestMiniredis(t)
	now := time.Now().UTC()
	mr.HSet(rediskey.NodeMetric("sample"), "ins_id", "sample", "update_at", now.Format(time.RFC3339Nano), "host_metrics", "1", "cpu_util", "91", "cpu_util_update_at", now.Format(time.RFC3339Nano), "mem_load_mb_usage", "300", "mem_usage_update_at", now.Format(time.RFC3339Nano))
	l := &local{cache: cache.New(0, 0)}
	n, ok, err := l.getNodeMetricWithFallback(context.Background(), "sample")
	if err != nil || !ok || !n.HostMetrics || !n.CpuUtilUpdate.Equal(now) || !n.MemUsageUpdate.Equal(now) {
		t.Fatalf("metric=%+v err=%v", n, err)
	}
	l.cache.SetDefault(n.ID(), n)
	err = l.updateNodeMetric(&node.Node{InsID: n.ID(), MetricUpdate: now.Add(-time.Second), CpuUtil: 1, CpuUtilUpdate: now.Add(-time.Second), MemUsage: 200, MemUsageUpdate: now.Add(time.Second)})
	if err != nil || !n.HostMetrics || !n.MetricUpdate.Equal(now) || n.CpuUtil != 91 || n.MemUsage != 200 {
		t.Fatalf("metric=%+v err=%v", n, err)
	}
}

func TestHostMetricRecovery(t *testing.T) {
	now := time.Now()
	future := now.Add(time.Hour)
	l := &local{cache: cache.New(0, 0)}
	n := &node.Node{InsID: "recover", HostMetrics: true, MetricUpdate: future,
		CpuUtil: 5, CpuUtilUpdate: future, MemUsage: 100, MemUsageUpdate: future}
	l.cache.SetDefault(n.ID(), n)
	current := &node.Node{InsID: n.ID(), HostMetrics: true, MetricUpdate: now, QuotaCpuUsage: 9000,
		CpuUtil: 95, CpuUtilUpdate: now, MemUsage: 7000, MemUsageUpdate: now}
	if err := l.updateNodeMetric(current); err != nil || n.QuotaCpuUsage != 9000 || n.CpuUtil != 95 || n.MemUsage != 7000 {
		t.Fatalf("clock correction: node=%+v err=%v", n, err)
	}
	legacy := &node.Node{InsID: n.ID(), MetricUpdate: now.Add(time.Second), QuotaCpuUsage: 1000}
	for _, report := range []*node.Node{legacy, current} {
		if err := l.updateNodeMetric(report); err != nil || n.HostMetrics || n.QuotaCpuUsage != 1000 ||
			n.CpuUtil != 0 || !n.CpuUtilUpdate.IsZero() || n.MemUsage != 0 || !n.MemUsageUpdate.IsZero() {
			t.Fatalf("legacy allocation: node=%+v err=%v", n, err)
		}
	}
}
