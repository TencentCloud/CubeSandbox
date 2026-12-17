// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"testing"

	"github.com/containerd/plugin"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func pauseResumeCreateContext(sandboxID string, ann map[string]string) *workflow.CreateContext {
	return &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			InstanceType: cubebox.InstanceType_cubebox.String(),
			Annotations:  ann,
		},
	}
}

func TestPrefetchRestoreMemoryVolURLXFSPauseResumeDoesNotRequireSandboxID(t *testing.T) {
	l := &local{config: &Config{StorageBackend: "cubecow"}}
	_, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(), pauseResumeCreateContext("", map[string]string{
		constants.MasterAnnotationPauseSnapshotID:   "snap-pause1",
		constants.MasterAnnotationRuntimeSnapshotID: "snap-pause1",
	}))
	// Catalog miss is expected; XFS mmap's the original snap file and
	// must not fail closed waiting to clone.
	if err != nil {
		require.NotContains(t, err.Error(), "sandbox id")
	}
	require.Empty(t, imported)
}

func TestPrefetchRestoreMemoryVolURLFromSnapDoesNotClone(t *testing.T) {
	l := &local{config: &Config{StorageBackend: "cubecow"}}
	_, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(), pauseResumeCreateContext("sb-1", map[string]string{
		constants.MasterAnnotationRuntimeSnapshotID: "snap-customer",
	}))
	// Catalog miss is expected; the point is FromSnap must not fail closed
	// as a pause resume, and must not record a cloned memory disk.
	if err != nil {
		require.NotContains(t, err.Error(), "sandbox id")
	}
	require.Empty(t, imported)
}

func TestPrefetchRestoreMemoryVolURLXFSPauseResumeUsesOriginalSnapshot(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	fake := &fakeCowVolumeManager{
		resolvePaths: map[string]string{"tpl-snap-pause1-memory": "/data/cow/tpl-snap-pause1-memory"},
	}
	l := &local{config: cfg, cowManager: fake}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	seedTestSnapshotCatalog(t, "snap-pause1", "tpl-snap-pause1-memory", CowKindSnapshot)

	url, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(), pauseResumeCreateContext("sb-1", map[string]string{
		constants.MasterAnnotationPauseSnapshotID:   "snap-pause1",
		constants.MasterAnnotationRuntimeSnapshotID: "snap-pause1",
	}))
	require.NoError(t, err)
	require.Empty(t, imported)
	require.Equal(t, "file:///data/cow/tpl-snap-pause1-memory", url)
	require.Equal(t, []fakeCowResolveCall{{name: "tpl-snap-pause1-memory", kind: CowKindSnapshot}}, fake.resolveCalls)
}

type fakeSnapshotMemoryManager struct {
	fakeCowVolumeManager
	restored string
}

func (m *fakeSnapshotMemoryManager) ResolveSnapshotMemory(_ context.Context, name, kind string) (string, error) {
	m.restored = name
	return "/dev/mapper/published-memory", nil
}
func TestPrefetchHybridRuntimeSnapshotPreparesSharedMemory(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	cubestor := &fakeSnapshotMemoryManager{}
	l := &local{config: cfg, cowManager: &fakeCowVolumeManager{}, cubestorManager: cubestor}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	seedTestSnapshotCatalogFor(t, cow.BackendCubestor, "snap-publishing", "tpl-snap-publishing-memory", CowKindSnapshot)
	url, owned, err := l.prefetchRestoreMemoryVolURL(context.Background(), pauseResumeCreateContext("restore-1", map[string]string{
		constants.MasterAnnotationRuntimeSnapshotID: "snap-publishing",
		constants.MasterAnnotationStorageBackend:    cow.BackendCubestor,
	}))
	require.NoError(t, err)
	require.Equal(t, "file:///dev/mapper/published-memory", url)
	require.Empty(t, owned)
	require.Equal(t, "tpl-snap-publishing-memory", cubestor.restored)
	require.Empty(t, cubestor.resolveCalls)
}

func TestPrefetchHybridPauseResumeReusesSnapshotMemory(t *testing.T) {
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	cubestor := &fakeSnapshotMemoryManager{}
	l := &local{config: cfg, cowManager: &fakeCowVolumeManager{}, cubestorManager: cubestor}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	seedTestSnapshotCatalogFor(t, cow.BackendCubestor, "snap-pause1", "tpl-snap-pause1-memory", CowKindSnapshot)
	url, owned, err := l.prefetchRestoreMemoryVolURL(context.Background(), pauseResumeCreateContext("sb-1", map[string]string{
		constants.MasterAnnotationPauseSnapshotID:   "snap-pause1",
		constants.MasterAnnotationRuntimeSnapshotID: "snap-pause1",
		constants.MasterAnnotationStorageBackend:    cow.BackendCubestor,
	}))
	require.NoError(t, err)
	require.Equal(t, "file:///dev/mapper/published-memory", url)
	require.Empty(t, owned, "shared pause memory must not be deleted as sandbox-owned memory")
	require.Equal(t, "tpl-snap-pause1-memory", cubestor.restored)
	require.Empty(t, cubestor.resolveCalls, "restore must use the immutable snapshot resolver")
}
