// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestBuildContainerLinuxResources(t *testing.T) {
	got, err := buildContainerLinuxResources(&cubebox.Resource{
		Cpu: "4000m",
		Mem: "2048Mi",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil || got.CPU == nil || got.CPU.Quota == nil || *got.CPU.Quota != 400000 {
		t.Fatalf("unexpected cpu resources: %+v", got)
	}
	if got.Memory == nil || got.Memory.Limit == nil || *got.Memory.Limit != 2048*1024*1024 {
		t.Fatalf("unexpected memory resources: %+v", got)
	}
}

func TestCanUseIncrementalMemoryBase(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "base-mem")
	if err := os.WriteFile(tmp, make([]byte, 4096), 0600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	base := &storage.CowSnapshotObject{DevPath: tmp}
	if canUseIncrementalMemoryBase(base, 8192) {
		t.Fatalf("expected smaller base file to be rejected for incremental snapshot")
	}
	if base.SizeBytes != 4096 {
		t.Fatalf("expected SizeBytes to be populated via stat, got %d", base.SizeBytes)
	}
	if !canUseIncrementalMemoryBase(&storage.CowSnapshotObject{DevPath: tmp}, 4096) {
		t.Fatalf("expected matching base file size to be accepted for incremental snapshot")
	}
	if !canUseIncrementalMemoryBase(&storage.CowSnapshotObject{SizeBytes: 8192}, 4096) {
		t.Fatalf("expected aligned larger base size to be accepted for incremental snapshot")
	}
	if canUseIncrementalMemoryBase(&storage.CowSnapshotObject{SizeBytes: 1024}, 2048) {
		t.Fatalf("expected smaller SizeBytes to be rejected")
	}
}

func TestNeedsSyncCgroupUpdate(t *testing.T) {
	if needsSyncCgroupUpdate(nil) {
		t.Fatalf("expected nil annotations to return false")
	}
	if needsSyncCgroupUpdate(map[string]string{
		constants.MasterAnnotationVMMaxCPU:      "8",
		constants.MasterAnnotationVMMaxMemoryMB: "4096",
	}) {
		t.Fatalf("expected unresized template max limits alone to return false")
	}
	if !needsSyncCgroupUpdate(map[string]string{constants.MasterAnnotationVMSnapshotCPU: "2"}) {
		t.Fatalf("expected snapshot_cpu annotation to return true")
	}
	if !needsSyncCgroupUpdate(map[string]string{constants.MasterAnnotationVMSnapshotMemoryMB: "1024"}) {
		t.Fatalf("expected snapshot_memory_mb annotation to return true")
	}
}

func TestStripRestartVMSnapshotAnnotations(t *testing.T) {
	req := &cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.MasterAnnotationVMMaxCPU:           "8",
			constants.MasterAnnotationVMMaxMemoryMB:      "4096",
			constants.MasterAnnotationVMSnapshotCPU:      "2",
			constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
		},
	}
	stripRestartVMSnapshotAnnotations(req)
	if _, ok := req.Annotations[constants.MasterAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("expected snapshot_cpu to be cleared on restart")
	}
	if _, ok := req.Annotations[constants.MasterAnnotationVMSnapshotMemoryMB]; ok {
		t.Fatalf("expected snapshot_memory_mb to be cleared on restart")
	}
	if req.Annotations[constants.MasterAnnotationVMMaxCPU] != "8" ||
		req.Annotations[constants.MasterAnnotationVMMaxMemoryMB] != "4096" {
		t.Fatalf("expected max hotplug limits to be preserved: %+v", req.Annotations)
	}
}
