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

	audit := "metadata"
	bearerFmt := "Bearer ${SECRET}"
	box := &CubeBox{
		Metadata: Metadata{
			ID:        "sb-1",
			SandboxID: "sb-1",
			Annotations: map[string]string{
				cubeboxv1.AnnotationPluginVolumeSources:  `[{"name":"data","driver":"s3","private_data":"secret-pd"}]`,
				cubeboxv1.AnnotationRuntimeVolumeHotplug: `{"volumeID":"data","containerPath":"/data/vol","driver":"s3","privateData":"secret-hp"}`,
			},
		},
		IP:      "192.168.1.2",
		Volumes: []*cubeboxv1.Volume{{Name: "data"}},
		CubeNetworkConfig: &cubeboxv1.CubeNetworkConfig{
			Rules: []*cubeboxv1.EgressRule{{
				Name: "allow-api",
				Action: &cubeboxv1.EgressRuleAction{
					Allow: true,
					Audit: &audit,
					Inject: []*cubeboxv1.EgressRuleInject{{
						Header: "X-API-Key",
						Secret: "egress-inject-secret-xyz",
						Format: &bearerFmt,
					}},
				},
			}},
		},
	}
	container := &Container{Metadata: Metadata{
		ID: "ctr",
		Config: &cubeboxv1.ContainerConfig{
			VolumeMounts: []*cubeboxv1.VolumeMounts{{Name: "data", ContainerPath: "/data"}},
		},
	}, IsPod: true}
	require.NoError(t, container.SetOriginalRequest(&cubeboxv1.RunCubeSandboxRequest{RequestID: "container-create"}))
	box.AddContainer(container)
	box.Containers = map[string]*Container{container.ID: container}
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
	require.NotContains(t, logged, "egress-inject-secret-xyz")
	require.Contains(t, logged, "***REDACTED***")
	require.Contains(t, logged, "X-API-Key")
	require.NotContains(t, logged, "private_data")
	require.NotContains(t, logged, "privateData")
	require.Empty(t, redacted.OriginalRequest)
	require.Contains(t, logged, `\"driver\":\"s3\"`)
	require.Contains(t, logged, "192.168.1.2")
	// Only the sandbox's original request is omitted, as before.
	require.Equal(t, container.OriginalRequest, redacted.FirstContainer().OriginalRequest)
	require.NotEmpty(t, redacted.FirstContainer().OriginalRequest)
	require.NotSame(t, container.Config, redacted.Containers[container.ID].Config)
	redacted.Volumes[0].Name = "changed"
	redacted.FirstContainer().Config.VolumeMounts[0].ContainerPath = "/changed"
	require.Equal(t, "data", box.Volumes[0].Name)
	require.Equal(t, "/data", container.Config.VolumeMounts[0].ContainerPath)

	// Original CubeBox must stay intact.
	require.Contains(t, box.Annotations[cubeboxv1.AnnotationPluginVolumeSources], "secret-pd")
	require.Equal(t, "egress-inject-secret-xyz", box.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
	require.NotEmpty(t, box.OriginalRequest)
}
