// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"slices"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagespb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func TestBindLaunchAncestorOnceDoesNotOverwrite(t *testing.T) {
	cb := &CubeBox{}
	cb.BindLaunchAncestorOnce("snap-customer")
	cb.BindLaunchAncestorOnce("tpl-later")
	if got := cb.LaunchAncestorID(); got != "snap-customer" {
		t.Fatalf("ancestor = %q, want snap-customer", got)
	}
}

func TestClearRuntimeLineageKeepsAncestor(t *testing.T) {
	cb := &CubeBox{}
	cb.BindRuntimeBase("snap-runtime")
	cb.BindRestoreBase("snap-restore")
	cb.BindLaunchAncestorOnce("tpl-T")
	cb.ClearRuntimeLineage()
	if cb.RuntimeBaseID() != "" || cb.RestoreBaseID() != "" {
		t.Fatalf("runtime bases = %q %q, want empty", cb.RuntimeBaseID(), cb.RestoreBaseID())
	}
	if got := cb.LaunchAncestorID(); got != "tpl-T" {
		t.Fatalf("ancestor = %q, want tpl-T", got)
	}
	if cb.MemoryLineage == nil {
		t.Fatal("cleared lineage must stay non-nil so it remains authoritative")
	}
}

// An empty lineage and a nil lineage both mean "no base": annotations must
// never be consulted, so a restarted sandbox cannot inherit pre-restart memory.
func TestLineageIgnoresCreateAnnotations(t *testing.T) {
	for _, lineage := range []*MemoryLineage{nil, {}} {
		cb := &CubeBox{MemoryLineage: lineage}
		cb.AddAnnotations(map[string]string{
			"cube.master.runtime.snapshot.id":     "snap-old",
			"cube.master.appsnapshot.template.id": "tpl-T",
		})
		if got := cb.RuntimeBaseID(); got != "" {
			t.Fatalf("runtime = %q, want empty", got)
		}
		if got := cb.RestoreBaseID(); got != "" {
			t.Fatalf("restore = %q, want empty", got)
		}
		if got := cb.LaunchAncestorID(); got != "" {
			t.Fatalf("ancestor = %q, want empty", got)
		}
	}
}

func TestMemoryLineageDeepCopyIsDetached(t *testing.T) {
	cb := &CubeBox{}
	cb.BindRuntimeBase("snap-1")
	copied := cb.DeepCopy()
	copied.BindRuntimeBase("snap-2")
	if got := cb.RuntimeBaseID(); got != "snap-1" {
		t.Fatalf("original runtime base = %q, want snap-1", got)
	}
}

func TestNilAndEmptyLineageResolveEmpty(t *testing.T) {
	var nilBox *CubeBox
	if nilBox.RuntimeBaseID() != "" || nilBox.RestoreBaseID() != "" || nilBox.LaunchAncestorID() != "" {
		t.Fatal("nil cubebox must resolve no bases")
	}
	empty := &CubeBox{MemoryLineage: &MemoryLineage{}}
	if empty.RuntimeBaseID() != "" || empty.RestoreBaseID() != "" || empty.LaunchAncestorID() != "" {
		t.Fatal("empty lineage must resolve no bases")
	}
}

func TestRecoveryMemorySourcesNormalizesAndDeduplicates(t *testing.T) {
	cb := &CubeBox{
		MemoryLineage: &MemoryLineage{
			RollbackGuards: []string{" snap-a ", "", "snap-b", "snap-a", "   "},
			Restore:        &MemoryBase{SnapshotID: " snap-b "},
		},
	}
	got := cb.RecoveryMemorySources()
	want := []string{"snap-a", "snap-b"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("RecoveryMemorySources() = %v, want %v", got, want)
	}
	// Original persisted slice must not be mutated.
	if len(cb.MemoryLineage.RollbackGuards) != 5 || cb.MemoryLineage.RollbackGuards[0] != " snap-a " {
		t.Fatalf("original RollbackGuards mutated: %v", cb.MemoryLineage.RollbackGuards)
	}

	cb.MemoryLineage.Restore = &MemoryBase{SnapshotID: " snap-c "}
	got = cb.RecoveryMemorySources()
	want = []string{"snap-a", "snap-b", "snap-c"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("RecoveryMemorySources() = %v, want %v", got, want)
	}
}

func TestRecoverySharedImageVolumes(t *testing.T) {
	var nilBox *CubeBox
	if got := nilBox.RecoverySharedImageVolumes(); len(got) != 0 {
		t.Fatalf("nil CubeBox returned %v, want empty", got)
	}

	cb := &CubeBox{
		Metadata: Metadata{
			Config: &cubeboxpb.ContainerConfig{
				Image: &imagespb.ImageSpec{
					StorageMedia: imagespb.ImageStorageMediaType_ext4.String(),
					Annotations: map[string]string{
						constants.MasterAnnotationRootfsImageVolume: " img-rfs-b ",
					},
				},
			},
		},
	}
	cb.AddContainer(&Container{
		Metadata: Metadata{
			ID: "c1",
			Config: &cubeboxpb.ContainerConfig{
				Image: &imagespb.ImageSpec{
					StorageMedia: imagespb.ImageStorageMediaType_ext4.String(),
					Annotations: map[string]string{
						constants.MasterAnnotationRootfsImageVolume: "img-rfs-a",
					},
				},
			},
		},
	})
	cb.AddContainer(&Container{
		Metadata: Metadata{
			ID: "c2",
			Config: &cubeboxpb.ContainerConfig{
				Image: &imagespb.ImageSpec{
					StorageMedia: imagespb.ImageStorageMediaType_ext4.String(),
					Annotations: map[string]string{
						constants.MasterAnnotationRootfsImageVolume: "img-rfs-a",
					},
				},
			},
		},
	})
	// Non-ext4 image with annotation must be ignored.
	cb.AddContainer(&Container{
		Metadata: Metadata{
			ID: "c3",
			Config: &cubeboxpb.ContainerConfig{
				Image: &imagespb.ImageSpec{
					StorageMedia: imagespb.ImageStorageMediaType_docker.String(),
					Annotations: map[string]string{
						constants.MasterAnnotationRootfsImageVolume: "img-rfs-ignored",
					},
				},
			},
		},
	})

	got := cb.RecoverySharedImageVolumes()
	want := []string{"img-rfs-a", "img-rfs-b"}
	if !slices.Equal(got, want) {
		t.Fatalf("RecoverySharedImageVolumes() = %v, want %v", got, want)
	}
}
