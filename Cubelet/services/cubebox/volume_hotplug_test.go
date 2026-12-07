// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestApplyVolumeBindingRecordsColdStart(t *testing.T) {
	var volumes []*cubebox.Volume
	var mounts []*cubebox.VolumeMounts
	annotations := map[string]string{}
	payload := hotplugVolumePayload{
		VolumeID:      "data",
		ContainerPath: "/data/vol",
		Driver:        "cos",
		PrivateData:   "secret",
	}
	changed, err := applyVolumeBinding(&volumes, &mounts, &annotations, payload)
	require.NoError(t, err)
	require.True(t, changed)
	complete, err := describeVolumeBinding(volumes, mounts, annotations, payload)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, "data", volumes[0].GetName())
	require.Equal(t, "/data/vol", mounts[0].GetContainerPath())
	require.Contains(t, annotations[cubebox.AnnotationPluginVolumeSources], `"driver":"cos"`)
	require.NotContains(t, annotations, "cube.virtiofs")

	changed, err = applyVolumeBinding(&volumes, &mounts, &annotations, payload)
	require.NoError(t, err)
	require.False(t, changed)
	require.Len(t, volumes, 1)
	require.Len(t, mounts, 1)

	conflict := payload
	conflict.ContainerPath = "/elsewhere"
	_, err = applyVolumeBinding(&volumes, &mounts, &annotations, conflict)
	require.Error(t, err)
	conflict = payload
	conflict.ReadOnly = true
	_, err = applyVolumeBinding(&volumes, &mounts, &annotations, conflict)
	require.Error(t, err)
}

func TestShimHotplugFailureKeepsTheShimCode(t *testing.T) {
	code, msg := shimHotplugFailure(fmt.Errorf("rpc error: %s: shared_dir is empty", capability.ErrCodeHotplugInvalidArgument))
	require.Equal(t, errorcode.ErrorCode_InvalidParamFormat, code)
	require.Contains(t, msg, capability.ErrCodeHotplugInvalidArgument)

	code, msg = shimHotplugFailure(fmt.Errorf("%s: sandbox not running", capability.ErrCodeHotplugNotRunning))
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, code)
	require.Contains(t, msg, "sandbox not running")

	code, _ = shimHotplugFailure(fmt.Errorf("%s: tag already shares", capability.ErrCodeHotplugConflict))
	require.Equal(t, errorcode.ErrorCode_Conflict, code)

	code, msg = shimHotplugFailure(fmt.Errorf("%s: agent mount virtiofs vol failed: busy", capability.ErrCodeHotplugMountFailed))
	require.Equal(t, errorcode.ErrorCode_GrpcError, code)
	require.Contains(t, msg, capability.ErrCodeHotplugMountFailed)

	code, _ = shimHotplugFailure(fmt.Errorf("dial unix /run/vc/vm/sb/shim-ext.sock: connection refused"))
	require.Equal(t, errorcode.ErrorCode_GrpcError, code)
}

func TestParseHotplugVolumePayload(t *testing.T) {
	payload, err := parseHotplugVolumePayload(map[string]string{
		cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"data","containerPath":"/data/vol","driver":"cos","privateData":"secret"}`,
	})
	require.NoError(t, err)
	require.Equal(t, "data", payload.VolumeID)
	require.Equal(t, "/data/vol", payload.ContainerPath)
	require.Equal(t, "cos", payload.Driver)

	_, err = parseHotplugVolumePayload(map[string]string{
		cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"a/b","containerPath":"/data","driver":"cos"}`,
	})
	require.Error(t, err)
	_, err = parseHotplugVolumePayload(nil)
	require.Error(t, err)
}
