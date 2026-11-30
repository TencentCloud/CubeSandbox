// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func sampleTemplateReq() *types.CreateCubeSandboxReq {
	return &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationVMMaxCPU:      "8",
			constants.CubeAnnotationVMMaxMemoryMB: "4096",
		},
		Containers: []*types.Container{
			{
				Name: "main",
				Resources: &types.Resource{
					Cpu: "2000m",
					Mem: "1024Mi",
					Limit: &types.RequestLimit{
						Cpu: "2000m",
						Mem: "1024Mi",
					},
				},
			},
		},
	}
}

func TestApplySandboxResourceOverride_SuccessAndImmutability(t *testing.T) {
	tpl := sampleTemplateReq()
	merged := *tpl
	merged.Resources = &types.Resource{Cpu: "4", Mem: "2048Mi"}

	err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "4", Mem: "2048Mi"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if merged.Resources != nil {
		t.Fatalf("expected top-level Resources to be cleared after apply, got %+v", merged.Resources)
	}

	gotRes := merged.Containers[0].Resources
	if gotRes.Cpu != "4000m" || gotRes.Mem != "2048Mi" {
		t.Fatalf("got resources cpu=%q mem=%q, want 4000m/2048Mi", gotRes.Cpu, gotRes.Mem)
	}
	if gotRes.Limit.Cpu != "4000m" || gotRes.Limit.Mem != "2048Mi" {
		t.Fatalf("got limit cpu=%q mem=%q, want 4000m/2048Mi", gotRes.Limit.Cpu, gotRes.Limit.Mem)
	}
	if merged.Annotations[constants.CubeAnnotationVMSnapshotCPU] != "2" {
		t.Fatalf("got snapshot_cpu=%q, want 2", merged.Annotations[constants.CubeAnnotationVMSnapshotCPU])
	}
	if merged.Annotations[constants.CubeAnnotationVMSnapshotMemoryMB] != "1024" {
		t.Fatalf("got snapshot_memory_mb=%q, want 1024", merged.Annotations[constants.CubeAnnotationVMSnapshotMemoryMB])
	}

	// Ensure cached templateReq was not mutated.
	if tpl.Containers[0].Resources.Cpu != "2000m" || tpl.Containers[0].Resources.Mem != "1024Mi" {
		t.Fatalf("template resources mutated: %+v", tpl.Containers[0].Resources)
	}
	if _, ok := tpl.Annotations[constants.CubeAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("template annotations mutated: %+v", tpl.Annotations)
	}
}

func TestApplySandboxResourceOverride_NoOpWhenEqualOrNil(t *testing.T) {
	tpl := sampleTemplateReq()
	merged := *tpl
	merged.Resources = &types.Resource{Cpu: "2000m", Mem: "1024Mi"}

	if err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "2000m", Mem: "1024Mi"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if merged.Resources != nil {
		t.Fatalf("expected top-level Resources to be cleared on no-op, got %+v", merged.Resources)
	}
	if _, ok := merged.Annotations[constants.CubeAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("expected no snapshot override annotation on no-op")
	}
}

func TestRequestedSandboxResources_IgnoresContainerResources(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{
			{Resources: &types.Resource{Cpu: "4000m", Mem: "2048Mi"}},
		},
	}
	if got := requestedSandboxResources(req); got != nil {
		t.Fatalf("expected nil when top-level Resources is unset, got %+v", got)
	}
	req.Resources = &types.Resource{Cpu: " 4000m ", Mem: " 2048Mi "}
	got := requestedSandboxResources(req)
	if got == nil || got.Cpu != "4000m" || got.Mem != "2048Mi" {
		t.Fatalf("expected trimmed top-level Resources, got %+v", got)
	}
}

