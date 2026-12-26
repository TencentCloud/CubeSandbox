// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package hostload

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const statIdle = "cpu  100 0 100 700 100 0 0 0 0 0\n"

func writeProcFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestHostLoadSampler_FirstCollectHasNoReading(t *testing.T) {
	dir := t.TempDir()
	statPath := writeProcFile(t, dir, "stat", statIdle)
	memPath := writeProcFile(t, dir, "meminfo",
		"MemTotal:   32597832 kB\nMemAvailable: 10000000 kB\n")

	var s Sampler
	procStatPath, procMemInfoPath = statPath, memPath
	t.Cleanup(func() { procStatPath, procMemInfoPath = "/proc/stat", "/proc/meminfo" })

	load, at, ok := s.collect()
	if ok {
		t.Fatalf("first collect must report no reading (no delta baseline yet)")
	}
	if load != nil || !at.IsZero() {
		t.Fatalf("first collect must not fabricate values: load=%v at=%v", load, at)
	}
}

func TestHostLoadSampler_SecondCollectComputesDelta(t *testing.T) {
	dir := t.TempDir()
	// 20% busy window: delta total=500, idle=400.
	statPath := writeProcFile(t, dir, "stat", "cpu  200 0 100 800 100 0 0 0 0 0\n")
	memPath := writeProcFile(t, dir, "meminfo",
		"MemTotal:   32597832 kB\nMemAvailable: 10000000 kB\n")

	var s Sampler
	procStatPath, procMemInfoPath = statPath, memPath
	t.Cleanup(func() { procStatPath, procMemInfoPath = "/proc/stat", "/proc/meminfo" })

	if _, _, ok := s.collect(); ok {
		t.Fatalf("baseline collect must not report a reading")
	}
	time.Sleep(2 * time.Millisecond)
	// Bump the counters: +500 total, +400 idle -> 20% busy.
	if err := os.WriteFile(statPath, []byte("cpu  300 0 100 1200 100 0 0 0 0 0\n"), 0o644); err != nil {
		t.Fatalf("rewrite stat: %v", err)
	}
	load, at, ok := s.collect()
	if !ok {
		t.Fatalf("second collect must report a reading")
	}
	if at.IsZero() {
		t.Fatalf("reading must carry the sampling instant")
	}
	if load.CpuUtilPercent < 19.9 || load.CpuUtilPercent > 20.1 {
		t.Fatalf("cpu util = %v, want ~20", load.CpuUtilPercent)
	}
	// 32597832 kB = 31834 MiB total; 10000000 kB = 9766 MiB available.
	if load.MemTotalMB != 31834 {
		t.Fatalf("mem total = %v, want 31834", load.MemTotalMB)
	}
	if load.MemAvailableMB != 9766 {
		t.Fatalf("mem available = %v, want 9766", load.MemAvailableMB)
	}
	if load.MemUsageMB != 31834-9766 {
		t.Fatalf("mem usage = %v, want total-available", load.MemUsageMB)
	}
}

func TestHostLoadSampler_CounterResetReportsNoReading(t *testing.T) {
	dir := t.TempDir()
	statPath := writeProcFile(t, dir, "stat", statIdle)
	memPath := writeProcFile(t, dir, "meminfo", "MemTotal:   1000 kB\nMemAvailable: 500 kB\n")

	var s Sampler
	procStatPath, procMemInfoPath = statPath, memPath
	t.Cleanup(func() { procStatPath, procMemInfoPath = "/proc/stat", "/proc/meminfo" })

	if _, _, ok := s.collect(); ok {
		t.Fatalf("baseline collect must not report a reading")
	}
	time.Sleep(2 * time.Millisecond)
	// A reset drops total below the previous sample: the delta goes negative
	// and must surface as "no reading" instead of a bogus utilization.
	if err := os.WriteFile(statPath, []byte("cpu  10 0 10 20 0 0 0 0 0 0\n"), 0o644); err != nil {
		t.Fatalf("rewrite stat: %v", err)
	}
	if _, _, ok := s.collect(); ok {
		t.Fatalf("counter reset must report no reading")
	}
}

func TestHostLoadSampler_MemWithoutAvailableFallsBack(t *testing.T) {
	dir := t.TempDir()
	statPath := writeProcFile(t, dir, "stat", statIdle)
	// Old kernel: no MemAvailable line; MemFree+Buffers+Cached is the fallback.
	memPath := writeProcFile(t, dir, "meminfo",
		"MemTotal:   4096000 kB\nMemFree: 1000000 kB\nBuffers:  200000 kB\nCached:   600000 kB\n")

	var s Sampler
	procStatPath, procMemInfoPath = statPath, memPath
	t.Cleanup(func() { procStatPath, procMemInfoPath = "/proc/stat", "/proc/meminfo" })

	if _, _, ok := s.collect(); ok {
		t.Fatalf("baseline collect must not report a reading")
	}
	time.Sleep(2 * time.Millisecond)
	if err := os.WriteFile(statPath, []byte("cpu  100 0 100 900 0 0 0 0 0 0\n"), 0o644); err != nil {
		t.Fatalf("rewrite stat: %v", err)
	}
	load, _, ok := s.collect()
	if !ok {
		t.Fatalf("second collect must report a reading")
	}
	// Available fallback = 1000000+200000+600000 = 1800000 kB = 1758 MiB.
	if load.MemAvailableMB != 1758 {
		t.Fatalf("mem available fallback = %v, want 1758", load.MemAvailableMB)
	}
}

func TestHostLoadSampler_UnreadableProcReportsNoReading(t *testing.T) {
	var s Sampler
	procStatPath = filepath.Join(t.TempDir(), "does-not-exist")
	procMemInfoPath = filepath.Join(t.TempDir(), "does-not-exist")
	t.Cleanup(func() { procStatPath, procMemInfoPath = "/proc/stat", "/proc/meminfo" })

	if _, _, ok := s.collect(); ok {
		t.Fatalf("unreadable proc files must report no reading")
	}
}

func TestHostLoadSampler_GuestTimeNotDoubleCounted(t *testing.T) {
	dir := t.TempDir()
	// Baseline: 100 user, 700 idle, 200 guest (already inside user).
	// Total (without guest) = 1000, idle = 700.
	statPath := writeProcFile(t, dir, "stat", "cpu  100 0 0 700 0 0 0 200 0 0\n")
	memPath := writeProcFile(t, dir, "meminfo", "MemTotal:   1000 kB\nMemAvailable: 500 kB\n")

	var s Sampler
	procStatPath, procMemInfoPath = statPath, memPath
	t.Cleanup(func() { procStatPath, procMemInfoPath = "/proc/stat", "/proc/meminfo" })

	if _, _, ok := s.collect(); ok {
		t.Fatalf("baseline collect must not report a reading")
	}
	time.Sleep(2 * time.Millisecond)
	// Advance: +100 busy (user), +600 idle, guest +300 (already inside user).
	// Excluding guest columns: dTotal=1000, dIdle=600 -> 40% busy. Summing
	// guest would give dTotal=1300 -> 53.8%, the drift the review flagged.
	if err := os.WriteFile(statPath, []byte("cpu  200 0 0 1300 0 0 0 500 0 0\n"), 0o644); err != nil {
		t.Fatalf("rewrite stat: %v", err)
	}
	load, _, ok := s.collect()
	if !ok {
		t.Fatalf("second collect must report a reading")
	}
	if load.CpuUtilPercent < 39.9 || load.CpuUtilPercent > 40.1 {
		t.Fatalf("cpu util = %v, want ~40 (guest time must not be double counted)", load.CpuUtilPercent)
	}
}
