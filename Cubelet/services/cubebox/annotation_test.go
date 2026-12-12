// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	jsoniter "github.com/json-iterator/go"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// writableLayerVolumes creates one regular file per name under a temp dir and
// returns the volume map. The writable-layer policy asserts S_ISREG before it
// sets Direct, so the paths have to exist.
func writableLayerVolumes(t *testing.T, names ...string) map[string]*storage.BackendFileInfo {
	t.Helper()
	dir := t.TempDir()
	volumes := make(map[string]*storage.BackendFileInfo, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		volumes[name] = &storage.BackendFileInfo{
			Name:       name,
			FilePath:   path,
			Type:       "ext4",
			SourcePath: "disk",
			SizeLimit:  4 << 30,
			FSQuota:    4 << 30,
		}
	}
	return volumes
}

// writableLayerOpts builds a create context with one root mount, one non-root
// volume and the given storage backend.
func writableLayerOpts(t *testing.T, rootReadonly bool, backend string) *workflow.CreateContext {
	t.Helper()
	annotations := map[string]string{}
	if backend != "" {
		annotations[constants.MasterAnnotationStorageBackend] = backend
	}
	return &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb-cache-policy"},
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: annotations,
			Containers: []*cubebox.ContainerConfig{{
				VolumeMounts: []*cubebox.VolumeMounts{{
					Name:          "cube_rootfs_rw",
					ContainerPath: "/",
					Readonly:      rootReadonly,
				}},
			}},
		},
		StorageInfo: &storage.StorageInfo{
			Volumes: writableLayerVolumes(t, "cube_rootfs_rw", "scratch"),
		},
	}
}

// directByVolume runs the annotation generator and returns volume name ->
// Direct.
func directByVolume(t *testing.T, opts *workflow.CreateContext) map[string]bool {
	t.Helper()
	return directByPolicy(t, opts, storage.WritableLayerCacheDirectForBackend)
}

func directByPolicy(t *testing.T, opts *workflow.CreateContext, policy func(string) bool) map[string]bool {
	t.Helper()
	specOpts, err := storageMediumAnnotations(context.Background(), opts, &cubeboxstore.CubeBox{}, policy)
	require.NoError(t, err)
	require.NotEmpty(t, specOpts)

	spec := &specs.Spec{}
	for _, opt := range specOpts {
		require.NoError(t, opt(context.Background(), nil, &containers.Container{}, spec))
	}

	var configs []disk.CubeDiskConfig
	require.NoError(t, jsoniter.UnmarshalFromString(spec.Annotations[constants.AnnotationsMountListKey], &configs))
	byName := make(map[string]bool, len(configs))
	for _, cfg := range configs {
		byName[cfg.VolumeSourceName] = cfg.Direct
	}
	return byName
}

func TestGenStorageMediumDefaultAnnotationOptEmitsNeedResizeJSON(t *testing.T) {
	opts := writableLayerOpts(t, false, "")
	opts.StorageInfo.(*storage.StorageInfo).Volumes["cube_rootfs_rw"].SizeLimit = 4<<30 + 100<<20
	opts.StorageInfo.(*storage.StorageInfo).Volumes["cube_rootfs_rw"].FSQuota = 4<<30 + 5<<20
	opts.StorageInfo.(*storage.StorageInfo).Volumes["cube_rootfs_rw"].NeedResize = true

	byName := directByVolume(t, opts)
	require.False(t, byName["cube_rootfs_rw"], "buffered I/O is the default")
	require.False(t, byName["scratch"])

	l := &local{}
	specOpts, err := l.genStorageMediumDefaultAnnotationOpt(context.Background(), opts, &cubeboxstore.CubeBox{})
	require.NoError(t, err)
	spec := &specs.Spec{}
	for _, opt := range specOpts {
		require.NoError(t, opt(context.Background(), nil, &containers.Container{}, spec))
	}
	raw := spec.Annotations[constants.AnnotationsMountListKey]
	require.Contains(t, raw, `"need_resize":true`)
}

