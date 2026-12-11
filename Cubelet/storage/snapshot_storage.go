// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"math"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/snapshotusage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// CollectSnapshotStorage never activates, mounts or exports an object. Other
// backends' logical volume geometry and remote sizes are not node allocation.
func CollectSnapshotStorage(ctx context.Context, backend string, entry *SnapshotCatalogEntry) *cubebox.SnapshotStorageUsage {
	out := &cubebox.SnapshotStorageUsage{AllocationSemantics: "unsupported", CollectedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if backend != cow.BackendXFS {
		out.Warnings = []string{"Per-replica allocated storage is not supported by this backend; logical volume and remote object sizes are not node disk usage"}
		return out
	}
	out.AllocationSemantics = "referenced"
	out.Warnings = []string{"Allocated bytes include shared CoW extents; they are not exclusive or reclaimable bytes and must not be summed across templates or replicas", "Only sealed rootfs, memory and metadata are measured; build artifacts, caches and filesystem overhead are excluded"}
	store, err := StoreFor(backend)
	if err != nil {
		out.Warnings = append(out.Warnings, "Rootfs and memory allocation unavailable: storage is not initialized")
	} else if xfs, ok := store.(*XfsCow); ok {
		measure := func(name, role string) *uint64 {
			if name == "" {
				out.Warnings = append(out.Warnings, role+" object is not recorded in the catalog")
				return nil
			}
			if ctx.Err() != nil {
				out.Warnings = append(out.Warnings, role+" collection canceled")
				return nil
			}
			info, err := xfs.engine.GetObjectInfo(name)
			if err != nil || info == nil {
				out.Warnings = append(out.Warnings, role+" object inspection failed")
				return nil
			}
			value, err := snapshotusage.File(ctx, info.DevicePath)
			if err != nil {
				out.Warnings = append(out.Warnings, role+" allocated blocks unavailable")
				return nil
			}
			return &value
		}
		out.RootfsAllocatedSizeBytes = measure(entry.RootfsVol, "Rootfs")
		out.MemoryAllocatedSizeBytes = measure(entry.MemoryVol, "Memory")
	} else {
		out.Warnings = append(out.Warnings, "Storage does not expose regular XFS backing files")
	}
	if value, err := snapshotusage.Files(ctx, entry.MetaDir); err == nil {
		out.MetadataAllocatedSizeBytes = &value
	} else {
		out.Warnings = append(out.Warnings, "Metadata allocated blocks unavailable")
	}
	// A partial subtotal would look like complete usage. Keep total unknown unless
	// all components were measured, and do not silently wrap large counters.
	if a, b, c := out.RootfsAllocatedSizeBytes, out.MemoryAllocatedSizeBytes, out.MetadataAllocatedSizeBytes; a != nil && b != nil && c != nil {
		if *a <= math.MaxUint64-*b && *a+*b <= math.MaxUint64-*c {
			total := *a + *b + *c
			out.TotalAllocatedSizeBytes = &total
		}
	}
	return out
}
