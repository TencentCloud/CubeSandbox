// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestVirtiofsSpecOptsSameDevicesForEveryStart(t *testing.T) {
	t.Parallel()

	storageInfo := hostDirStorage()
	containerReq := hostDirContainer()
	cases := []struct {
		name        string
		annotations map[string]string
		restart     bool
		createSnap  bool
		wantRemap   bool
	}{
		{name: "cold boot"},
		{name: "restart", restart: true},
		{
			name: "template build",
			annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-1",
				constants.MasterAnnotationsAppSnapshotCreate:    "true",
			},
			createSnap: true,
		},
		{
			name: "create from template",
			annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-1",
			},
		},
		{
			name: "pause resume",
			annotations: map[string]string{
				constants.MasterAnnotationPauseSnapshotID:       "snap-pause",
				constants.MasterAnnotationRuntimeSnapshotID:     "snap-pause",
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-1",
			},
			wantRemap: true,
		},
		{
			name: "fromsnap",
			annotations: map[string]string{
				constants.MasterAnnotationRuntimeSnapshotID:     "snap-runtime",
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-1",
			},
			wantRemap: true,
		},
		{
			name: "cross-node resume uses the local bind path",
			annotations: map[string]string{
				constants.MasterAnnotationPauseSnapshotID:       "snap-pause",
				constants.MasterAnnotationRuntimeSnapshotID:     "snap-pause",
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-1",
			},
			wantRemap: true,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := &cubebox.RunCubeSandboxRequest{
				InstanceType: cubebox.InstanceType_cubebox.String(),
				Annotations:  tt.annotations,
			}
			flowOpts := &workflow.CreateContext{
				ReqInfo:     req,
				StorageInfo: storageInfo,
				IsRestart:   tt.restart,
			}
			if tt.createSnap {
				require.True(t, flowOpts.IsCreateSnapshot())
			}
			devices := decodeVirtiofs(t, flowOpts, containerReq)
			require.Equal(t, []string{"readonly", "writable"}, []string{devices[0].ID, devices[1].ID})
			require.Equal(t, "/data/cubelet/hostdir/sandbox/rw/readonly", devices[0].VirtioBackendFsConfig.SharedDir)
			require.Equal(t, "/data/cubelet/hostdir/sandbox/rw/writable", devices[1].VirtioBackendFsConfig.SharedDir)
			require.True(t, devices[0].VirtioBackendFsConfig.ReadOnly)
			require.Equal(t, tt.wantRemap, devices[0].VirtioBackendFsConfig.RemapFilter)
			require.Equal(t, tt.wantRemap, devices[1].VirtioBackendFsConfig.RemapFilter)
			require.Equal(t, []virtiofs.VirtioFsMount{{ContainerPath: "/mnt/ro", ReadOnly: true}}, devices[0].Mounts)
			require.Equal(t, []virtiofs.VirtioFsMount{{ContainerPath: "/mnt/rw"}}, devices[1].Mounts)
			require.Nil(t, devices[0].RateLimiter)
		})
	}
}

func TestVirtiofsSpecOptsOrdersParentBeforeNestedChild(t *testing.T) {
	t.Parallel()

	flowOpts := &workflow.CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
		StorageInfo: &storage.StorageInfo{
			HostDirBackendInfos: map[string]*storage.HostDirBackendInfo{
				"child": {
					VolumeName: "member-output",
					ShareDir:   "/data/cubelet/hostdir/sandbox",
					BindPath:   "/data/cubelet/hostdir/sandbox/member-output",
				},
				"parent": {
					VolumeName: "team-share",
					ShareDir:   "/data/cubelet/hostdir/sandbox",
					BindPath:   "/data/cubelet/hostdir/sandbox/team-share",
					ReadOnly:   true,
				},
			},
		},
	}
	containerReq := &cubebox.ContainerConfig{
		VolumeMounts: []*cubebox.VolumeMounts{
			{Name: "member-output", ContainerPath: "/workspace/team-share/members/agent-a"},
			{Name: "team-share", ContainerPath: "/workspace/team-share", Readonly: true},
		},
	}
	devices := decodeVirtiofs(t, flowOpts, containerReq)
	require.Equal(t, []string{"team-share", "member-output"}, []string{devices[0].ID, devices[1].ID})
	require.Equal(t, "/workspace/team-share", devices[0].Mounts[0].ContainerPath)
	require.Equal(t, "/workspace/team-share/members/agent-a", devices[1].Mounts[0].ContainerPath)
}

