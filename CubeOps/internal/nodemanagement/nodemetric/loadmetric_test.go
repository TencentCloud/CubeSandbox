// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package nodemetric

import (
	"sort"
	"testing"
	"time"
)

// loadAt is a fixed sampling instant so tests can assert exact round-trips.
var loadAt = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

// TestNodeMetricFields_LoadGroupPinsContractNames feeds a full metric
// through the HSET field builder and asserts the exact field names and
// values of the load group. These names are the cross-component contract
// with CubeMaster's RedisNodeInfo — a rename here must fail the build's
// tests, not silently drop the load group at runtime (issue #2870 review).
func TestNodeMetricFields_LoadGroupPinsContractNames(t *testing.T) {
	fields, err := nodeMetricFields(&NodeMetric{
		NodeID:         "n0",
		MetricTime:     loadAt,
		HasLoad:        true,
		CpuUtil:        37.5,
		MemUsageMB:     2048,
		LoadMetricTime: loadAt,
	})
	if err != nil {
		t.Fatalf("nodeMetricFields returned error: %v", err)
	}
	got := map[string]any{}
	for i := 0; i+1 < len(fields); i += 2 {
		got[fields[i].(string)] = fields[i+1]
	}
	if v, ok := got["cpu_util"]; !ok || v != 37.5 {
		t.Fatalf("cpu_util = %v (present=%v), want 37.5", v, ok)
	}
	if v, ok := got["mem_load_mb_usage"]; !ok || v != int64(2048) {
		t.Fatalf("mem_load_mb_usage = %v (present=%v), want 2048", v, ok)
	}
	loadStampBytes, _ := loadAt.MarshalText()
	loadStamp := string(loadStampBytes)
	if v, ok := got["load_update_at"]; !ok || v != loadStamp {
		t.Fatalf("load_update_at = %v (present=%v), want %v", v, ok, loadStamp)
	}
	// The load group must not leak into the quota group's fields.
	if _, ok := got["quota_cpu_usage"]; ok {
		t.Fatalf("load-only metric must not carry quota fields")
	}
}

// TestNodeMetricFields_LoadAbsentOmitsGroup guards the writer: without
// HasLoad the contract fields must be absent entirely, so an old reader
// keeps the previous values instead of zeroing them.
func TestNodeMetricFields_LoadAbsentOmitsGroup(t *testing.T) {
	fields, err := nodeMetricFields(&NodeMetric{
		NodeID:         "n0",
		MetricTime:     loadAt,
		HasAllocated:   true,
		MilliCPUUsage:  1000,
		LoadMetricTime: loadAt,
	})
	if err != nil {
		t.Fatalf("nodeMetricFields returned error: %v", err)
	}
	for i := 0; i+1 < len(fields); i += 2 {
		if name := fields[i].(string); name == "cpu_util" || name == "mem_load_mb_usage" || name == "load_update_at" {
			t.Fatalf("field %q must be absent when HasLoad is false", name)
		}
	}
}

// TestParseNodeMetricFields_LoadGroupRoundTrip feeds a canned HGETALL map
// (exactly the fields the writer emits) into the real parser and asserts
// the load group survives — hook-based tests bypassed this parsing entirely
// (issue #2870 review).
func TestParseNodeMetricFields_LoadGroupRoundTrip(t *testing.T) {
	loadStampBytes, _ := loadAt.MarshalText()
	loadStamp := string(loadStampBytes)
	m := map[string]string{
		"ins_id":            "n0",
		"update_at":         loadStamp,
		"load_update_at":    loadStamp,
		"cpu_util":          "12.5",
		"mem_load_mb_usage": "4096",
	}
	nm := parseNodeMetricFields("n0", m)
	if !nm.HasLoad {
		t.Fatalf("load group missing after parse: %+v", nm)
	}
	if nm.CpuUtil != 12.5 {
		t.Fatalf("cpu util = %v, want 12.5", nm.CpuUtil)
	}
	if nm.MemUsageMB != 4096 {
		t.Fatalf("mem usage = %v, want 4096", nm.MemUsageMB)
	}
	if !nm.LoadMetricTime.Equal(loadAt) {
		t.Fatalf("load metric time = %v, want %v", nm.LoadMetricTime, loadAt)
	}
}

// TestParseNodeMetricFields_MissingLoadKeepsDefaults verifies the reader
// treats a hash without load fields as "group absent" (old cubelet), not as
// a zero load.
func TestParseNodeMetricFields_MissingLoadKeepsDefaults(t *testing.T) {
	loadStampBytes, _ := loadAt.MarshalText()
	loadStamp := string(loadStampBytes)
	m := map[string]string{
		"ins_id":           "n0",
		"update_at":        loadStamp,
		"quota_cpu_usage":  "1000",
		"quota_mem_mb_use": "0",
	}
	nm := parseNodeMetricFields("n0", m)
	if nm.HasLoad {
		t.Fatalf("a hash without load fields must not report HasLoad")
	}
	if nm.CpuUtil != 0 || nm.MemUsageMB != 0 {
		t.Fatalf("placeholders must stay zero when the group is absent")
	}
	// Sanity: the allocated group still parses from the same map.
	if !nm.HasAllocated || nm.MilliCPUUsage != 1000 {
		t.Fatalf("allocated group corrupted: %+v", nm)
	}
}

// TestNodeMetricFields_SortedNames is a change-detector summary of the full
// contract: it makes any addition or removal of hash fields an explicit
// test update instead of a silent wire change.
func TestNodeMetricFields_SortedNames(t *testing.T) {
	fields, err := nodeMetricFields(&NodeMetric{
		NodeID:              "n0",
		MetricTime:          loadAt,
		HasAllocated:        true,
		MilliCPUUsage:       1,
		MemoryMBUsage:       2,
		MvmNum:              3,
		NicQueues:           4,
		HasDisk:             true,
		DataDiskUsagePer:    5,
		StorageDiskUsagePer: 6,
		SysDiskUsagePer:     7,
		HasLoad:             true,
		CpuUtil:             8.5,
		MemUsageMB:          9,
		LoadMetricTime:      loadAt,
	})
	if err != nil {
		t.Fatalf("nodeMetricFields returned error: %v", err)
	}
	var names []string
	for i := 0; i < len(fields); i += 2 {
		names = append(names, fields[i].(string))
	}
	sort.Strings(names)
	want := []string{
		"cpu_util",
		"data_disk_usage_per",
		"ins_id",
		"load_update_at",
		"mem_load_mb_usage",
		"mvm_num",
		"nic_queues",
		"quota_cpu_usage",
		"quota_mem_mb_usage",
		"storage_disk_usage_per",
		"sys_disk_usage_per",
		"update_at",
	}
	if len(names) != len(want) {
		t.Fatalf("field count = %d, want %d: %v", len(names), len(want), names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("field %d = %q, want %q (the Redis field contract changed)", i, names[i], want[i])
		}
	}
}
