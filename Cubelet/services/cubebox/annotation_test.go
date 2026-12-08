// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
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
