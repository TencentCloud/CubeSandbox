// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// decorateSandboxInfo must resolve the host_port endpoint whenever the
// request carries no caller host IP (no X-Cube-Caller-Host-IP header and no
// remote address in ctx). CubeAPI relies on this: it forwards container_port
// but never the caller address, so same-node sandboxes also get the
// hostIP:hostPort form (reachable via CubeVS hairpin).
func TestDecorateSandboxInfoExposedPortWithoutCallerIP(t *testing.T) {
	const sandboxID = "sb-exposed-port-no-caller"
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

	newInfo := func() (*types.GetCubeSandboxReq, *types.GetCubeSandboxRes) {
		req := &types.GetCubeSandboxReq{SandboxID: sandboxID, ContainerPort: 8080}
		rsp := &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID}}}
		return req, rsp
	}

	t.Run("no caller host in ctx resolves host port", func(t *testing.T) {
		req, rsp := newInfo()
		require.NoError(t, decorateSandboxInfo(context.Background(), req, rsp))
		item := rsp.Data[0]
		assert.Equal(t, ExposedPortModeHostPort, item.ExposedPortMode)
		assert.Equal(t, "10.0.0.1:32000", item.ExposedPortEndpoint)
		assert.Equal(t, int32(32000), item.ExposedPortHostPort)
		assert.Equal(t, "10.0.0.1", item.HostIP)
		assert.Equal(t, "192.168.0.2", item.SandboxIP)
		assert.Equal(t, int32(8080), item.RequestedContainerPort)
	})

	t.Run("unspecified sentinel forces host port despite topology", func(t *testing.T) {
		req, rsp := newInfo()
		ctx := constants.WithHostIP(context.Background(), "0.0.0.0")
		require.NoError(t, decorateSandboxInfo(ctx, req, rsp))
		item := rsp.Data[0]
		assert.Equal(t, ExposedPortModeHostPort, item.ExposedPortMode)
		assert.Equal(t, "10.0.0.1:32000", item.ExposedPortEndpoint)
		assert.Equal(t, int32(32000), item.ExposedPortHostPort)
	})

	t.Run("same-node caller host still selects tap ip as control", func(t *testing.T) {
		req, rsp := newInfo()
		ctx := constants.WithHostIP(context.Background(), "10.0.0.1")
		require.NoError(t, decorateSandboxInfo(ctx, req, rsp))
		item := rsp.Data[0]
		assert.Equal(t, ExposedPortModeTapIP, item.ExposedPortMode)
		assert.Equal(t, "192.168.0.2:8080", item.ExposedPortEndpoint)
		assert.Equal(t, int32(0), item.ExposedPortHostPort)
	})
}
func TestDecorateSandboxInfoExposedPortUnavailableWithoutDialFields(t *testing.T) {
	const sandboxID = "sb-exposed-port-displaced"
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: "10.0.0.1"}, true
	})

	req := &types.GetCubeSandboxReq{SandboxID: sandboxID, ContainerPort: 8080}
	rsp := &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID}}}
	require.NoError(t, decorateSandboxInfo(context.Background(), req, rsp))
	item := rsp.Data[0]
	assert.Equal(t, ExposedPortUnavailable, item.ExposedPortUnavailableReason)
	assert.Empty(t, item.ExposedPortEndpoint)
	assert.Equal(t, int32(8080), item.RequestedContainerPort)
}

func TestMarkPausedExposedPort(t *testing.T) {
	const sandboxID = "sb-exposed-port-paused"
	paused := int32(cubebox.ContainerState_CONTAINER_PAUSED)
	unknown := int32(cubebox.ContainerState_CONTAINER_UNKNOWN)

	run := func(t *testing.T, annotations map[string]string, specErr error, status int32, port int32) (*types.SandboxData, error) {
		t.Helper()
		patches := gomonkey.NewPatches()
		t.Cleanup(patches.Reset)
		patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
			if specErr != nil {
				return nil, specErr
			}
			return &types.CreateCubeSandboxReq{Annotations: annotations}, nil
		})
		req := &types.GetCubeSandboxReq{SandboxID: sandboxID, ContainerPort: port}
		rsp := &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID, Status: status}}}
		err := markPausedExposedPort(context.Background(), req, rsp)
		return rsp.Data[0], err
	}

	t.Run("exposed port of a paused sandbox is unavailable", func(t *testing.T) {
		item, err := run(t, map[string]string{constants.AnnotationsExposedPort: "8080:49983"}, nil, paused, 8080)
		require.NoError(t, err)
		assert.Equal(t, ExposedPortUnavailablePaused, item.ExposedPortUnavailableReason)
		assert.Empty(t, item.ExposedPortEndpoint)
		assert.Equal(t, int32(8080), item.RequestedContainerPort)
	})

	t.Run("port the spec does not expose is still an error", func(t *testing.T) {
		_, err := run(t, map[string]string{constants.AnnotationsExposedPort: "8080:49983"}, nil, paused, 9000)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "container port 9000 is not exposed")
	})

	t.Run("missing spec does not turn a paused sandbox into an error", func(t *testing.T) {
		item, err := run(t, nil, errors.New("spec store down"), paused, 8080)
		require.NoError(t, err)
		assert.Equal(t, ExposedPortUnavailablePaused, item.ExposedPortUnavailableReason)
	})

	t.Run("failed pause view reports unavailable", func(t *testing.T) {
		item, err := run(t, map[string]string{constants.AnnotationsExposedPort: "8080"}, nil, unknown, 8080)
		require.NoError(t, err)
		assert.Equal(t, ExposedPortUnavailable, item.ExposedPortUnavailableReason)
	})

	t.Run("plain info lookup is untouched", func(t *testing.T) {
		item, err := run(t, nil, nil, paused, 0)
		require.NoError(t, err)
		assert.Empty(t, item.ExposedPortUnavailableReason)
	})
}

