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

	err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "4", Mem: "2048Mi"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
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

	if err := applySandboxResourceOverride(tpl, &merged, &types.Resource{Cpu: "2000m", Mem: "1024Mi"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := merged.Annotations[constants.CubeAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("expected no snapshot override annotation on no-op")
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
