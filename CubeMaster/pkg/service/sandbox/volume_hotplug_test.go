// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestMergeHotplugVolumeIntoColdStartSpec(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{Name: "sandbox"}},
	}
	require.NoError(t, mergeHotplugVolume(req, "data", "/data/vol", "cos", "secret", false))

	complete, err := hotplugSpecComplete(req, "data", "/data/vol", "cos", "secret", false)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, req.Volumes, 1)
	require.Equal(t, "data", req.Volumes[0].Name)
	require.Empty(t, req.Volumes[0].VolumeSource.PluginVolume)
	require.Len(t, req.Containers[0].VolumeMounts, 1)
	require.Equal(t, "/data/vol", req.Containers[0].VolumeMounts[0].GetContainerPath())
	require.False(t, req.Containers[0].VolumeMounts[0].GetReadonly())
	require.Contains(t, req.Annotations[AnnotationPluginVolumeSources], `"name":"data"`)
	require.Contains(t, req.Annotations[AnnotationPluginVolumeSources], `"driver":"cos"`)
	require.Contains(t, req.Annotations[AnnotationPluginVolumeMounts], `"container_path":"/data/vol"`)
	require.NotContains(t, req.Annotations, "cube.virtiofs")
	require.NotContains(t, req.Annotations, "cube.propagation.exec.mounts")

	require.NoError(t, mergeHotplugVolume(req, "data", "/data/vol", "cos", "secret", false))
	require.Len(t, req.Volumes, 1)
	require.Len(t, req.Containers[0].VolumeMounts, 1)

	err = mergeHotplugVolume(req, "data", "/elsewhere", "cos", "secret", false)
	require.Error(t, err)
	err = mergeHotplugVolume(req, "data", "/data/vol", "cos", "secret", true)
	require.Error(t, err)
}

func TestHotplugVolumeRejectsASecondContainer(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{Name: "a"}, {Name: "b"}},
	}
	err := mergeHotplugVolume(req, "data", "/data/vol", "cos", "", false)
	require.Error(t, err)
	require.Empty(t, req.Volumes)
}

func TestCopyResumePluginAnnotations(t *testing.T) {
	out := &cubeboxv1.RunCubeSandboxRequest{}
	createReq := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationPluginVolumeSources: `[{"name":"data","driver":"cos","private_data":"secret"}]`,
			AnnotationPluginVolumeMounts:  `[{"name":"data","container_path":"/data/vol"}]`,
		},
	}
	copyResumePluginAnnotations(out, createReq)
	require.Equal(t, createReq.Annotations[AnnotationPluginVolumeSources], out.Annotations[AnnotationPluginVolumeSources])
	require.Equal(t, createReq.Annotations[AnnotationPluginVolumeMounts], out.Annotations[AnnotationPluginVolumeMounts])

	out.Annotations[AnnotationPluginVolumeSources] = `[{"name":"kept","driver":"cos"}]`
	copyResumePluginAnnotations(out, createReq)
	require.Equal(t, `[{"name":"kept","driver":"cos"}]`, out.Annotations[AnnotationPluginVolumeSources])
}

func TestValidateMasterHotplugAllowsALongVolumeID(t *testing.T) {
	id := "volume-name-that-is-longer-than-thirty-six-bytes"
	require.Greater(t, len(id), 36)
	require.NoError(t, validateMasterHotplug(id, "/data/vol"))
	require.Error(t, validateMasterHotplug("a/b", "/data/vol"))
	require.Error(t, validateMasterHotplug("data", "relative"))
	require.Error(t, validateMasterHotplug("data", "/"))
}
