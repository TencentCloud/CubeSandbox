// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestSetProxyToRedisPropagatesMaskRequestHost(t *testing.T) {
	originalSet := setSandboxProxyMapFn
	defer func() { setSandboxProxyMapFn = originalSet }()

	var stored *proxytypes.SandboxProxyMap
	setSandboxProxyMapFn = func(_ context.Context, proxy *proxytypes.SandboxProxyMap) error {
		stored = proxy
		return nil
	}

	mask := "localhost:${PORT}"
	ctx := withCreateOriginRequest(context.Background(), &sandboxtypes.CreateCubeSandboxReq{
		CubeNetworkConfig: &sandboxtypes.CubeNetworkConfig{
			MaskRequestHost: &mask,
		},
	})
	createCtx := &createSandboxContext{
		ctx:        ctx,
		selectHost: &node.Node{InsID: "node-1", IP: "10.0.0.1"},
		masterRsp: &sandboxtypes.CreateCubeSandboxRes{
			SandboxID: "sandbox-1",
			SandboxIP: "192.168.0.2",
		},
		cubeletReq: &cubebox.RunCubeSandboxRequest{
			InstanceType: cubebox.InstanceType_cubebox.String(),
		},
	}

	if err := createCtx.setProxyToRedis(); err != nil {
		t.Fatalf("setProxyToRedis failed: %v", err)
	}
	if stored == nil {
		t.Fatal("expected proxy metadata to be stored")
	}
	if stored.MaskRequestHost != mask {
		t.Fatalf("MaskRequestHost=%q, want %q", stored.MaskRequestHost, mask)
	}
}

// TestSetProxyToRedisPublishesOnlyForRebuilds covers the invalidation contract:
// a fresh ID is cached nowhere, while an evacuation replay or a desired ID
// reuses an ID peers may still route to the failed source.
func TestSetProxyToRedisPublishesOnlyForRebuilds(t *testing.T) {
	originalSet, originalPublish := setSandboxProxyMapFn, publishSandboxRouteInvalidateFn
	defer func() {
		setSandboxProxyMapFn, publishSandboxRouteInvalidateFn = originalSet, originalPublish
	}()
	setSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error { return nil }

	cases := []struct {
		name        string
		ctx         context.Context
		annotations map[string]string
		want        int
	}{
		{name: "new create", ctx: context.Background()},
		{name: "evacuation replay", ctx: withEvacuationReplay(context.Background()), want: 1},
		{name: "desired id", ctx: context.Background(), annotations: map[string]string{
			constants.CubeAnnotationDesiredSandboxID: "sb-desired",
		}, want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			published := 0
			publishSandboxRouteInvalidateFn = func(context.Context, string) { published++ }
			createCtx := &createSandboxContext{
				ctx:        tc.ctx,
				selectHost: &node.Node{InsID: "node-1", IP: "10.0.0.1"},
				masterRsp: &sandboxtypes.CreateCubeSandboxRes{
					SandboxID: "sandbox-1",
					SandboxIP: "192.168.0.2",
				},
				cubeletReq: &cubebox.RunCubeSandboxRequest{
					InstanceType: cubebox.InstanceType_cubebox.String(),
					Annotations:  tc.annotations,
				},
			}
			if err := createCtx.setProxyToRedis(); err != nil {
				t.Fatalf("setProxyToRedis failed: %v", err)
			}
			if published != tc.want {
				t.Fatalf("published=%d, want %d", published, tc.want)
			}
		})
	}
}
