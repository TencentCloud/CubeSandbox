// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package nodemetric

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

func TestWriteNodeMetric_NilPool(t *testing.T) {
	cleanup := SetWriteNodeMetricHook(nil)
	defer cleanup()

	m := &NodeMetric{
		NodeID:        "node-1",
		MetricTime:    time.Now(),
		HasAllocated:  true,
		MilliCPUUsage: 1000,
	}
	if err := WriteNodeMetric(m); err != nil {
		t.Errorf("expected nil err, got %v", err)
	}
}

func TestWriteNodeMetric_EmptyMetrics(t *testing.T) {
	var called bool
	cleanup := SetWriteNodeMetricHook(func(m *NodeMetric) error {
		called = true
		return nil
	})
	defer cleanup()

	m := &NodeMetric{NodeID: "node-1", MetricTime: time.Now()}
	if err := WriteNodeMetric(m); err != nil {
		t.Fatalf("write: %v", err)
	}
	if called {
		t.Error("expected hook not to be called for empty metrics")
	}
}

func TestWriteNodeMetric_MissingNodeID(t *testing.T) {
	cleanup := SetWriteNodeMetricHook(func(m *NodeMetric) error {
		return nil
	})
	defer cleanup()

	m := &NodeMetric{HasAllocated: true, MilliCPUUsage: 1000}
	if err := WriteNodeMetric(m); err == nil {
		t.Error("expected error for missing node id")
	}
}

func TestWriteNodeMetric_HookErrorPropagated(t *testing.T) {
	wantErr := errors.New("redis down")
	cleanup := SetWriteNodeMetricHook(func(m *NodeMetric) error {
		return wantErr
	})
	defer cleanup()

	m := &NodeMetric{NodeID: "node-1", MetricTime: time.Now(), HasAllocated: true, MilliCPUUsage: 1000}
	if err := WriteNodeMetric(m); err != wantErr {
		t.Errorf("err = %v, want %v", err, wantErr)
	}
}

func TestParseRedisAddrs(t *testing.T) {
	cases := []struct {
		input string
		want  int
	}{
		{"", 0},
		{"10.0.0.1", 1},
		{"10.0.0.1,10.0.0.2", 2},
		{" 10.0.0.1 , 10.0.0.2 ", 2},
		{"10.0.0.1:26380,10.0.0.2", 2},
	}
	for _, tc := range cases {
		got := parseRedisAddrs(tc.input)
		if len(got) != tc.want {
			t.Errorf("parseRedisAddrs(%q) = %d addrs, want %d", tc.input, len(got), tc.want)
		}
	}
	// Bare host defaults to sentinel port 26379.
	addrs := parseRedisAddrs("10.0.0.1")
	if addrs[0] != "10.0.0.1:26379" {
		t.Errorf("bare host should default to :26379, got %s", addrs[0])
	}
}

func TestBuildRedisURLUsesConfiguredDatabase(t *testing.T) {
	if got := buildRedisURL("redis.example", 6380, 7, "secret"); got != "redis://:secret@redis.example:6380/7" {
		t.Fatalf("buildRedisURL() = %q, want configured database", got)
	}
	if got := buildRedisURL("redis.example", 0, 0, ""); got != "redis://redis.example:6379/0" {
		t.Fatalf("buildRedisURL() default = %q, want database 0", got)
	}
}

func TestResolveRedisConnectionPrefersURL(t *testing.T) {
	cfg := &config.Config{
		RedisURL:              "redis://url-user:url-pass@url.example:6380/7?pool_size=10",
		RedisHost:             "split.example",
		RedisPort:             6381,
		RedisDB:               3,
		RedisPassword:         "split-pass",
		RedisMasterName:       "mymaster",
		RedisSentinelNodes:    "sentinel.example:26379",
		RedisSentinelPassword: "sentinel-pass",
	}

	gotURL, sentinel, err := resolveRedisConnection(cfg)
	if err != nil {
		t.Fatalf("resolveRedisConnection: %v", err)
	}
	if sentinel {
		t.Fatal("resolveRedisConnection() selected Sentinel despite REDIS_URL")
	}
	if gotURL != cfg.RedisURL {
		t.Fatalf("resolveRedisConnection() URL = %q, want unchanged %q", gotURL, cfg.RedisURL)
	}
}

