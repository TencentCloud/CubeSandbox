// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func TestCollectSnapshotStorageUnsupported(t *testing.T) {
	for _, backend := range []string{cow.BackendS3, cow.BackendJFS, cow.BackendCubestor, "future"} {
		out := CollectSnapshotStorage(context.Background(), backend, &SnapshotCatalogEntry{RootfsSizeBytes: 1 << 40})
		require.Nil(t, out.RootfsAllocatedSizeBytes)
		require.Nil(t, out.MemoryAllocatedSizeBytes)
		require.Nil(t, out.MetadataAllocatedSizeBytes)
		require.Nil(t, out.TotalAllocatedSizeBytes)
		require.Equal(t, "unsupported", out.AllocationSemantics)
		require.NotEmpty(t, out.Warnings)
		require.NotEmpty(t, out.CollectedAt)
	}
}

func TestCollectSnapshotStorageXFS(t *testing.T) {
	dir := t.TempDir()
	meta := filepath.Join(dir, "metadata")
	require.NoError(t, os.Mkdir(meta, 0755))
	rootfs, memory := filepath.Join(dir, "rootfs"), filepath.Join(dir, "memory")
	require.NoError(t, os.WriteFile(rootfs, []byte("rootfs"), 0600))
	require.NoError(t, os.WriteFile(memory, []byte("memory"), 0600))
	engine := &fakeCowEngine{volumeInfos: map[string]*cubecow.Volume{"rootfs": {DevicePath: rootfs, SizeBytes: 1 << 40}, "memory": {DevicePath: memory, SizeBytes: 1 << 30}}}
	old := localStorage
	t.Cleanup(func() { localStorage = old })
	localStorage = &local{config: &Config{StorageBackend: StorageBackendCow}, cowManager: &XfsCow{engine: engine}}
	entry := &SnapshotCatalogEntry{RootfsVol: "rootfs", MemoryVol: "memory", MetaDir: meta, RootfsSizeBytes: 1 << 40}
	out := CollectSnapshotStorage(context.Background(), cow.BackendXFS, entry)
	require.NotNil(t, out.TotalAllocatedSizeBytes)
	require.Less(t, *out.RootfsAllocatedSizeBytes, uint64(1<<40))
	require.Equal(t, *out.RootfsAllocatedSizeBytes+*out.MemoryAllocatedSizeBytes+*out.MetadataAllocatedSizeBytes, *out.TotalAllocatedSizeBytes)
	require.Equal(t, "referenced", out.AllocationSemantics)
	require.Contains(t, out.Warnings[0], "shared CoW")
	require.NoError(t, os.Remove(memory))
	out = CollectSnapshotStorage(context.Background(), cow.BackendXFS, entry)
	require.Nil(t, out.MemoryAllocatedSizeBytes)
	require.Nil(t, out.TotalAllocatedSizeBytes)
	require.NotNil(t, out.RootfsAllocatedSizeBytes)
}
