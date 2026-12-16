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
			require.NotNil(t, devices[0].VirtioBackendFsConfig.Xattr)
			require.False(t, *devices[0].VirtioBackendFsConfig.Xattr)
			require.NotNil(t, devices[0].VirtioBackendFsConfig.KillprivV2)
			require.False(t, *devices[0].VirtioBackendFsConfig.KillprivV2)
			require.Equal(t, constants.VirtiofsCacheAuto, devices[0].VirtioBackendFsConfig.Cache)
			require.False(t, devices[0].VirtioBackendFsConfig.Writeback)
			require.False(t, devices[1].VirtioBackendFsConfig.Writeback)
			require.NotNil(t, devices[0].VirtioBackendFsConfig.NoReaddirplus)
			require.False(t, *devices[0].VirtioBackendFsConfig.NoReaddirplus)
			require.Zero(t, devices[0].VirtioBackendFsConfig.ThreadPoolSize)
			require.Nil(t, devices[0].RateLimiter)
		})
	}
}

func TestVirtiofsSpecOptsAppliesVirtiofsConfig(t *testing.T) {
	t.Parallel()

	flowOpts := &workflow.CreateContext{
		ReqInfo:     &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
		StorageInfo: hostDirStorage(),
	}
	opts, err := virtiofsSpecOptsWithConfig(context.Background(), flowOpts, hostDirContainer(), storage.VirtiofsOptions{
		ThreadPoolSize: 2,
		Cache:          constants.VirtiofsCacheNone,
		CacheName:      "none",
		Writeback:      true,
		NoReaddirplus:  true,
		Xattr:          true,
	})
	require.NoError(t, err)
	spec := applySpecOpts(t, context.Background(), opts)
	var devices []virtiofs.VirtiofsConfig
	require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationVirtiofsVolumes]), &devices))
	require.Len(t, devices, 2)

	// readonly device: writeback stays false, xattr+killpriv_v2 both true.
	require.True(t, *devices[0].VirtioBackendFsConfig.Xattr)
	require.True(t, *devices[0].VirtioBackendFsConfig.KillprivV2)
	require.False(t, devices[0].VirtioBackendFsConfig.Writeback)
	require.True(t, *devices[0].VirtioBackendFsConfig.NoReaddirplus)
	require.Equal(t, constants.VirtiofsCacheNone, devices[0].VirtioBackendFsConfig.Cache)
	require.Equal(t, 2, devices[0].VirtioBackendFsConfig.ThreadPoolSize)

	// writable device: writeback is propagated, xattr+killpriv_v2 both true.
	require.True(t, *devices[1].VirtioBackendFsConfig.Xattr)
	require.True(t, *devices[1].VirtioBackendFsConfig.KillprivV2)
	require.True(t, devices[1].VirtioBackendFsConfig.Writeback)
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

func TestVirtiofsDeviceTag(t *testing.T) {
	t.Parallel()

	got, err := virtiofsDeviceTag("hostdir-0")
	require.NoError(t, err)
	require.Equal(t, "hostdir-0", got)

	uuid := "123e4567-e89b-12d3-a456-426614174000"
	require.Equal(t, 36, len(uuid))
	got, err = virtiofsDeviceTag(uuid)
	require.NoError(t, err)
	require.Equal(t, uuid, got)

	long := strings.Repeat("a", 37)
	got, err = virtiofsDeviceTag(long)
	require.NoError(t, err)
	require.Equal(t, "v21ec055b38ce759cd4d0f477e9bdec2c", got)
	require.LessOrEqual(t, len(got), virtiofsTagMaxLen)
	again, err := virtiofsDeviceTag(long)
	require.NoError(t, err)
	require.Equal(t, got, again)

	_, err = virtiofsDeviceTag("a/b")
	require.Error(t, err)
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
