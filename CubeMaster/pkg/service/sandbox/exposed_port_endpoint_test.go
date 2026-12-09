// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

func TestResolveExposedPortEndpoint(t *testing.T) {
	t.Run("always resolves host port", func(t *testing.T) {
		proxyMap := &proxytypes.SandboxProxyMap{
			HostIP:    "10.0.0.1",
			SandboxIP: "192.168.0.2",
			ContainerToHostPorts: map[string]string{
				"8080": "32000",
			},
		}

		endpoint, err := ResolveExposedPortEndpoint(proxyMap, 8080)
		if !assert.NoError(t, err) {
			return
		}
		assert.Equal(t, ExposedPortModeHostPort, endpoint.Mode)
		assert.Equal(t, "10.0.0.1:32000", endpoint.Address)
		assert.Equal(t, "10.0.0.1", endpoint.HostIP)
		assert.Equal(t, int32(32000), endpoint.HostPort)
	})

	t.Run("succeeds without sandbox ip", func(t *testing.T) {
		proxyMap := &proxytypes.SandboxProxyMap{
			HostIP: "10.0.0.1",
			ContainerToHostPorts: map[string]string{
				"8080": "32000",
			},
		}

		endpoint, err := ResolveExposedPortEndpoint(proxyMap, 8080)
		if !assert.NoError(t, err) {
			return
		}
		assert.Equal(t, ExposedPortModeHostPort, endpoint.Mode)
		assert.Equal(t, "10.0.0.1:32000", endpoint.Address)
		assert.Equal(t, int32(32000), endpoint.HostPort)
	})

	t.Run("route without dial fields has no endpoint", func(t *testing.T) {
		// A paused or displaced sandbox keeps only identity fields.
		proxyMap := &proxytypes.SandboxProxyMap{HostIP: "10.0.0.1"}

		_, err := ResolveExposedPortEndpoint(proxyMap, 8080)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "container port 8080 has no endpoint")
		}
	})

	t.Run("missing host port mapping fails", func(t *testing.T) {
		proxyMap := &proxytypes.SandboxProxyMap{
			HostIP:    "10.0.0.1",
			SandboxIP: "192.168.0.2",
			ContainerToHostPorts: map[string]string{
				"49983": "32001",
			},
		}

		_, err := ResolveExposedPortEndpoint(proxyMap, 8080)
		if !assert.Error(t, err) {
			return
		}
		assert.Contains(t, err.Error(), "host port mapping")
	})
}
