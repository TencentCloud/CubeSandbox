// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// decorateSandboxInfo always resolves the exposed port in host_port form
// (hostIP:hostPort), regardless of deployment topology.
func TestDecorateSandboxInfoExposedPort(t *testing.T) {
	const sandboxID = "sb-exposed-port"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(_ context.Context, got string) (*basetypes.SandboxProxyMap, bool) {
		require.Equal(t, sandboxID, got)
		return &basetypes.SandboxProxyMap{
			SandboxID: sandboxID,
			HostIP:    "10.0.0.1",
			SandboxIP: "192.168.0.2",
			ContainerToHostPorts: map[string]string{
				"8080": "32000",
			},
		}, true
	})

	req := &types.GetCubeSandboxReq{SandboxID: sandboxID, ContainerPort: 8080}
	rsp := &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID}}}
	require.NoError(t, decorateSandboxInfo(context.Background(), req, rsp))
	item := rsp.Data[0]
	assert.Equal(t, ExposedPortModeHostPort, item.ExposedPortMode)
	assert.Equal(t, "10.0.0.1:32000", item.ExposedPortEndpoint)
	assert.Equal(t, int32(32000), item.ExposedPortHostPort)
	assert.Equal(t, "10.0.0.1", item.HostIP)
	assert.Equal(t, "192.168.0.2", item.SandboxIP)
	assert.Equal(t, int32(8080), item.RequestedContainerPort)
}

// A route without dial fields (paused or displaced sandbox) must not hand out
// an address, and must fail with a port error CubeAPI answers with 404.
func TestDecorateSandboxInfoExposedPortWithoutDialFields(t *testing.T) {
	const sandboxID = "sb-exposed-port-stripped"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: "10.0.0.1"}, true
	})

	req := &types.GetCubeSandboxReq{SandboxID: sandboxID, ContainerPort: 8080}
	rsp := &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID}}}
	err := decorateSandboxInfo(context.Background(), req, rsp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "container port 8080 has no endpoint")
	assert.Empty(t, rsp.Data[0].ExposedPortEndpoint)
}
