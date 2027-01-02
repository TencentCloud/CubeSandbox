// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	ec "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func boolRef(v bool) *bool       { return &v }
func stringRef(v string) *string { return &v }

// A network update replaces the egress policy only. Inbound settings are
// create-only: request values are ignored and the canonical spec keeps its
// create-time values, otherwise a private sandbox produces a public fork
// (GHSA-hrph-w9wm-p3hg).
func TestPersistSandboxNetworkSpecPreservesInboundSettings(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prev      *types.CubeNetworkConfig
		update    *types.CubeNetworkConfig
		wantAllow *bool
		wantMask  *string
	}{
		{
			name:      "egress-only update keeps private create-time settings",
			prev:      &types.CubeNetworkConfig{AllowPublicTraffic: boolRef(false), MaskRequestHost: stringRef("localhost:${PORT}"), AllowOut: []string{"old.example.com"}},
			update:    &types.CubeNetworkConfig{DenyOut: []string{"203.0.113.7/32"}},
			wantAllow: boolRef(false),
			wantMask:  stringRef("localhost:${PORT}"),
		},
		{
			name:      "explicit inbound values ignored",
			prev:      &types.CubeNetworkConfig{AllowPublicTraffic: boolRef(false), MaskRequestHost: stringRef("localhost:${PORT}")},
			update:    &types.CubeNetworkConfig{AllowPublicTraffic: boolRef(true), MaskRequestHost: stringRef("other.example")},
			wantAllow: boolRef(false),
			wantMask:  stringRef("localhost:${PORT}"),
		},
		{
			name:   "no create-time setting stays at the default",
			prev:   &types.CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}},
			update: &types.CubeNetworkConfig{AllowPublicTraffic: boolRef(false), DenyOut: []string{"203.0.113.7/32"}},
		},
		{
			name:   "nil create-time config stays at the default",
			prev:   nil,
			update: &types.CubeNetworkConfig{AllowPublicTraffic: boolRef(false)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			var stored *types.CreateCubeSandboxReq
			p.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				return &types.CreateCubeSandboxReq{CubeNetworkConfig: tc.prev}, nil
			})
			p.ApplyFunc(sandboxspec.Put, func(_ context.Context, _ string, req *types.CreateCubeSandboxReq, _ sandboxspec.PutOptions) error {
				stored = req
				return nil
			})

			req := &types.UpdateNetworkRequest{SandboxID: "sb-private", CubeNetworkConfig: tc.update}
			before := tc.update.DeepCopy()
			persistSandboxNetworkSpec(context.Background(), req, "10.0.0.1")

			require.NotNil(t, stored)
			got := stored.CubeNetworkConfig
			require.NotNil(t, got)
			require.Equal(t, tc.wantAllow, got.AllowPublicTraffic)
			require.Equal(t, tc.wantMask, got.MaskRequestHost)
			require.Equal(t, before, tc.update, "the update request must not be modified")
			require.Equal(t, before.AllowInternetAccess, got.AllowInternetAccess)
			require.Equal(t, before.AllowOut, got.AllowOut)
			require.Equal(t, before.DenyOut, got.DenyOut)
			require.Equal(t, before.Rules, got.Rules)
			require.Equal(t, before.RulesPresent, got.RulesPresent)
		})
	}
}

func TestPersistSandboxNetworkSpecWithoutStoredSpec(t *testing.T) {
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return nil, sandboxspec.ErrSandboxSpecNotFound
	})
	puts := 0
	p.ApplyFunc(sandboxspec.Put, func(context.Context, string, *types.CreateCubeSandboxReq, sandboxspec.PutOptions) error {
		puts++
		return nil
	})
	persistSandboxNetworkSpec(context.Background(), &types.UpdateNetworkRequest{
		SandboxID: "sb-missing", CubeNetworkConfig: &types.CubeNetworkConfig{},
	}, "10.0.0.1")
	require.Zero(t, puts)
}