func TestVirtiofsSpecOptsSkipsUndeclaredVolumes(t *testing.T) {
	t.Parallel()

	flowOpts := &workflow.CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
		StorageInfo: &storage.StorageInfo{
			HostDirBackendInfos: map[string]*storage.HostDirBackendInfo{
				"matched": {
					VolumeName: "matched",
					ShareDir:   "/data/cubelet/hostdir/sandbox",
					BindPath:   "/data/cubelet/hostdir/sandbox/matched",
				},
			},
		},
	}
	opts, err := virtiofsSpecOpts(context.Background(), flowOpts, &cubebox.ContainerConfig{
		VolumeMounts: []*cubebox.VolumeMounts{{Name: "other", ContainerPath: "/mnt/other"}},
	})
	require.NoError(t, err)
	require.Empty(t, opts)
}

func TestVirtiofsSpecOptsFailsOnAnUnusableBackend(t *testing.T) {
	t.Parallel()

	flowOpts := &workflow.CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
		StorageInfo: &storage.StorageInfo{
			HostDirBackendInfos: map[string]*storage.HostDirBackendInfo{
				"outside": {VolumeName: "outside", ShareDir: "/share", BindPath: "/elsewhere/outside"},
			},
		},
	}
	opts, err := virtiofsSpecOpts(context.Background(), flowOpts, &cubebox.ContainerConfig{
		VolumeMounts: []*cubebox.VolumeMounts{{Name: "outside", ContainerPath: "/mnt/outside"}},
	})
	require.ErrorContains(t, err, "unusable bind path")
	require.Nil(t, opts)
}

func TestVirtiofsSpecOptsUsesCanonicalDeviceTags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		restore    bool
		rootfsOnly bool
	}{
		{name: "cold start"},
		{name: "guest restore", restore: true},
		{name: "rootfs-only snapshot cold boot", rootfsOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()}
			if tc.restore {
				req.Annotations = map[string]string{constants.MasterAnnotationPauseSnapshotID: "saved-pause"}
			}
			if tc.rootfsOnly {
				req.Annotations = map[string]string{constants.MasterAnnotationRuntimeSnapshotID: "saved-full", constants.MasterAnnotationRestoreRootfsOnly: "true"}
			}
			storageInfo, containerReq := hostDirStorage(), hostDirContainer()
			longID := strings.Repeat("v", 128)
			storageInfo.HostDirBackendInfos["readonly"].VolumeName = longID
			containerReq.VolumeMounts[0].Name = longID
			flowOpts := &workflow.CreateContext{ReqInfo: req, StorageInfo: storageInfo}
			devices := decodeVirtiofs(t, flowOpts, containerReq)
			tag, err := virtiofs.DeviceTag(longID)
			require.NoError(t, err)
			require.Equal(t, []string{tag, "writable"}, []string{devices[0].ID, devices[1].ID})
			for i, device := range devices {
				require.Equal(t, tc.restore, device.VirtioBackendFsConfig.RemapFilter)
				require.Equal(t, i == 0, device.VirtioBackendFsConfig.ReadOnly)
				require.Equal(t, containerReq.VolumeMounts[i].ContainerPath, device.Mounts[0].ContainerPath)
				require.Equal(t, i == 0, device.Mounts[0].ReadOnly)
			}
		})
	}
}

