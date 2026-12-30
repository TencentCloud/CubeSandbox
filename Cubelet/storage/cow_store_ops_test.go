// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow/xfscow"
)

func TestXfsCowName(t *testing.T) {
	t.Parallel()
	require.Equal(t, xfscow.Name, (&XfsCow{}).Name())
	require.Equal(t, cow.NameXfsCow, xfscow.Name)
}

func TestStoreForSelectsXfsAndRejectsRemovedS3(t *testing.T) {
	engine := &fakeCowEngine{}
	useTestCowStorage(t, engine)

	xfs, err := StoreFor(cow.BackendXFS)
	require.NoError(t, err)
	require.Equal(t, cow.NameXfsCow, xfs.Name())
	require.Equal(t, cow.NameXfsCow, ActiveCowStore().Name())

	_, err = StoreFor("s3")
	require.Error(t, err)
	require.Contains(t, err.Error(), "removed in v1.0.0")
}

func TestRequireCowStoreNotInitialized(t *testing.T) {
	prev := localStorage
	localStorage = nil
	t.Cleanup(func() { localStorage = prev })

	_, err := requireCowStore()
	require.Error(t, err)
	require.Contains(t, err.Error(), "not initialized")
}

func TestRequireCowStoreWrongBackend(t *testing.T) {
	prev := localStorage
	localStorage = &local{config: &Config{StorageBackend: "other"}}
	t.Cleanup(func() { localStorage = prev })

	_, err := requireCowStore()
	require.Error(t, err)
	require.Contains(t, err.Error(), "not cubecow")
}

func TestCommitRootfsUsesActiveStore(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/dev/mapper/tpl-snap-pause1-rootfs",
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-snap-pause1-rootfs": {DevicePath: "/dev/mapper/tpl-snap-pause1-rootfs", SizeBytes: 1 << 20},
		},
	}
	useTestCowStorage(t, engine)

	source := &CowSnapshotObject{Name: "sb-1-rootfs-gen0", Kind: cow.KindSnapshot}
	obj, err := CommitRootfs(context.Background(), source, "snap-pause1")
	require.NoError(t, err)
	require.Equal(t, "tpl-snap-pause1-rootfs", obj.Name)
	require.Equal(t, cow.KindSnapshot, obj.Kind)
	require.Equal(t, [][2]string{{"sb-1-rootfs-gen0", "tpl-snap-pause1-rootfs"}}, engine.createSnapshots)
	require.Equal(t, cow.NameXfsCow, ActiveCowStore().Name())
}

func TestCommitRootfsRejectsMissingSource(t *testing.T) {
	useTestCowStorage(t, &fakeCowEngine{})
	_, err := CommitRootfs(context.Background(), nil, "snap-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "source rootfs is required")
}

func TestCommitRootfsFromBuildUsesActiveStore(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/dev/mapper/tpl-t1-rootfs",
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-t1-rootfs": {DevicePath: "/dev/mapper/tpl-t1-rootfs", SizeBytes: 4096},
		},
	}
	useTestCowStorage(t, engine)

	obj, err := CommitRootfsFromBuild(context.Background(), "t1")
	require.NoError(t, err)
	require.Equal(t, "tpl-t1-rootfs", obj.Name)
	require.Equal(t, [][2]string{{"tpl-t1-build-rootfs", "tpl-t1-rootfs"}}, engine.createSnapshots)
}

func TestCreateMemoryVolumeUsesActiveStore(t *testing.T) {
	engine := &fakeCowEngine{createVolumePath: "/dev/mapper/tpl-snap-pause1-memory"}
	useTestCowStorage(t, engine)

	obj, err := CreateMemoryVolume(context.Background(), "snap-pause1", 1<<20)
	require.NoError(t, err)
	require.Equal(t, "tpl-snap-pause1-memory", obj.Name)
	require.Equal(t, cow.KindVolume, obj.Kind)
	require.Equal(t, []string{"tpl-snap-pause1-memory"}, engine.createVolumes)
}

func TestDeleteObjectAndDeactivateObject(t *testing.T) {
	engine := &fakeCowEngine{
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-x-memory": {DevicePath: "/dev/mapper/tpl-x-memory", SizeBytes: 1024},
			"tpl-x-rootfs": {DevicePath: "/dev/mapper/tpl-x-rootfs", SizeBytes: 2048},
		},
	}
	useTestCowStorage(t, engine)

	require.NoError(t, DeactivateObject(context.Background(), "tpl-x-memory", cow.KindVolume))
	require.Equal(t, []string{"tpl-x-memory"}, engine.deactivatedVolumes)

	require.NoError(t, DeleteObject(context.Background(), "tpl-x-memory", cow.KindVolume))
	require.Equal(t, []string{"tpl-x-memory"}, engine.deletedVolumes)

	require.NoError(t, DeleteObject(context.Background(), "tpl-x-rootfs", cow.KindSnapshot))
	require.Equal(t, []string{"tpl-x-rootfs"}, engine.deletedSnapshots)
}

