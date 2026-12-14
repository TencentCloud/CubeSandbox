// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func patchSchedulerConf(t *testing.T, conf config.SchedulerConf) {
	t.Helper()
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Scheduler: &config.WrapperSchedulerConf{SchedulerConf: conf}}
	})
	t.Cleanup(patches.Reset)
}

func filterCtx(reqCpu, reqMem string, nodes node.NodeList) *selctx.SelectorCtx {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.SetNodes(nodes)
	ctx.ReqRes = &selctx.RequestResource{
		Cpu: resource.MustParse(reqCpu),
		Mem: resource.MustParse(reqMem),
	}
	return ctx
}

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

	n := &node.Node{InsID: "n0", QuotaCpu: 3000, QuotaCpuUsage: 0, CpuUtil: 80}
	got, err := NewCpuFilter().Select(filterCtx("1", "1Gi", node.NodeList{n}))
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 0 {
		t.Fatalf("node at NodeMaxCpuUtil should be rejected, got %v", got.String())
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