func TestVirtiofsSpecOptsIgnoresCallerDeviceTags(t *testing.T) {
	t.Parallel()
	flowOpts := &workflow.CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			InstanceType: cubebox.InstanceType_cubebox.String(),
			Annotations: map[string]string{
				"cubelet.runtime-volume-receipts":    `{"forged":{"tag":"forged","outcome":"published","binding":{"volume_id":"readonly"}}}`,
				"cubelet.runtime-volume-device-tags": `{"readonly":"forged"}`,
				constants.AnnotationVirtiofsVolumes:  `[{"id":"forged"}]`,
			},
		},
		StorageInfo: hostDirStorage(),
	}
	devices := decodeVirtiofs(t, flowOpts, hostDirContainer())
	require.Equal(t, []string{"readonly", "writable"}, []string{devices[0].ID, devices[1].ID})
}

func TestVirtiofsSpecOptsKeepsOrdinaryMultiSourcePlan(t *testing.T) {
	t.Parallel()
	storageInfo := hostDirStorage()
	storageInfo.HostDirBackendInfos["writable/source-b"] = &storage.HostDirBackendInfo{
		VolumeName: "writable", ShareDir: "/data/cubelet/hostdir/sandbox/rw",
		BindPath: "/data/cubelet/hostdir/sandbox/rw/source-b",
	}
	flowOpts := &workflow.CreateContext{
		ReqInfo:     &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
		StorageInfo: storageInfo,
	}
	opts, err := virtiofsSpecOpts(t.Context(), flowOpts, hostDirContainer())
	require.NoError(t, err)
	spec := applySpecOpts(t, t.Context(), opts)
	var devices []virtiofs.VirtiofsConfig
	require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofsVolumes]), &devices))
	require.Len(t, devices, 3)
	require.Equal(t, "writable", devices[1].ID)
	require.Equal(t, "writable", devices[2].ID)
}

func TestVirtiofsSpecOptsRejectsNormalizedDeviceCollision(t *testing.T) {
	t.Parallel()
	for _, longFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "long first", false: "short first"}[longFirst], func(t *testing.T) {
			t.Parallel()
			storageInfo, containerReq := hostDirStorage(), hostDirContainer()
			longIndex, shortIndex := 0, 1
			if !longFirst {
				longIndex, shortIndex = shortIndex, longIndex
			}
			longID, tag := strings.Repeat("a", 37), "v21ec055b38ce759cd4d0f477e9bdec2c"
			storageInfo.HostDirBackendInfos[containerReq.VolumeMounts[longIndex].Name].VolumeName = longID
			storageInfo.HostDirBackendInfos[containerReq.VolumeMounts[shortIndex].Name].VolumeName = tag
			containerReq.VolumeMounts[longIndex].Name = longID
			containerReq.VolumeMounts[shortIndex].Name = tag
			flow := &workflow.CreateContext{
				ReqInfo:     &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
				StorageInfo: storageInfo,
			}
			opts, err := virtiofsSpecOpts(t.Context(), flow, containerReq)
			require.ErrorContains(t, err, "duplicate virtiofs device ID")
			require.ErrorContains(t, err, tag)
			require.Nil(t, opts)
		})
	}
}