func TestResolveObjectPath(t *testing.T) {
	engine := &fakeCowEngine{
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-x-memory": {DevicePath: "", SizeBytes: 1024},
		},
		activatePaths: map[string]string{"tpl-x-memory": "/dev/mapper/tpl-x-memory"},
	}
	useTestCowStorage(t, engine)

	path, err := ResolveObjectPath(context.Background(), "tpl-x-memory", cow.KindVolume)
	require.NoError(t, err)
	require.Equal(t, "/dev/mapper/tpl-x-memory", path)
	require.Equal(t, []string{"tpl-x-memory"}, engine.activatedVolumes)
}

func TestLegacyAliasesDelegateToStoreOps(t *testing.T) {
	engine := &fakeCowEngine{
		createSnapshotPath: "/dev/mapper/tpl-alias-rootfs",
		createVolumePath:   "/dev/mapper/tpl-alias-memory",
		volumeInfos: map[string]*cubecow.Volume{
			"tpl-alias-rootfs": {DevicePath: "/dev/mapper/tpl-alias-rootfs", SizeBytes: 4096},
		},
	}
	useTestCowStorage(t, engine)

	src := &CowSnapshotObject{Name: "sb-1-rootfs-gen0", Kind: cow.KindSnapshot}
	obj, err := CommitTemplateRootfs(context.Background(), src, "alias")
	require.NoError(t, err)
	require.Equal(t, "tpl-alias-rootfs", obj.Name)

	mem, err := CreateTemplateMemoryVolume(context.Background(), "alias", 1<<20)
	require.NoError(t, err)
	require.Equal(t, "tpl-alias-memory", mem.Name)

	require.NoError(t, DeleteCowObject(context.Background(), "tpl-alias-memory", cow.KindVolume))
	require.NoError(t, DeactivateCowObject(context.Background(), "tpl-alias-rootfs", cow.KindSnapshot))
}

func TestGetSandboxRootfsFromStorageInfo(t *testing.T) {
	engine := &fakeCowEngine{
		volumeInfos: map[string]*cubecow.Volume{
			"sb-sb1-rootfs-gen0": {DevicePath: "/dev/mapper/sb-sb1-rootfs-gen0", SizeBytes: 8192},
		},
		activatePaths: map[string]string{"sb-sb1-rootfs-gen0": "/dev/mapper/sb-sb1-rootfs-gen0"},
	}
	useTestCowStorage(t, engine)

	info := &StorageInfo{
		SandboxID: "sb1",
		Volumes: map[string]*BackendFileInfo{
			"rootfs": {
				Name:       "rootfs",
				VolumeName: "sb-sb1-rootfs-gen0",
				Kind:       cow.KindSnapshot,
				Gen:        0,
				FilePath:   "/dev/mapper/sb-sb1-rootfs-gen0",
				SizeLimit:  8192,
			},
		},
	}
	rootfs, err := selectSnapshotRootfs(info, "rootfs")
	require.NoError(t, err)
	obj, err := backendFileInfoToSnapshotObject(context.Background(), localStorage.cowManager, rootfs)
	require.NoError(t, err)
	require.Equal(t, "sb-sb1-rootfs-gen0", obj.Name)
	require.Equal(t, uint64(8192), obj.SizeBytes)
}

func TestReleaseRollbackReplacedVolumesDeletesOldRootfs(t *testing.T) {
	engine := &fakeCowEngine{}
	useTestCowStorage(t, engine)

	sandboxID := "aaaa"
	old := SandboxRootfsName(sandboxID, 0)
	err := ReleaseRollbackReplacedVolumes(context.Background(), cow.BackendXFS, sandboxID, &CowSnapshotObject{
		Name: old,
		Kind: cow.KindVolume,
	})
	require.NoError(t, err)
	require.Equal(t, []string{old}, engine.deactivatedVolumes)
	require.Equal(t, []string{old}, engine.deletedVolumes)
	require.Empty(t, engine.deletedSnapshots)
}

func TestReleaseRollbackReplacedVolumesDefersDeleteFailure(t *testing.T) {
	engine := &fakeCowEngine{
		deleteErrByName: map[string]error{
			"sb-aaaa-rootfs-gen0": errors.New("device busy"),
		},
	}
	useTestCowStorage(t, engine)

	err := ReleaseRollbackReplacedVolumes(context.Background(), cow.BackendXFS, "aaaa", &CowSnapshotObject{
		Name: SandboxRootfsName("aaaa", 0),
		Kind: cow.KindVolume,
	})
	require.NoError(t, err)
	require.Equal(t, []string{SandboxRootfsName("aaaa", 0)}, engine.deletedVolumes)
}

func TestReleaseRollbackReplacedVolumesSkipsNilRootfs(t *testing.T) {
	engine := &fakeCowEngine{}
	useTestCowStorage(t, engine)

	require.NoError(t, ReleaseRollbackReplacedVolumes(context.Background(), cow.BackendXFS, "sb-1", nil))
	require.Empty(t, engine.deletedVolumes)
	require.Empty(t, engine.deactivatedVolumes)
}

