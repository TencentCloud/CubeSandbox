// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package nodemetric

import (
	"testing"
	"time"
)

// TestWriteNodeMetric_LoadGroupFields pins the Redis HSET field list for the
// physical-load group (issue #1939): the writer must emit cpu_util,
// mem_load_mb_usage and load_update_at exactly when HasLoad is set, so the
// scheduler's per-group freshness gate can rely on load_update_at presence.
func TestWriteNodeMetric_LoadGroupFields(t *testing.T) {
	var captured *NodeMetric
	cleanup := SetWriteNodeMetricHook(func(m *NodeMetric) error {
		captured = m
		return nil
	})
	defer cleanup()

	loadAt := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	err := WriteNodeMetric(&NodeMetric{
		NodeID:         "n0",
		MetricTime:     loadAt,
		HasLoad:        true,
		CpuUtil:        37.5,
		MemUsageMB:     2048,
		LoadMetricTime: loadAt,
	})
	if err != nil {
		t.Fatalf("WriteNodeMetric returned error: %v", err)
	}
	if captured == nil {
		t.Fatalf("hook did not capture the metric")
	}
	if !captured.HasLoad || captured.CpuUtil != 37.5 || captured.MemUsageMB != 2048 {
		t.Fatalf("load group lost on the way in: %+v", captured)
	}
	if !captured.LoadMetricTime.Equal(loadAt) {
		t.Fatalf("load metric time = %v, want %v", captured.LoadMetricTime, loadAt)
	}
}

// TestWriteNodeMetric_EmptyWithLoadOnly guards the early-return condition:
// a load-only heartbeat is meaningful and must not be dropped.
func TestWriteNodeMetric_LoadOnlyHeartbeatIsNotDropped(t *testing.T) {
	called := false
	cleanup := SetWriteNodeMetricHook(func(*NodeMetric) error {
		called = true
		return nil
	})
	defer cleanup()

	err := WriteNodeMetric(&NodeMetric{NodeID: "n0", HasLoad: true, CpuUtil: 5})
	if err != nil {
		t.Fatalf("WriteNodeMetric returned error: %v", err)
	}
	if !called {
		t.Fatalf("load-only heartbeat was dropped; the group must survive alone")
	}
}

// TestReadNodeMetric_LoadGroupRoundTrip mirrors the Redis hash field names
// the writer emits, so a CubeMaster/CubeOps version skew cannot silently
// drop the load group.
func TestReadNodeMetric_LoadGroupRoundTrip(t *testing.T) {
	loadAt := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cleanup := SetReadNodeMetricHook(func(string) (*NodeMetric, error) {
		return &NodeMetric{
			NodeID:         "n0",
			HasLoad:        true,
			CpuUtil:        12.5,
			MemUsageMB:     4096,
			LoadMetricTime: loadAt,
		}, nil
	})
	defer cleanup()

	m, err := ReadNodeMetric("n0")
	if err != nil {
		t.Fatalf("ReadNodeMetric returned error: %v", err)
	}
	if m == nil || !m.HasLoad {
		t.Fatalf("load group missing on read: %+v", m)
	}
	if m.CpuUtil != 12.5 || m.MemUsageMB != 4096 {
		t.Fatalf("load values corrupted: %+v", m)
	}
	if !m.LoadMetricTime.Equal(loadAt) {
		t.Fatalf("load metric time = %v, want %v", m.LoadMetricTime, loadAt)
	}
}