func TestCreateSandboxKeepsLegacyAndRuntimeVirtiofsAnnotations(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "cold start", true: "restart"}[restart], func(t *testing.T) {
			t.Parallel()
			storageInfo, containerReq := hostDirStorage(), hostDirContainer()
			longID, ordinaryTag := strings.Repeat("a", 37), "v21ec055b38ce759cd4d0f477e9bdec2c"
			storageInfo.HostDirBackendInfos["writable"].VolumeName = longID
			containerReq.VolumeMounts[1].Name = longID
			flow := &workflow.CreateContext{
				ReqInfo: &cubebox.RunCubeSandboxRequest{
					InstanceType: cubebox.InstanceType_cubebox.String(), Containers: []*cubebox.ContainerConfig{containerReq},
				},
				StorageInfo: storageInfo, IsRestart: restart,
			}
			sandbox := &cubeboxstore.CubeBox{
				Metadata: cubeboxstore.Metadata{ID: "virtiofs-compat"}, ContainersMap: &cubeboxstore.ContainersMap{},
			}
			sandbox.ContainersMap.AddContainer(&cubeboxstore.Container{Metadata: cubeboxstore.Metadata{ID: sandbox.ID, Config: containerReq}})
			ctx := cubeboxstore.WithCubeBox(t.Context(), sandbox)
			opts, err := newTestCubeboxPlugin(t).CreateSandbox(ctx, flow)
			require.NoError(t, err)
			spec := applySpecOpts(t, ctx, opts)
			var legacy, devices []virtiofs.VirtiofsConfig
			require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofs]), &legacy))
			require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofsVolumes]), &devices))
			require.Len(t, legacy, 2)
			require.ElementsMatch(t, []string{constants.PropagationVirtioRo, constants.PropagationVirtioRw}, []string{legacy[0].ID, legacy[1].ID})
			for _, channel := range legacy {
				require.NotEmpty(t, channel.VirtioBackendFsConfig.AllowedDirs)
				require.Equal(t, "/data/cubelet/hostdir/sandbox/rw", channel.VirtioBackendFsConfig.SharedDir)
			}
			require.Len(t, devices, 2)
			require.Equal(t, []string{"readonly", ordinaryTag}, []string{devices[0].ID, devices[1].ID})
		})
	}
}

func TestLegacyVirtiofsAnnotationsKeepTheChannelDevices(t *testing.T) {
	t.Parallel()

	flowOpts := &workflow.CreateContext{
		ReqInfo:     &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
		StorageInfo: hostDirStorage(),
	}
	opts, err := legacySandboxVirtiofsOpts(context.Background(), flowOpts, false)
	require.NoError(t, err)
	spec := applySpecOpts(t, context.Background(), opts)
	var devices []virtiofs.VirtiofsConfig
	require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofs]), &devices))
	require.Len(t, devices, 2)
	ids := []string{devices[0].ID, devices[1].ID}
	require.ElementsMatch(t, []string{constants.PropagationVirtioRo, constants.PropagationVirtioRw}, ids)
	require.Empty(t, spec.Annotations[constants.AnnotationPropagationMounts])
	require.Empty(t, spec.Annotations[constants.AnnotationVirtiofsVolumes])
}

func hostDirStorage() *storage.StorageInfo {
	const shareDir = "/data/cubelet/hostdir/sandbox/rw"
	return &storage.StorageInfo{
		HostDirBackendInfos: map[string]*storage.HostDirBackendInfo{
			"writable": {VolumeName: "writable", ShareDir: shareDir, BindPath: shareDir + "/writable"},
			"readonly": {VolumeName: "readonly", ShareDir: shareDir, BindPath: shareDir + "/readonly", ReadOnly: true},
		},
	}
}

func hostDirContainer() *cubebox.ContainerConfig {
	return &cubebox.ContainerConfig{VolumeMounts: []*cubebox.VolumeMounts{
		{Name: "readonly", ContainerPath: "/mnt/ro", Readonly: true},
		{Name: "writable", ContainerPath: "/mnt/rw"},
	}}
}

func decodeVirtiofs(t *testing.T, flowOpts *workflow.CreateContext, container *cubebox.ContainerConfig) []virtiofs.VirtiofsConfig {
	t.Helper()
	opts, err := virtiofsSpecOpts(context.Background(), flowOpts, container)
	require.NoError(t, err)
	spec := applySpecOpts(t, context.Background(), opts)
	var devices []virtiofs.VirtiofsConfig
	require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofsVolumes]), &devices))
	require.Len(t, devices, 2)
	return devices
}
