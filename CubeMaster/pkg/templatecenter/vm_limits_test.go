// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestValidateTemplateMaxResources(t *testing.T) {
	tests := []struct {
		name    string
		req     *types.CreateTemplateFromImageReq
		wantErr bool
	}{
		{
			name: "no max limits set",
			req:  &types.CreateTemplateFromImageReq{},
		},
		{
			name: "valid max cpu and 128Mi-aligned max memory",
			req: &types.CreateTemplateFromImageReq{
				MaxCPU:    "8000m",
				MaxMemory: "4096Mi",
				ContainerOverrides: &types.ContainerOverrides{
					Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
				},
			},
		},
		{
			name: "max cpu below template cpu",
			req: &types.CreateTemplateFromImageReq{
				MaxCPU: "1000m",
				ContainerOverrides: &types.ContainerOverrides{
					Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
				},
			},
			wantErr: true,
		},
		{
			name: "fractional max cpu rejected",
			req: &types.CreateTemplateFromImageReq{
				MaxCPU: "2500m",
				ContainerOverrides: &types.ContainerOverrides{
					Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
				},
			},
			wantErr: true,
		},
		{
			name: "max memory delta not 128Mi aligned",
			req: &types.CreateTemplateFromImageReq{
				MaxMemory: "1100Mi",
				ContainerOverrides: &types.ContainerOverrides{
					Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
				},
			},
			wantErr: true,
		},
		{
			name: "max memory below template memory",
			req: &types.CreateTemplateFromImageReq{
				MaxMemory: "512Mi",
				ContainerOverrides: &types.ContainerOverrides{
					Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTemplateMaxResources(tc.req)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateTemplateMaxResources() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestApplyTemplateMaxResourceAnnotations(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{
		MaxCPU:    "8",
		MaxMemory: "4Gi",
		ContainerOverrides: &types.ContainerOverrides{
			Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
		},
	}
	annotations := map[string]string{}
	if err := applyTemplateMaxResourceAnnotations(req, annotations); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if annotations[constants.CubeAnnotationVMMaxCPU] != "8" {
		t.Fatalf("got max_cpu=%q, want 8", annotations[constants.CubeAnnotationVMMaxCPU])
	}
	if annotations[constants.CubeAnnotationVMMaxMemoryMB] != "4096" {
		t.Fatalf("got max_memory_mb=%q, want 4096", annotations[constants.CubeAnnotationVMMaxMemoryMB])
	}
}

func TestApplyTemplateMaxResourceAnnotations_FractionalBootCPUWithMax1000m(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{
		MaxCPU: "1000m",
		ContainerOverrides: &types.ContainerOverrides{
			Resources: &types.Resource{Cpu: "500m", Mem: "1024Mi"},
		},
	}
	annotations := map[string]string{}
	if err := applyTemplateMaxResourceAnnotations(req, annotations); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if annotations[constants.CubeAnnotationVMMaxCPU] != "1" {
		t.Fatalf("expected max_cpu=1 persisted for 500m->1000m template, got %v", annotations)
	}

	// Whole-vCPU template with max_cpu equal to boot cpu remains a no-op.
	sameReq := &types.CreateTemplateFromImageReq{
		MaxCPU: "2000m",
		ContainerOverrides: &types.ContainerOverrides{
			Resources: &types.Resource{Cpu: "2000m", Mem: "1024Mi"},
		},
	}
	sameAnn := map[string]string{}
	if err := applyTemplateMaxResourceAnnotations(sameReq, sameAnn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := sameAnn[constants.CubeAnnotationVMMaxCPU]; ok {
		t.Fatalf("expected equal whole-vCPU max_cpu to be omitted, got %v", sameAnn)
	}
}