func TestGenStorageMediumDefaultAnnotationOptDefaultsRootToBuffered(t *testing.T) {
	byName := directByVolume(t, writableLayerOpts(t, false, ""))
	require.False(t, byName["cube_rootfs_rw"], "xfs root volume should default to buffered I/O")
	require.False(t, byName["scratch"], "non-root volume must keep host caching")
}

func TestGenStorageMediumDefaultAnnotationOptSkipsReadonlyRoot(t *testing.T) {
	byName := directByPolicy(t, writableLayerOpts(t, true, ""), func(string) bool { return true })
	require.False(t, byName["cube_rootfs_rw"], "a read-only root mount is not the writable layer")
}

func TestGenStorageMediumDefaultAnnotationOptExplicitXFS(t *testing.T) {
	byName := directByPolicy(t, writableLayerOpts(t, false, cow.BackendXFS), func(backend string) bool {
		require.Equal(t, cow.BackendXFS, backend)
		return true
	})
	require.True(t, byName["cube_rootfs_rw"], "explicit direct must reach the disk config")
	require.False(t, byName["scratch"])
}

func TestGenStorageMediumDefaultAnnotationOptBufferedXFS(t *testing.T) {
	byName := directByPolicy(t, writableLayerOpts(t, false, cow.BackendXFS), func(backend string) bool {
		require.Equal(t, cow.BackendXFS, backend)
		return false
	})
	require.False(t, byName["cube_rootfs_rw"])
	require.False(t, byName["scratch"])
}

func TestCubestorWritableLayerDevice(t *testing.T) {
	require.True(t, writableLayerModeMatches(cow.BackendCubestor, os.ModeDevice|0600))
	require.False(t, writableLayerModeMatches(cow.BackendCubestor, os.ModeDevice|os.ModeCharDevice))
	require.False(t, writableLayerModeMatches(cow.BackendCubestor, 0600))
	require.False(t, writableLayerModeMatches(cow.BackendXFS, os.ModeDevice))
	require.False(t, writableLayerMatchesBackend(cow.BackendCubestor, ""))
}

func TestGenStorageMediumDefaultAnnotationOptCubestorDefaultsBuffered(t *testing.T) {
	byName := directByVolume(t, writableLayerOpts(t, false, cow.BackendCubestor))
	require.False(t, byName["cube_rootfs_rw"], "cubestor defaults to buffered")
}

func TestGenStorageMediumDefaultAnnotationOptJFSStaysBuffered(t *testing.T) {
	byName := directByVolume(t, writableLayerOpts(t, false, cow.BackendJFS))
	require.False(t, byName["cube_rootfs_rw"], "jfs is a FUSE file and stays buffered")
}

func TestGenStorageMediumDefaultAnnotationOptSkipsMissingFile(t *testing.T) {
	opts := writableLayerOpts(t, false, "")
	opts.StorageInfo.(*storage.StorageInfo).Volumes["cube_rootfs_rw"].FilePath = filepath.Join(t.TempDir(), "absent")

	byName := directByPolicy(t, opts, func(string) bool { return true })
	require.False(t, byName["cube_rootfs_rw"], "a volume without a regular file must stay buffered")
}

func TestGenStorageMediumDefaultAnnotationOptSkipsBlockDevice(t *testing.T) {
	opts := writableLayerOpts(t, false, "")
	// /dev/null is a character device: S_ISREG is false, so it takes the
	// buffered path even though the VMM would accept O_DIRECT on it.
	opts.StorageInfo.(*storage.StorageInfo).Volumes["cube_rootfs_rw"].FilePath = "/dev/null"

	byName := directByPolicy(t, opts, func(string) bool { return true })
	require.False(t, byName["cube_rootfs_rw"])
}

func TestGenStorageMediumDefaultAnnotationOptRejectsInvalidBackend(t *testing.T) {
	l := &local{}
	_, err := l.genStorageMediumDefaultAnnotationOpt(
		context.Background(), writableLayerOpts(t, false, "writeback"), &cubeboxstore.CubeBox{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid storage backend")
}