func TestDialSentinelSelectsConfiguredDatabase(t *testing.T) {
	sentinelLn := listenTestRedis(t)
	masterLn := listenTestRedis(t)
	masterDB := make(chan int, 1)

	go serveTestSentinel(t, sentinelLn, masterLn.Addr().(*net.TCPAddr).Port)
	go serveTestMaster(t, masterLn, masterDB)

	cfg := &config.Config{
		RedisMasterName:    "mymaster",
		RedisSentinelNodes: sentinelLn.Addr().String(),
		RedisDB:            7,
	}
	conn, err := dialSentinel(cfg)
	if err != nil {
		t.Fatalf("dialSentinel: %v", err)
	}
	defer conn.Close()

	select {
	case got := <-masterDB:
		if got != 7 {
			t.Fatalf("master selected database %d, want 7", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for master SELECT")
	}
}

func listenTestRedis(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func serveTestSentinel(t *testing.T, ln net.Listener, masterPort int) {
	t.Helper()
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	cmd, err := readTestRedisCommand(conn)
	if err != nil || len(cmd) != 3 || strings.ToUpper(cmd[0]) != "SENTINEL" {
		return
	}
	fmt.Fprintf(conn, "*2\r\n$9\r\n127.0.0.1\r\n$%d\r\n%d\r\n", len(strconv.Itoa(masterPort)), masterPort)
}

func serveTestMaster(t *testing.T, ln net.Listener, selectedDB chan<- int) {
	t.Helper()
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	cmd, err := readTestRedisCommand(conn)
	if err != nil || len(cmd) != 2 || strings.ToUpper(cmd[0]) != "SELECT" {
		return
	}
	db, err := strconv.Atoi(cmd[1])
	if err != nil {
		return
	}
	selectedDB <- db
	fmt.Fprint(conn, "+OK\r\n")
}

func readTestRedisCommand(r net.Conn) ([]string, error) {
	br := bufio.NewReader(r)
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP header %q", line)
	}
	count, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	cmd := make([]string, 0, count)
	for i := 0; i < count; i++ {
		line, err = br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(line, "$") {
			return nil, fmt.Errorf("unexpected RESP bulk header %q", line)
		}
		length, err := strconv.Atoi(strings.TrimSpace(line[1:]))
		if err != nil {
			return nil, err
		}
		value := make([]byte, length+2)
		if _, err := io.ReadFull(br, value); err != nil {
			return nil, err
		}
		cmd = append(cmd, string(value[:length]))
	}
	return cmd, nil
}

func TestPing_NilPool(t *testing.T) {
	saved := pool
	pool = nil
	defer func() { pool = saved }()

	if err := Ping(context.Background()); err == nil {
		t.Error("expected error for nil pool")
	}
}

func TestPing_UnreachablePool(t *testing.T) {
	saved := pool
	pool = &redis.Pool{
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp", "127.0.0.1:1", // unused port
				redis.DialConnectTimeout(100*time.Millisecond),
			)
		},
	}
	defer func() { pool = saved }()

	if err := Ping(context.Background()); err == nil {
		t.Error("expected error for unreachable redis")
	}
}

func TestReadNodeMetric_EmptyNodeID(t *testing.T) {
	if _, err := ReadNodeMetric(""); err == nil {
		t.Error("expected error for empty node id")
	}
}

func TestReadNodeMetric_NilPool(t *testing.T) {
	saved := pool
	pool = nil
	defer func() { pool = saved }()

	m, err := ReadNodeMetric("node-1")
	if err != nil {
		t.Fatalf("expected nil err, got %v", err)
	}
	if m != nil {
		t.Errorf("expected nil metric for nil pool, got %+v", m)
	}
}

func TestReadNodeMetric_Hook(t *testing.T) {
	want := &NodeMetric{
		NodeID:              "node-1",
		MetricTime:          time.Now().Truncate(time.Second),
		HasAllocated:        true,
		MilliCPUUsage:       2000,
		MemoryMBUsage:       2048,
		MvmNum:              3,
		NicQueues:           4,
		HasDisk:             true,
		DataDiskUsagePer:    55.5,
		StorageDiskUsagePer: 66.6,
		SysDiskUsagePer:     77.7,
	}
	cleanup := SetReadNodeMetricHook(func(nodeID string) (*NodeMetric, error) {
		if nodeID != "node-1" {
			t.Errorf("nodeID = %q, want node-1", nodeID)
		}
		return want, nil
	})
	defer cleanup()

	got, err := ReadNodeMetric("node-1")
	if err != nil {
		t.Fatalf("ReadNodeMetric: %v", err)
	}
	if got == nil {
		t.Fatal("expected non-nil metric")
	}
	if got.MvmNum != 3 || got.MilliCPUUsage != 2000 || got.DataDiskUsagePer != 55.5 {
		t.Errorf("metric = %+v, want %+v", got, want)
	}
}

func TestReadNodeMetric_HookErrorPropagated(t *testing.T) {
	wantErr := errors.New("redis read failed")
	cleanup := SetReadNodeMetricHook(func(nodeID string) (*NodeMetric, error) {
		return nil, wantErr
	})
	defer cleanup()

	if _, err := ReadNodeMetric("node-1"); err != wantErr {
		t.Errorf("err = %v, want %v", err, wantErr)
	}
}

