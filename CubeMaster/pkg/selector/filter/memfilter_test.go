// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func TestMemFilterQuotaBoundary(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})
	// Request is 1GiB = 1024MiB; quota free is 3000 - usage.
	cases := []struct {
		name     string
		usage    int64
		wantKeep bool
	}{
		{name: "free above request", usage: 1000, wantKeep: true},
		{name: "free equals request", usage: 1976, wantKeep: true},
		{name: "free one below request", usage: 1977, wantKeep: false},
		{name: "no free quota", usage: 3000, wantKeep: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &node.Node{InsID: "n0", QuotaMem: 3000, QuotaMemUsage: tc.usage, MemMBTotal: 4000}
			got, err := NewMemFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
			if err != nil {
				t.Fatalf("Select returned error: %v", err)
			}
			if kept := got.Len() == 1; kept != tc.wantKeep {
				t.Fatalf("kept = %v, want %v", kept, tc.wantKeep)
			}
		})
	}
}

func TestMemFilterPhysicalMemoryBoundary(t *testing.T) {
	// 1GiB request plus the 500MiB node reserve; loadMemFree is 4000 - usage.
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})
	cases := []struct {
		name     string
		usage    int64
		wantKeep bool
	}{
		{name: "free above request plus reserve", usage: 2000, wantKeep: true},
		{name: "free equals request plus reserve", usage: 2476, wantKeep: true},
		{name: "free one below request plus reserve", usage: 2477, wantKeep: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &node.Node{InsID: "n0", QuotaMem: 8000, MemMBTotal: 4000, MemUsage: tc.usage}
			got, err := NewMemFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
			if err != nil {
				t.Fatalf("Select returned error: %v", err)
			}
			if kept := got.Len() == 1; kept != tc.wantKeep {
				t.Fatalf("kept = %v, want %v", kept, tc.wantKeep)
			}
		})
	}
}

func TestMemFilterNonMiBAlignedRequest(t *testing.T) {
	// 500M is 476.84MiB; matching Cubelet admission's ceiling makes it 477MiB.
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})

	quotaCases := []struct {
		name     string
		usage    int64
		wantKeep bool
	}{
		{name: "free equals ceiled request", usage: 2523, wantKeep: true},
		{name: "free one below ceiled request", usage: 2524, wantKeep: false},
	}
	for _, tc := range quotaCases {
		t.Run("quota/"+tc.name, func(t *testing.T) {
			n := &node.Node{InsID: "n0", QuotaMem: 3000, QuotaMemUsage: tc.usage, MemMBTotal: 4000}
			assertMemFilterKeeps(t, n, tc.wantKeep)
		})
	}

	// Physical headroom: 477MiB request plus the 500MiB node reserve.
	physicalCases := []struct {
		name     string
		usage    int64
		wantKeep bool
	}{
		{name: "free equals request plus reserve", usage: 3023, wantKeep: true},
		{name: "free one below request plus reserve", usage: 3024, wantKeep: false},
	}
	for _, tc := range physicalCases {
		t.Run("physical/"+tc.name, func(t *testing.T) {
			n := &node.Node{InsID: "n0", QuotaMem: 8000, MemMBTotal: 4000, MemUsage: tc.usage}
			assertMemFilterKeeps(t, n, tc.wantKeep)
		})
	}
}

func assertMemFilterKeeps(t *testing.T, n *node.Node, want bool) {
	t.Helper()
	got, err := NewMemFilter().Select(filterCtx("1", "500M", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if kept := got.Len() == 1; kept != want {
		t.Fatalf("kept = %v, want %v", kept, want)
	}
}

func TestMemFilterIgnoreRedisAllocation(t *testing.T) {
	ignore := true
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500, IgnoreRedisAllocation: &ignore})

	n := &node.Node{InsID: "n0", QuotaMem: 8000, QuotaMemUsage: 8000, MemMBTotal: 4000}
	got, err := NewMemFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 {
		t.Fatalf("ignored allocation should keep node, got %v", got.String())
	}
}

func TestMemFilterMissingRequest(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.SetNodes(node.NodeList{{InsID: "n0"}})
	if _, err := NewMemFilter().Select(ctx); err == nil {
		t.Fatal("expected error for missing mem request")
	}
}

func TestMemFilterMissingSchedulerConf(t *testing.T) {
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{}
	})
	defer patches.Reset()

	if _, err := NewMemFilter().Select(filterCtx("1", "1Gi", node.NodeList{{InsID: "n0"}})); err == nil {
		t.Fatal("expected error for missing scheduler config")
	}
}
