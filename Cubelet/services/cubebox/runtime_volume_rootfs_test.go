// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	_ "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cbri/cubeboxcbri"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestRuntimeVolumeRootfsKeepsBothStartupFormats(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		t.Run(map[bool]string{true: "read only", false: "read write"}[readOnly], func(t *testing.T) {
			flow, containerReq := runtimeVolumeRootfsFixture(readOnly)
			sb := newCubeboxWithStatusForTest("rootfs-restart", cubeboxstore.Status{})
			sb.FirstContainer().Config = containerReq
			ctx := cubeboxstore.WithCubeBox(t.Context(), sb)
			var createSandbox interface {
				CreateSandbox(context.Context, *workflow.CreateContext) ([]oci.SpecOpts, error)
			}
			for _, registration := range registry.Graph(func(*plugin.Registration) bool { return false }) {
				if registration.Type == constants.PluginCBRI && registration.ID == "cubebox" {
					instance, err := registration.InitFn(&plugin.InitContext{Context: ctx, Config: registration.Config})
					require.NoError(t, err)
					createSandbox = instance.(interface {
						CreateSandbox(context.Context, *workflow.CreateContext) ([]oci.SpecOpts, error)
					})
					break
				}
			}
			require.NotNil(t, createSandbox)
			opts, err := createSandbox.CreateSandbox(ctx, flow)
			require.NoError(t, err)
			rootfsMounts, err := hostDirRootfsMounts(ctx, flow, containerReq)
			require.NoError(t, err)
			opts = append(opts, (&local{}).genVirtFsAnnotationOpt(ctx, flow, &virtiofs.CubeRootfsInfo{Mounts: rootfsMounts}))
			spec := &specs.Spec{Annotations: map[string]string{}, Linux: &specs.Linux{}, Process: &specs.Process{}}
			for _, opt := range opts {
				require.NoError(t, opt(ctx, nil, &containers.Container{}, spec))
			}
			var devices []virtiofs.VirtiofsConfig
			require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofsVolumes]), &devices))
			var legacyDevices []virtiofs.VirtiofsConfig
			require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofs]), &legacyDevices))
			require.Len(t, legacyDevices, 1)
			require.Equal(t, virtiofs.Channel(readOnly), legacyDevices[0].ID)
			require.Equal(t, []string{"/share/dataset"}, legacyDevices[0].VirtioBackendFsConfig.AllowedDirs)
			require.Equal(t, readOnly, legacyDevices[0].VirtioBackendFsConfig.ReadOnly)
			var rootfs virtiofs.CubeRootfsInfo
			require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationsRootfsKey]), &rootfs))
			require.Len(t, devices, 1)
			require.Len(t, rootfs.Mounts, 1)
			device, mount := devices[0], rootfs.Mounts[0]
			require.Equal(t, "dataset", device.ID)
			require.Equal(t, "/share/dataset", device.VirtioBackendFsConfig.SharedDir)
			require.Equal(t, virtiofs.Channel(readOnly), mount.VirtiofsID)
			require.Equal(t, "dataset", mount.VirtiofsSource)
			require.Equal(t, device.Mounts[0].ContainerPath, mount.ContainerDest)
			require.Equal(t, readOnly, device.Mounts[0].ReadOnly)
			require.Equal(t, readOnly, device.VirtioBackendFsConfig.ReadOnly)
			require.Equal(t, readOnly, slices.Contains(mount.Options, constants.MountOptReadOnly))
		})
	}
}

func TestRuntimeVolumeRootfsKeepsLegacyAndMemoryRestore(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		flow, containerReq := runtimeVolumeRootfsFixture(readOnly)
		mounts, err := hostDirRootfsMounts(t.Context(), flow, containerReq)
		require.NoError(t, err)
		require.Len(t, mounts, 1)
		require.Equal(t, virtiofs.Channel(readOnly), mounts[0].VirtiofsID)
		require.Equal(t, "dataset", mounts[0].VirtiofsSource)
		require.Equal(t, readOnly, slices.Contains(mounts[0].Options, constants.MountOptReadOnly))
	}
	for _, annotation := range []string{constants.MasterAnnotationPauseSnapshotID, constants.MasterAnnotationRuntimeSnapshotID} {
		flow, containerReq := runtimeVolumeRootfsFixture(true)
		flow.IsRestart = false
		flow.ReqInfo.Annotations = map[string]string{
			annotation: "saved-snapshot", constants.MasterAnnotationAppSnapshotTemplateID: "snapshot-template",
		}
		require.True(t, flow.IsGuestMountRestore())
		require.True(t, flow.WantsSnapshotRestore())
		mounts, err := hostDirRootfsMounts(t.Context(), flow, containerReq)
		require.NoError(t, err)
		require.Empty(t, mounts)
	}
}

func TestRuntimeVolumeRootfsOnlyUsesColdBootMounts(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		flow, containerReq := runtimeVolumeRootfsFixture(readOnly)
		flow.IsRestart = false
		flow.ReqInfo.Annotations = map[string]string{
			constants.MasterAnnotationRuntimeSnapshotID: "saved-snapshot",
			constants.MasterAnnotationRestoreRootfsOnly: "true",
		}
		require.True(t, flow.IsColdBootFromSnapshot())
		require.False(t, flow.IsGuestMountRestore())
		mounts, err := hostDirRootfsMounts(t.Context(), flow, containerReq)
		require.NoError(t, err)
		require.Len(t, mounts, 1)
		require.Equal(t, virtiofs.Channel(readOnly), mounts[0].VirtiofsID)
		require.Equal(t, "dataset", mounts[0].VirtiofsSource)
		require.Equal(t, "/data", mounts[0].ContainerDest)
		require.Equal(t, readOnly, slices.Contains(mounts[0].Options, constants.MountOptReadOnly))
	}
}

func runtimeVolumeRootfsFixture(readOnly bool) (*workflow.CreateContext, *cubebox.ContainerConfig) {
	containerReq := &cubebox.ContainerConfig{VolumeMounts: []*cubebox.VolumeMounts{{Name: "dataset", ContainerPath: "/data", Readonly: readOnly}}}
	return &workflow.CreateContext{
		IsRestart: true,
		ReqInfo:   &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String(), Containers: []*cubebox.ContainerConfig{containerReq}},
		StorageInfo: &storage.StorageInfo{HostDirBackendInfos: map[string]*storage.HostDirBackendInfo{
			"dataset": {VolumeName: "dataset", ShareDir: "/share", BindPath: "/share/dataset", ReadOnly: readOnly},
		}},
	}, containerReq
}
