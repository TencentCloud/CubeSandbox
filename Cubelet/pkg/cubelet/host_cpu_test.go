// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubelet

import (
	"testing"

	"github.com/prometheus/procfs"
)

func TestHostCPUUtil(t *testing.T) {
	var s hostCPUSampler
	if s.update(procfs.CPUStat{User: 10, Idle: 10}) != nil {
		t.Fatal("first sample has no baseline")
	}
	// Four busy seconds (including guest) and one idle second (including I/O wait).
	cur := procfs.CPUStat{User: 13, Guest: 2, System: 1, Idle: 10.5, Iowait: 0.5}
	if got := s.update(cur); got == nil || *got != 80 {
		t.Fatalf("expected 80%% busy, got %v", got)
	}
	if s.update(cur) != nil {
		t.Fatal("no elapsed ticks")
	}
	cur.Idle++
	if got := s.update(cur); got == nil || *got != 0 {
		t.Fatal("zero busy must be reported")
	}
	if s.update(procfs.CPUStat{}) != nil {
		t.Fatal("counter reset should rebase")
	}
	if got := s.update(procfs.CPUStat{System: 1}); got == nil || *got != 100 {
		t.Fatal("failed to recover after counter reset")
	}
}

func TestHostMemoryUsage(t *testing.T) {
	total, available := uint64(8<<30), uint64(3<<30)+123
	info := procfs.Meminfo{MemTotalBytes: &total, MemAvailableBytes: &available}
	if got := hostMemoryUsage(info); got == nil || *got != 5120 {
		t.Fatalf("expected 5120 MiB, got %v", got)
	}
	total += 512 << 10
	if got := hostMemoryUsage(info); got == nil || *got != 5121 {
		t.Fatalf("expected 5121 MiB for non-aligned MemTotal, got %v", got)
	}
	total = 8 << 30
	available = total
	if got := hostMemoryUsage(info); got == nil || *got != 0 {
		t.Fatal("zero usage must be reported")
	}
	available++
	if hostMemoryUsage(info) != nil || hostMemoryUsage(procfs.Meminfo{}) != nil {
		t.Fatal("invalid memory counters")
	}
}