func TestReadNodeMetric_HookMiss(t *testing.T) {
	cleanup := SetReadNodeMetricHook(func(nodeID string) (*NodeMetric, error) {
		return nil, nil // Redis miss
	})
	defer cleanup()

	m, err := ReadNodeMetric("node-1")
	if err != nil {
		t.Fatalf("expected nil err on miss, got %v", err)
	}
	if m != nil {
		t.Errorf("expected nil metric on miss, got %+v", m)
	}
}

// Run against an isolated Redis instance to exercise the actual Lua and redigo encoding.
func TestHostMetricsRedis(t *testing.T) {
	addr := os.Getenv("CUBE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set CUBE_TEST_REDIS_ADDR to an isolated Redis instance")
	}
	prev := pool
	pool = &redis.Pool{Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) }}
	defer func() { pool.Close(); pool = prev }()
	id := fmt.Sprintf("test-host-%d", time.Now().UnixNano())
	defer DeleteNodeMetric(id)
	start := time.Now().UTC()
	high, zero, used := 91.5, 0.0, int64(300)
	write := func(m NodeMetric) {
		m.NodeID = id
		if err := WriteNodeMetric(&m); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *NodeMetric {
		m, err := ReadNodeMetric(id)
		if err != nil || m == nil {
			t.Fatalf("read: %v %v", m, err)
		}
		return m
	}
	write(NodeMetric{MetricTime: start, HasAllocated: true, HostMetrics: true, CPUUtil: &high, MemUsage: &used, MilliCPUUsage: 1000})
	write(NodeMetric{MetricTime: start.Add(-time.Second), HasAllocated: true, CPUUtil: &zero})
	write(NodeMetric{MetricTime: start.Add(time.Second), HasDisk: true})
	m := read()
	if !m.MetricTime.Equal(start) || !m.HostMetrics || m.MilliCPUUsage != 1000 || m.CPUUtil == nil || *m.CPUUtil != high || m.MemUsage == nil || *m.MemUsage != used {
		t.Fatalf("stale or disk-only report changed allocation: %+v", m)
	}
	next := start.Add(2 * time.Second)
	write(NodeMetric{MetricTime: next, HasAllocated: true, HostMetrics: true, CPUUtil: &zero})
	m = read()
	if m.CPUUtil == nil || *m.CPUUtil != 0 || !m.CpuUtilUpdate.Equal(next) || !m.MemUsageUpdate.Equal(start) || m.MemUsage == nil || *m.MemUsage != used {
		t.Fatalf("independent host samples: %+v", m)
	}

	// Simulate a future high-water mark left behind by an older writer.
	future := start.Add(time.Hour).Format("2006-01-02T15:04:05.000000000Z")
	conn := pool.Get()
	_, err := conn.Do("HSET", nodeMetricKeyPrefix+id, "allocated_at", future, "update_at", future,
		"cpu_util_update_at", future, "mem_usage_update_at", future)
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	next = next.Add(time.Second)
	write(NodeMetric{MetricTime: next, HasAllocated: true, HostMetrics: true, CPUUtil: &high, MemUsage: &used, MilliCPUUsage: 9000})
	if m := read(); !m.MetricTime.Equal(next) || !m.CpuUtilUpdate.Equal(next) || !m.MemUsageUpdate.Equal(next) || m.MilliCPUUsage != 9000 {
		t.Fatalf("clock correction: %+v", m)
	}
	legacy := next.Add(time.Second)
	write(NodeMetric{MetricTime: legacy, HasAllocated: true, MilliCPUUsage: 2000})
	write(NodeMetric{MetricTime: next, HasAllocated: true, HostMetrics: true, CPUUtil: &high, MemUsage: &used})
	if m := read(); m.HostMetrics || m.CPUUtil != nil || m.MemUsage != nil || m.MilliCPUUsage != 2000 {
		t.Fatalf("late sample after downgrade: %+v", m)
	}

	defer DeleteNodeSnapshot(id)
	snap := &model.NodeSnapshot{NodeID: id, HeartbeatReceivedAt: start}
	WriteNodeSnapshot(snap)
	snap.HeartbeatReceivedAt = next
	WriteHeartbeatSnapshot(snap, start)
	if got, err := ReadNodeSnapshot(id); err != nil || got == nil || !got.HeartbeatReceivedAt.Equal(next) {
		t.Fatalf("heartbeat snapshot: %+v, err=%v", got, err)
	}
	snap.HeartbeatReceivedAt = start.Add(time.Second)
	WriteHeartbeatSnapshot(snap, start)
	// A third writer must not repopulate the invalidated entry.
	WriteHeartbeatSnapshot(snap, start)
	if got, err := ReadNodeSnapshot(id); err != nil || got != nil {
		t.Fatalf("concurrent snapshot was not invalidated: %+v, err=%v", got, err)
	}
}
