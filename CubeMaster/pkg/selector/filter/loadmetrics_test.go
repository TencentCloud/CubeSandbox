// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

// rawCtx builds a selector context without the fresh-load injection
// filterCtx performs, so load-missing scenarios can be expressed.
func rawCtx(reqCpu, reqMem string, nodes node.NodeList) *selctx.SelectorCtx {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.SetNodes(nodes)
	ctx.ReqRes = &selctx.RequestResource{
		Cpu: resource.MustParse(reqCpu),
		Mem: resource.MustParse(reqMem),
	}
	return ctx
}

// TestMemFilterMissingLoadMetricsFailsClosed covers issue #1939: a node whose
// cubelet never delivered a physical-load reading must not be admitted on the
// placeholder zero values, unless the operator opted out.
func TestMemFilterMissingLoadMetricsFailsClosed(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})
	n := &node.Node{InsID: "n0", QuotaMem: 3000, MemMBTotal: 4000}
	// Mark explicitly "load group absent" so filterCtx does not inject.
	n.HasLoadMetrics = false
	n.LoadMetricUpdate = time.Now()

	got, err := NewMemFilter().Select(rawCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("missing load metrics must fail closed, kept = %d", got.Len())
	}
}

func TestMemFilterStaleLoadMetricsFailsClosed(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})
	n := &node.Node{InsID: "n0", QuotaMem: 3000, MemMBTotal: 4000, HasLoadMetrics: true}
	// 10 minutes is the default LoadMetricUpdateTimeout; go one past it.
	n.LoadMetricUpdate = time.Now().Add(-11 * time.Minute)

	got, err := NewMemFilter().Select(rawCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("stale load metrics must fail closed, kept = %d", got.Len())
	}
}

func TestMemFilterAllowMissingLoadMetricsOptOut(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{
		NodeMaxMemReservedInMB:  500,
		AllowMissingLoadMetrics: true,
	})
	n := &node.Node{InsID: "n0", QuotaMem: 3000, MemMBTotal: 4000}
	n.HasLoadMetrics = false
	n.LoadMetricUpdate = time.Now()

	got, err := NewMemFilter().Select(rawCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 {
		t.Fatalf("opt-out must keep the legacy pass-through, kept = %d", got.Len())
	}
}

func TestMemFilterFreshLoadKeepsPhysicalGuard(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxMemReservedInMB: 500})
	// Real load near the physical ceiling: 4000 - 3450 = 550 MiB free, the
	// 1GiB request plus the 500MiB reserve must still be rejected.
	n := &node.Node{InsID: "n0", QuotaMem: 8000, MemMBTotal: 4000, MemUsage: 3450, HasLoadMetrics: true}
	n.LoadMetricUpdate = time.Now()

	got, err := NewMemFilter().Select(rawCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("fresh load near the physical ceiling must be rejected, kept = %d", got.Len())
	}
}

func TestCpuFilterMissingLoadMetricsFailsClosed(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{})
	n := &node.Node{InsID: "n0", QuotaCpu: 4000}
	n.HasLoadMetrics = false
	n.LoadMetricUpdate = time.Now()

	got, err := NewCpuFilter().Select(rawCtx("2", "0", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("missing load metrics must fail closed, kept = %d", got.Len())
	}
}

func TestCpuFilterStaleLoadMetricsFailsClosed(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{})
	n := &node.Node{InsID: "n0", QuotaCpu: 4000, HasLoadMetrics: true}
	n.LoadMetricUpdate = time.Now().Add(-11 * time.Minute)

	got, err := NewCpuFilter().Select(rawCtx("2", "0", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("stale load metrics must fail closed, kept = %d", got.Len())
	}
}

func TestCpuFilterAllowMissingLoadMetricsOptOut(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{AllowMissingLoadMetrics: true})
	n := &node.Node{InsID: "n0", QuotaCpu: 4000}
	n.HasLoadMetrics = false
	n.LoadMetricUpdate = time.Now()

	got, err := NewCpuFilter().Select(rawCtx("2", "0", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 {
		t.Fatalf("opt-out must keep the legacy pass-through, kept = %d", got.Len())
	}
}

func TestCpuFilterFreshLoadRejectsHotNode(t *testing.T) {
	patchSchedulerConf(t, config.SchedulerConf{NodeMaxCpuUtil: 80})
	n := &node.Node{InsID: "n0", QuotaCpu: 4000, CpuUtil: 95, HasLoadMetrics: true}
	n.LoadMetricUpdate = time.Now()

	got, err := NewCpuFilter().Select(rawCtx("2", "0", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("a hot node with fresh load must be rejected, kept = %d", got.Len())
	}
}
