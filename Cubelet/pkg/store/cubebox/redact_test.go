// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestCubeBoxRedactForLog(t *testing.T) {
	require.Nil(t, (*CubeBox)(nil).RedactForLog())

	box := &CubeBox{
		Metadata: Metadata{
			ID:        "sb-1",
			SandboxID: "sb-1",
			Annotations: map[string]string{
				cubeboxv1.AnnotationPluginVolumeSources:  `[{"name":"data","driver":"s3","private_data":"secret-pd"}]`,
				cubeboxv1.AnnotationRuntimeVolumeHotplug: `{"volumeID":"data","containerPath":"/data/vol","driver":"s3","privateData":"secret-hp"}`,
			},
		},
		IP: "192.168.1.2",
	}
	require.NoError(t, box.SetOriginalRequest(&cubeboxv1.RunCubeSandboxRequest{
		Annotations: map[string]string{
			cubeboxv1.AnnotationPluginVolumeSources: `[{"name":"data","driver":"s3","private_data":"secret-orig"}]`,
		},
	}))

	redacted := box.RedactForLog()
	logged := log.WithJsonValue(redacted)
	require.NotContains(t, logged, "secret-pd")
	require.NotContains(t, logged, "secret-hp")
	require.NotContains(t, logged, "secret-orig")
	require.NotContains(t, logged, "private_data")
	require.NotContains(t, logged, "privateData")
	require.Empty(t, redacted.OriginalRequest)
	require.Contains(t, logged, `\"driver\":\"s3\"`)
	require.Contains(t, logged, "192.168.1.2")

	// Original CubeBox must stay intact.
	require.Contains(t, box.Annotations[cubeboxv1.AnnotationPluginVolumeSources], "secret-pd")
	require.NotEmpty(t, box.OriginalRequest)
}
