// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"testing"

	"github.com/stretchr/testify/require"

	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestVolumeIDsDedupesAnnotationsAndVolumes(t *testing.T) {
	spec := &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{},
		Annotations: map[string]string{
			"plugin-volume-mounts": `[{"name":"vol-b"},{"name":"vol-a"},{"name":""}]`,
		},
		Volumes: []*sandboxtypes.Volume{
			{Name: "vol-a"},
			{Name: "vol-c", VolumeSource: &sandboxtypes.VolumeSource{PluginVolume: &sandboxtypes.PluginVolumeSource{}}},
			{Name: "host-dir", VolumeSource: &sandboxtypes.VolumeSource{HostDirVolumeSources: &sandboxtypes.HostDirVolumeSources{}}},
			nil,
		},
	}
	require.Equal(t, []string{"vol-a", "vol-b", "vol-c"}, VolumeIDs(spec))
	require.Nil(t, VolumeIDs(nil))
}

func TestVolumeIDsIgnoresMalformedAnnotations(t *testing.T) {
	spec := &sandboxtypes.CreateCubeSandboxReq{
		Request:     &sandboxtypes.Request{},
		Annotations: map[string]string{"plugin-volume-mounts": "{"},
	}
	require.Empty(t, VolumeIDs(spec))
}