// TestUpdateNetworkKeepsPrivateForkPrivate walks the reported advisory
// scenario end to end: a private sandbox gets an egress-only update, then a
// fork is created from the persisted spec. The running route must not be
// rewritten and the copy must stay private with its own traffic token.
func TestUpdateNetworkKeepsPrivateForkPrivate(t *testing.T) {
	const (
		sandboxID = "sb-private"
		mask      = "localhost:${PORT}"
	)
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)

	spec := &types.CreateCubeSandboxReq{CubeNetworkConfig: &types.CubeNetworkConfig{
		AllowPublicTraffic: boolRef(false),
		MaskRequestHost:    stringRef(mask),
		AllowOut:           []string{"old.example.com"},
	}}
	var stored *types.CreateCubeSandboxReq
	p.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return spec, nil
	})
	p.ApplyFunc(sandboxspec.Put, func(_ context.Context, _ string, req *types.CreateCubeSandboxReq, _ sandboxspec.PutOptions) error {
		stored = req
		return nil
	})
	p.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	p.ApplyFunc(normalizeSandboxIDInReq, func(context.Context, *string) *types.Ret { return nil })
	p.ApplyFunc(resolveSandboxHostAuthoritative, func(context.Context, string) (string, string, hostSource) {
		return "node-a", "10.0.0.1", hostSourceRoute
	})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(string) string { return "10.0.0.1:1" })
	var nodeReq *cubebox.UpdateCubeSandboxRequest
	p.ApplyFunc(cubelet.Update, func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
		nodeReq = req
		return &cubebox.UpdateCubeSandboxResponse{Ret: &ec.Ret{RetCode: ec.ErrorCode_Success}}, nil
	})
	var written []*proxytypes.SandboxProxyMap
	origSet := setSandboxProxyMapFn
	t.Cleanup(func() { setSandboxProxyMapFn = origSet })
	setSandboxProxyMapFn = func(_ context.Context, proxy *proxytypes.SandboxProxyMap) error {
		copied := *proxy
		written = append(written, &copied)
		return nil
	}
	buffer := lifecycleBuffer(t)

	rsp := UpdateNetwork(context.Background(), &types.UpdateNetworkRequest{
		SandboxID: sandboxID, InstanceType: "cubebox",
		CubeNetworkConfig: &types.CubeNetworkConfig{DenyOut: []string{"203.0.113.7/32"}},
	})
	require.Equal(t, 200, rsp.Ret.RetCode)
	require.NotNil(t, nodeReq)
	require.Equal(t, []string{"203.0.113.7/32"}, nodeReq.GetCubeNetworkConfig().GetDenyOut())
	require.NotNil(t, stored)
	require.Equal(t, boolRef(false), stored.CubeNetworkConfig.AllowPublicTraffic)
	require.Equal(t, stringRef(mask), stored.CubeNetworkConfig.MaskRequestHost)
	require.Empty(t, stored.CubeNetworkConfig.AllowOut, "egress policy is a full replacement")
	require.Equal(t, []string{"203.0.113.7/32"}, stored.CubeNetworkConfig.DenyOut)
	require.Empty(t, written, "an egress update must not rewrite the running route")
	data := readUpdateDestroyEvent(t, buffer)["event_data"].(map[string]any)
	require.Contains(t, data, "network_egress")

	// A fork replays the persisted spec through the normal create path.
	fork := &createSandboxContext{
		ctx:        withCreateOriginRequest(context.Background(), stored),
		selectHost: &node.Node{InsID: "node-a", IP: "10.0.0.1"},
		masterRsp:  &types.CreateCubeSandboxRes{SandboxID: "sb-fork", SandboxIP: "192.168.0.3"},
		cubeletReq: &cubebox.RunCubeSandboxRequest{InstanceType: "cubebox"},
	}
	require.NoError(t, fork.setProxyToRedis())
	require.Len(t, written, 1)
	forkRoute := written[0]
	require.False(t, forkRoute.AllowPublicTraffic)
	require.Equal(t, mask, forkRoute.MaskRequestHost)
	require.Regexp(t, "^[0-9a-f]{64}$", forkRoute.TrafficAccessToken)
	require.Equal(t, forkRoute.TrafficAccessToken, fork.masterRsp.TrafficAccessToken)

	gate := map[string]string{"AllowPublicTraffic": "false", "TrafficAccessToken": forkRoute.TrafficAccessToken}
	require.False(t, canWakeWithToken(gate, ""), "a tokenless request must be rejected")
	require.True(t, canWakeWithToken(gate, forkRoute.TrafficAccessToken))
}