// A spec without com.exposed_ports is normal for deployments relying on
// CubeletConf.ExposedPortList. specExposesPort must mirror the create-time
// fallback so a port the sandbox really exposed is not reported as unexposed.
func TestSpecExposesPortFallsBackToConfigList(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	cfg := &config.Config{CubeletConf: &config.CubeletConf{EnableExposedPort: true, ExposedPortList: []string{"8080", "49983"}}}
	patches.ApplyFunc(config.GetConfig, func() *config.Config { return cfg })

	spec := &types.CreateCubeSandboxReq{Annotations: map[string]string{}}
	exposed, known := specExposesPort(spec, 8080)
	assert.True(t, exposed)
	assert.True(t, known)
	exposed, known = specExposesPort(spec, 9999)
	assert.False(t, exposed)
	assert.True(t, known)
	// An explicit annotation still wins over the config list.
	spec.Annotations[constants.AnnotationsExposedPort] = "49983"
	exposed, known = specExposesPort(spec, 8080)
	assert.False(t, exposed)
	assert.True(t, known)
	// Only an unreadable spec is truly unknown.
	exposed, known = specExposesPort(nil, 8080)
	assert.False(t, exposed)
	assert.False(t, known)
}

// getExposedPorts exposes nothing while EnableExposedPort is off, whatever the
// annotation or ExposedPortList say, so every port must keep its 404.
func TestSpecExposesPortHonoursEnableExposedPort(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	cfg := &config.Config{CubeletConf: &config.CubeletConf{ExposedPortList: []string{"8080"}}}
	patches.ApplyFunc(config.GetConfig, func() *config.Config { return cfg })

	for _, annotations := range []map[string]string{{}, {constants.AnnotationsExposedPort: "8080"}} {
		exposed, known := specExposesPort(&types.CreateCubeSandboxReq{Annotations: annotations}, 8080)
		assert.False(t, exposed, "annotations=%v", annotations)
		assert.True(t, known, "annotations=%v", annotations)
	}
}

// A Config without CubeletConf must not panic the exposed-port API.
func TestSpecExposesPortWithoutCubeletConf(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config { return &config.Config{} })

	for _, annotations := range []map[string]string{{}, {constants.AnnotationsExposedPort: "8080"}} {
		exposed, known := specExposesPort(&types.CreateCubeSandboxReq{Annotations: annotations}, 8080)
		assert.False(t, exposed, "annotations=%v", annotations)
		assert.False(t, known, "annotations=%v", annotations)
	}
}

// When the route lost its dial fields, an unexposed port must keep the 404
// path instead of being reported as 200/available=false.
func TestDecorateSandboxInfoUnexposedPortOnStrippedRoute(t *testing.T) {
	const sandboxID = "sb-stripped-port"
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(_ context.Context, _ string) (*basetypes.SandboxProxyMap, bool) {
		// All dial fields gone: ResolveExposedPortEndpoint returns unavailable.
		return &basetypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: "10.0.0.1"}, true
	})
	patches.ApplyFunc(sandboxspec.Get, func(_ context.Context, _ string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{Annotations: map[string]string{
			constants.AnnotationsExposedPort: "8080",
		}}, nil
	})

	req := &types.GetCubeSandboxReq{SandboxID: sandboxID, ContainerPort: 9999}
	rsp := &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID}}}
	err := decorateSandboxInfo(context.Background(), req, rsp)
	require.Error(t, err, "unexposed port on a stripped route must not be 200/available=false")

	// An exposed port still gets the additive 200/available=false answer.
	req.ContainerPort = 8080
	rsp = &types.GetCubeSandboxRes{Data: []*types.SandboxData{{SandboxID: sandboxID}}}
	require.NoError(t, decorateSandboxInfo(context.Background(), req, rsp))
	assert.Equal(t, ExposedPortUnavailable, rsp.Data[0].ExposedPortUnavailableReason)
}
