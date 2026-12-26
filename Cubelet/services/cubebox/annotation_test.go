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

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestGenStorageMediumDefaultAnnotationOptEmitsNeedResizeJSON(t *testing.T) {
	l := &local{}
	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb-resize-anno"},
		ReqInfo:          &cubebox.RunCubeSandboxRequest{},
		StorageInfo: &storage.StorageInfo{
			Volumes: map[string]*storage.BackendFileInfo{
				"cube_rootfs_rw": {
					Name:       "cube_rootfs_rw",
					FilePath:   "/var/lib/cubecow/sb-resize-anno-rootfs-gen0",
					Type:       "ext4",
					SourcePath: "disk",
					SizeLimit:  4<<30 + 100<<20,
					FSQuota:    4<<30 + 5<<20,
					NeedResize: true,
				},
				"scratch": {
					Name:       "scratch",
					FilePath:   "/var/lib/cubecow/sb-resize-anno-scratch",
					Type:       "ext4",
					SourcePath: "disk",
					SizeLimit:  1<<30 + 100<<20,
					FSQuota:    1<<30 + 5<<20,
					NeedResize: false,
				},
			},
		},
	}
	sb := &cubeboxstore.CubeBox{}

	specOpts, err := l.genStorageMediumDefaultAnnotationOpt(context.Background(), opts, sb)
	require.NoError(t, err)
	require.NotEmpty(t, specOpts)

	spec := &specs.Spec{}
	for _, opt := range specOpts {
		require.NoError(t, opt(context.Background(), nil, &containers.Container{}, spec))
	}

	raw := spec.Annotations[constants.AnnotationsMountListKey]
	require.NotEmpty(t, raw)
	require.Contains(t, raw, `"need_resize":true`)

	var configs []disk.CubeDiskConfig
	require.NoError(t, jsoniter.UnmarshalFromString(raw, &configs))
	byName := make(map[string]disk.CubeDiskConfig, len(configs))
	for _, cfg := range configs {
		byName[cfg.VolumeSourceName] = cfg
	}
	require.True(t, byName["cube_rootfs_rw"].NeedResize)
	require.False(t, byName["scratch"].NeedResize)
}

func writableLayerVolumes(t *testing.T, names ...string) map[string]*storage.BackendFileInfo {
	t.Helper()
	dir := t.TempDir()
	volumes := make(map[string]*storage.BackendFileInfo, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		volumes[name] = &storage.BackendFileInfo{
			Name:       name,
			VolumeName: name,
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

func cacheSandbox(t *testing.T, opts *workflow.CreateContext, caps map[string]uint32) *cubeboxstore.CubeBox {
	t.Helper()
	cb := &cubeboxstore.CubeBox{}
	cb.AddContainer(&cubeboxstore.Container{Metadata: cubeboxstore.Metadata{ID: "c", Config: opts.ReqInfo.Containers[0]}})
	pinShimArtifactForTest(cb, installShimArtifactForTest(t, "v1", caps), "v1")
	return cb
}

func TestStorageMediumWritableLayerCache(t *testing.T) {
	modes := map[string]disk.VMMCacheMode{cow.BackendXFS: disk.CacheWriteBehind, cow.BackendCubestor: disk.CacheDirect}
	for _, tc := range []struct {
		backend, scenario string
		want              disk.VMMCacheMode
	}{
		{"xfs", "enabled", disk.CacheWriteBehind},
		{"xfs", "old-shim", disk.CacheBuffered},
		{"xfs", "read-only", disk.CacheBuffered},
		{"xfs", "readonly-rootfs", disk.CacheBuffered},
		{"xfs", "data", disk.CacheBuffered},
		{"xfs", "second-root", disk.CacheBuffered},
		{"xfs", "legacy-pool", disk.CacheBuffered},
		{"xfs", "first-root", disk.CacheWriteBehind},
		{"xfs", "alias", disk.CacheBuffered},
		{"xfs", "alias-path", disk.CacheBuffered},
		{"jfs", "enabled", disk.CacheBuffered},
		{"unknown", "enabled", disk.CacheBuffered},
		{"cubestor", "enabled", disk.CacheDirect},
		{"cubestor", "xfs-only", disk.CacheBuffered},
	} {
		opts := writableLayerOpts(t, tc.scenario == "read-only", "xfs")
		c := opts.ReqInfo.Containers[0]
		info := opts.StorageInfo.(*storage.StorageInfo)
		info.Backend = tc.backend
		v := info.Volumes["cube_rootfs_rw"]
		caps := map[string]uint32{capability.CapDiskCacheWriteBehind: capability.LevelInitial, capability.CapDiskCacheDirect: capability.LevelInitial}
		switch tc.scenario {
		case "old-shim":
			caps = nil
		case "xfs-only":
			delete(caps, capability.CapDiskCacheDirect)
		case "readonly-rootfs":
			c.SecurityContext = &cubebox.ContainerSecurityContext{ReadonlyRootfs: true}
		case "legacy-pool":
			v.VolumeName = ""
		case "data":
			c.VolumeMounts = append(c.VolumeMounts, &cubebox.VolumeMounts{Name: v.Name, ContainerPath: "/data"})
		case "second-root":
			c.VolumeMounts = append([]*cubebox.VolumeMounts{{ContainerPath: "/", Name: "scratch", Readonly: true}}, c.VolumeMounts...)
		case "first-root":
			c.VolumeMounts = append(c.VolumeMounts, &cubebox.VolumeMounts{ContainerPath: "/", Name: "scratch"})
		case "alias-path":
			info.Volumes["scratch"].FilePath = v.FilePath
		case "alias":
			info.Volumes["scratch"].VolumeName = v.VolumeName
		}
		cb := cacheSandbox(t, opts, caps)
		ops, err := storageMediumAnnotations(context.Background(), opts, cb, func(backend string) disk.VMMCacheMode { return modes[backend] })
		require.NoError(t, err)
		spec := &specs.Spec{}
		for _, opt := range ops {
			require.NoError(t, opt(context.Background(), nil, &containers.Container{}, spec))
		}
		var cfgs []disk.CubeDiskConfig
		require.NoError(t, jsoniter.UnmarshalFromString(spec.Annotations[constants.AnnotationsMountListKey], &cfgs))
		require.Len(t, cfgs, 2)
		for _, cfg := range cfgs {
			want := disk.CacheBuffered
			if cfg.VolumeSourceName == "cube_rootfs_rw" {
				want = tc.want
			}
			require.Equal(t, want, cfg.VMMCacheMode, "%+v", tc)
		}
	}
}