func TestCommitRootfsForVsCommitPauseRootfsForCubestorFollow(t *testing.T) {
	cubestorStore, calls := newFakeCubestorStore(t)
	cubestorTestImages(t, "sb-1-rootfs-gen0", 8192, cubestorStore.localDir, cubestorStore.sharedDir)

	prev := localStorage
	t.Cleanup(func() { localStorage = prev })
	localStorage = &local{
		config: &Config{
			StorageBackend: StorageBackendCow,
			Cow:            CowInlineConfig{Cubestor: CowCubestorUserConfig{Enable: true}},
		},
		cubestorManager: cubestorStore,
	}

	src := &CowSnapshotObject{Name: "sb-1-rootfs-gen0", Kind: cow.KindSnapshot}
	_, err := CommitRootfsFor(context.Background(), cow.BackendCubestor, src, "snap-live")
	require.NoError(t, err)

	_, err = CommitPauseRootfsFor(context.Background(), cow.BackendCubestor, src, "snap-pause")
	require.NoError(t, err)

	tplCtx := WithCubestorVolumeType(context.Background(), CubestorVolumeTypeTemplate)
	_, err = CommitRootfsFor(tplCtx, cow.BackendCubestor, src, "tpl-commit")
	require.NoError(t, err)

	joined := strings.Join(*calls, "\n")
	require.Contains(t, joined, "clone --readonly --type snapshot sb-1-rootfs-gen0 tpl-snap-live-rootfs")
	require.NotContains(t, joined, "clone --follow true --readonly --type snapshot sb-1-rootfs-gen0 tpl-snap-live-rootfs")
	require.Contains(t, joined, "clone --follow true --readonly --type checkpoint sb-1-rootfs-gen0 tpl-snap-pause-rootfs")
	require.Contains(t, joined, "clone --readonly --type template sb-1-rootfs-gen0 tpl-tpl-commit-rootfs")
	require.NotContains(t, joined, "clone --follow true --readonly --type template sb-1-rootfs-gen0 tpl-tpl-commit-rootfs")
}

func TestFlushObjectCacheForDispatchesToCubestorAndNoOpsElsewhere(t *testing.T) {
	cubestorStore, calls := newFakeCubestorStore(t)
	mem := "tpl-snap-cache-flush-memory"
	cubestorStore.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{
			Major:     43,
			Minor:     7,
			SysfsIno:  7007,
			Gen:       1,
			Frontend:  "nbd",
			Name:      mem,
			Instance:  cubestorStore.socketPath,
			SizeBytes: 8388608,
		}, nil
	}
	cubestorTestImages(t, mem, 8192, cubestorStore.localDir, cubestorStore.sharedDir)
	dev, err := cubestorStore.ResolveDevPath(context.Background(), mem, cowKindSnapshot)
	require.NoError(t, err)

	engine := &fakeCowEngine{}
	prev := localStorage
	t.Cleanup(func() { localStorage = prev })
	localStorage = &local{
		config: &Config{
			StorageBackend: StorageBackendCow,
			Cow:            CowInlineConfig{Cubestor: CowCubestorUserConfig{Enable: true}},
		},
		cowManager:      &XfsCow{engine: engine},
		cubestorManager: cubestorStore,
	}

	*calls = nil
	require.NoError(t, FlushObjectCacheFor(context.Background(), cow.BackendCubestor, mem, cowKindSnapshot))
	require.Equal(t, []string{"flush --light --device " + dev}, *calls)
	require.True(t, cubestorStore.ownsDevice(mem))

	// Non-cubestor stores without cacheFlusher are a no-op.
	require.NoError(t, FlushObjectCacheFor(context.Background(), cow.BackendXFS, mem, cowKindSnapshot))
	require.Empty(t, engine.deactivatedVolumes)
}

func TestResolveObjectPathForCubestorUsesReadOnlyPolicy(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			cubestorStore, calls := newFakeCubestorStore(t)
			name := "tpl-snap-base-memory"
			cubestorTestImages(t, name, 8192, cubestorStore.sharedDir)
			want := "attach --readonly --reclaimable --name " + name
			if existing {
				cubestorTestImages(t, name, 8192, cubestorStore.localDir)
				want = "attach --name " + name
			}

			prev := localStorage
			t.Cleanup(func() { localStorage = prev })
			localStorage = &local{
				config: &Config{
					StorageBackend: StorageBackendCow,
					Cow:            CowInlineConfig{Cubestor: CowCubestorUserConfig{Enable: true}},
				},
				cubestorManager: cubestorStore,
			}

			dev, err := ResolveObjectPathFor(context.Background(), cow.BackendCubestor, name, cowKindSnapshot)
			require.NoError(t, err)
			require.Equal(t, "/dev/nbd7", dev)
			assertCubestorSingleAttach(t, *calls, want)
		})
	}
}
