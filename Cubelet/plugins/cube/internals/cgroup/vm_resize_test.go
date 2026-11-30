// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cgroup

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

func TestApplyVMResizeAnnotations(t *testing.T) {
	res := CubeVMMResource{
		CPU:        4,
		Memory:     2048,
		SnapMemory: 2048,
	}
	applyVMResizeAnnotations(&res, map[string]string{
		constants.MasterAnnotationVMMaxCPU:           "8",
		constants.MasterAnnotationVMMaxMemoryMB:      "4096",
		constants.MasterAnnotationVMSnapshotCPU:      "2",
		constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
	})

	if res.MaxCPU != 8 || res.MaxMemory != 4096 {
		t.Fatalf("unexpected max limits: %+v", res)
	}
	if res.SnapCPU != 2 || res.SnapMemory != 1024 {
		t.Fatalf("unexpected snapshot boot spec: %+v", res)
	}
}

func TestApplyVMResizeAnnotations_IgnoresInvalid(t *testing.T) {
	res := CubeVMMResource{CPU: 2, Memory: 1024, SnapMemory: 1024}
	applyVMResizeAnnotations(&res, map[string]string{
		constants.MasterAnnotationVMMaxCPU:           "-1",
		constants.MasterAnnotationVMMaxMemoryMB:      "abc",
		constants.MasterAnnotationVMSnapshotCPU:      "0",
		constants.MasterAnnotationVMSnapshotMemoryMB: "",
	})
	if res.MaxCPU != 0 || res.MaxMemory != 0 || res.SnapCPU != 0 || res.SnapMemory != 1024 {
		t.Fatalf("invalid annotations should be ignored: %+v", res)
	}
}

func TestValidateVMResizeArch(t *testing.T) {
	base := CubeVMMResource{CPU: 2, Memory: 1024, SnapMemory: 1024}
	withMax := CubeVMMResource{CPU: 2, Memory: 1024, SnapMemory: 1024, MaxCPU: 8, MaxMemory: 4096}
	withResize := CubeVMMResource{CPU: 4, Memory: 2048, SnapCPU: 2, SnapMemory: 1024, MaxCPU: 8, MaxMemory: 4096}
	withMemResizeOnly := CubeVMMResource{CPU: 2, Memory: 2048, SnapCPU: 2, SnapMemory: 1024}

	if err := validateVMResizeArch(withMax, "amd64"); err != nil {
		t.Fatalf("amd64 should allow hotplug max limits: %v", err)
	}
	if err := validateVMResizeArch(withResize, "amd64"); err != nil {
		t.Fatalf("amd64 should allow resize: %v", err)
	}
	if err := validateVMResizeArch(base, "arm64"); err != nil {
		t.Fatalf("arm64 should allow standard VM without hotplug limits: %v", err)
	}
	if err := validateVMResizeArch(withMax, "arm64"); err == nil {
		t.Fatalf("arm64 should reject hotplug max limits")
	}
	if err := validateVMResizeArch(withResize, "arm64"); err == nil {
		t.Fatalf("arm64 should reject post-restore resize")
	}
	if err := validateVMResizeArch(withMemResizeOnly, "arm64"); err == nil {
		t.Fatalf("arm64 should reject memory-only post-restore resize")
	}
}
