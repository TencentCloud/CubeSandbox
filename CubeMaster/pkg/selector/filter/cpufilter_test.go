// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func TestCpuFilterQuotaBoundary(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxCpuUtil: 80})
	cases := []struct {
		name     string
		usage    int64
		wantKeep bool
	}{
		{name: "free above request", usage: 1000, wantKeep: true},
		{name: "free equals request", usage: 2000, wantKeep: true},
		{name: "free one below request", usage: 2001, wantKeep: false},
		{name: "no free quota", usage: 3000, wantKeep: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &node.Node{InsID: "n0", QuotaCpu: 3000, QuotaCpuUsage: tc.usage, CpuUtil: 10}
			got, err := NewCpuFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
			if err != nil {
				t.Fatalf("Select returned error: %v", err)
			}
			if kept := got.Len() == 1; kept != tc.wantKeep {
				t.Fatalf("kept = %v, want %v", kept, tc.wantKeep)
			}
		})
	}
}

func TestCpuFilterIgnoreRedisAllocation(t *testing.T) {
	ignore := true
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxCpuUtil: 80, IgnoreRedisAllocation: &ignore})

	n := &node.Node{InsID: "n0", QuotaCpu: 3000, QuotaCpuUsage: 3000, CpuUtil: 10}
	got, err := NewCpuFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 {
		t.Fatalf("ignored allocation should keep node, got %v", got.String())
	}
}

func TestCpuFilterRejectsHighUtilization(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxCpuUtil: 80})

	for _, tc := range []struct {
		pct  float64
		want int
	}{
		{79.9, 1}, {80, 0}, {96.25, 0}, {0, 1},
	} {
		n := &node.Node{InsID: "n0", QuotaCpu: 3000, CpuUtil: tc.pct}
		got, err := NewCpuFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
		if err != nil {
			t.Fatal(err)
		}
		if got.Len() != tc.want {
			t.Fatalf("CPU %v%%: got %d candidates, want %d", tc.pct, got.Len(), tc.want)
		}
	}
}

func TestCpuFilterMissingRequest(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxCpuUtil: 80})

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.SetNodes(node.NodeList{{InsID: "n0"}})
	if _, err := NewCpuFilter().Select(ctx); err == nil {
		t.Fatal("expected error for missing cpu request")
	}
}

func TestCpuFilterMissingSchedulerConf(t *testing.T) {
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{}
	})
	defer patches.Reset()

	if _, err := NewCpuFilter().Select(filterCtx("1", "1Gi", node.NodeList{{InsID: "n0"}})); err == nil {
		t.Fatal("expected error for missing scheduler config")
	}
}

func TestHostSampleAdmission(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxCpuUtil: 80, MetricUpdateTimeout: time.Hour, HostMetricUpdateTimeout: time.Minute, NodeMaxMemReservedInMB: 1024})
	now := time.Now()
	stale := now.Add(-2 * time.Minute)
	var missing time.Time
	for _, tc := range []struct {
		name             string
		required         bool
		cpu, mem         time.Time
		used             int64
		wantCPU, wantMem int
	}{
		{"legacy", false, missing, missing, 0, 1, 1},
		{"no samples", true, missing, missing, 0, 0, 0},
		{"future cpu", true, now.Add(time.Hour), now, 0, 0, 1},
		{"future memory", true, now, now.Add(time.Hour), 0, 1, 0},
		{"cpu stale", true, stale, now, 0, 0, 1},
		{"memory stale", true, now, stale, 0, 1, 0},
		{"exact physical fit", true, now, now, 6144, 1, 1},
		{"overcommit cannot cover physical shortfall", true, now, now, 6145, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &node.Node{InsID: "host", QuotaCpu: 4000, QuotaMem: 16384, MemMBTotal: 8192, HostMetrics: tc.required, CpuUtilUpdate: tc.cpu, MemUsageUpdate: tc.mem, MemUsage: tc.used}
			cpu, err := NewCpuFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
			if err != nil || cpu.Len() != tc.wantCPU {
				t.Fatalf("cpu=%v err=%v", cpu, err)
			}
			mem, err := NewMemFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
			if err != nil || mem.Len() != tc.wantMem {
				t.Fatalf("mem=%v err=%v", mem, err)
			}
		})
	}
}