func TestApplySandboxResourceOverride_FractionalBootCPUEchoIsNoOp(t *testing.T) {
	tpl := sampleTemplateReq()
	delete(tpl.Annotations, constants.CubeAnnotationVMMaxCPU)
	tpl.Containers[0].Resources.Cpu = "500m"
	tpl.Containers[0].Resources.Limit.Cpu = "500m"

	// Echoing the template's fractional boot CPU alone must succeed as a no-op.
	merged := *tpl
	merged.Resources = &types.Resource{Cpu: "500m"}
	if err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "500m"}); err != nil {
		t.Fatalf("expected echoing fractional boot cpu to be a no-op, got: %v", err)
	}
	if merged.Resources != nil {
		t.Fatalf("expected top-level Resources cleared on fractional no-op")
	}
	if _, ok := merged.Annotations[constants.CubeAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("expected no snapshot override annotation on fractional cpu no-op")
	}

	// Echoing fractional boot CPU alongside memory growth keeps container CPU at 500m.
	mergedMem := *tpl
	if err := applySandboxResourceOverride(tpl, &mergedMem, &types.Resource{Cpu: "500m", Mem: "2048Mi"}); err != nil {
		t.Fatalf("expected fractional cpu echo + memory growth to succeed, got: %v", err)
	}
	if mergedMem.Containers[0].Resources.Cpu != "500m" || mergedMem.Containers[0].Resources.Mem != "2048Mi" {
		t.Fatalf("expected cpu=500m mem=2048Mi, got %+v", mergedMem.Containers[0].Resources)
	}
}

func TestApplySandboxResourceOverride_FractionalBootCPURaisesContainerQuotaWithoutVMHotplug(t *testing.T) {
	tpl := sampleTemplateReq()
	tpl.Containers[0].Resources.Cpu = "500m"
	tpl.Containers[0].Resources.Limit.Cpu = "500m"
	merged := *tpl

	if err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "1000m"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if merged.Containers[0].Resources.Cpu != "1000m" || merged.Containers[0].Resources.Limit.Cpu != "1000m" {
		t.Fatalf("expected container cpu updated to 1000m, got %+v", merged.Containers[0].Resources)
	}
	// Snapshot boot vCPU matches desired vCPU (1 == 1), so Cubelet syncs cgroup
	// limits without triggering VM hotplug in CubeShim.
	if merged.Annotations[constants.CubeAnnotationVMSnapshotCPU] != "1" ||
		merged.Annotations[constants.CubeAnnotationVMSnapshotMemoryMB] != "1024" {
		t.Fatalf("expected snapshot boot annotations (1/1024) for sync cgroup update, got %v", merged.Annotations)
	}
}

func TestApplySandboxResourceOverride_FractionalBootCPUWithoutMaxCPURejectsIncrease(t *testing.T) {
	tpl := sampleTemplateReq()
	delete(tpl.Annotations, constants.CubeAnnotationVMMaxCPU)
	tpl.Containers[0].Resources.Cpu = "500m"
	tpl.Containers[0].Resources.Limit.Cpu = "500m"
	merged := *tpl

	if err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "1000m"}); err == nil {
		t.Fatalf("expected error when raising fractional boot cpu without max_cpu annotation")
	}
}

func TestApplySandboxResourceOverride_FractionalBootCPUWithMax1000mAllows1000mAndRejects2000m(t *testing.T) {
	tpl := sampleTemplateReq()
	tpl.Annotations[constants.CubeAnnotationVMMaxCPU] = "1"
	tpl.Containers[0].Resources.Cpu = "500m"
	tpl.Containers[0].Resources.Limit.Cpu = "500m"

	merged := *tpl
	if err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "1000m"}); err != nil {
		t.Fatalf("unexpected error for 500m->1000m with max_cpu=1: %v", err)
	}
	if merged.Containers[0].Resources.Cpu != "1000m" {
		t.Fatalf("expected container cpu 1000m, got %q", merged.Containers[0].Resources.Cpu)
	}
	if merged.Annotations[constants.CubeAnnotationVMSnapshotCPU] != "1" {
		t.Fatalf("expected snapshot_cpu=1 for sync cgroup update, got %v", merged.Annotations)
	}

	merged2 := *tpl
	if err := applySandboxResourceOverride(tpl, &merged2, &types.Resource{Cpu: "2000m"}); err == nil {
		t.Fatalf("expected error when requesting 2000m above max_cpu=1")
	}
}

func TestApplySandboxResourceOverride_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		req  *types.Resource
	}{
		{name: "cpu exceeds max", req: &types.Resource{Cpu: "9"}},
		{name: "cpu below boot", req: &types.Resource{Cpu: "1"}},
		{name: "fractional cpu", req: &types.Resource{Cpu: "2500m"}},
		{name: "memory exceeds max", req: &types.Resource{Mem: "8192Mi"}},
		{name: "memory below boot", req: &types.Resource{Mem: "512Mi"}},
		{name: "memory not 128Mi aligned", req: &types.Resource{Mem: "1100Mi"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tpl := sampleTemplateReq()
			merged := *tpl
			if err := applySandboxResourceOverride(tpl, &merged, tc.req); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
