// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func evacuationTestRedis(t *testing.T, p *gomonkey.Patches) *miniredis.Miniredis {
	t.Helper()
	t.Cleanup(localcache.ResetNodeCacheForTest())
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	mr := miniredis.RunT(t)
	wrapper := wrapredis.GetRedisConnPoolWrap("evacuation-test", &config.RedisConf{
		Nodes: mr.Addr(), MaxRetry: 1,
	})
	t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })
	p.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })
	return mr
}

func TestEvacuationProxyRedisPreservesPrivatePolicy(t *testing.T) {
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	mr := evacuationTestRedis(t, p)
	stubRouteInvalidationPublish(t)
	const id = "redis-evacuation-policy"
	key := rediskey.SandboxProxy(id)
	create := &createSandboxContext{
		ctx:        withEvacuationReplay(t.Context()), // a legacy spec without network fields
		selectHost: &node.Node{InsID: "target", IP: "10.0.0.2"},
		masterRsp:  &sandboxtypes.CreateCubeSandboxRes{SandboxID: id, SandboxIP: "192.168.0.3"},
		cubeletReq: &cubebox.RunCubeSandboxRequest{InstanceType: "cubebox"},
	}
	// The source route may already have lost its dial fields, but it still
	// supplies access policy and the traffic token.
	mr.HSet(key, "HostID", "source", "HostIP", "10.0.0.1", "CreatedAt", "123",
		"AllowPublicTraffic", "false", "TrafficAccessToken", "existing-token", "MaskRequestHost", "localhost")
	require.NoError(t, create.setProxyToRedis())
	route, state := localcache.ReadProxyRoute(t.Context(), id)
	require.Equal(t, localcache.RouteReadFound, state)
	require.Equal(t, "target", route.HostID)
	require.False(t, route.AllowPublicTraffic)
	require.Equal(t, "existing-token", route.TrafficAccessToken)
	require.Equal(t, "existing-token", create.masterRsp.TrafficAccessToken)
	require.Equal(t, "localhost", route.MaskRequestHost)
	require.Equal(t, "123", route.CreatedAt)
	fields, err := mr.HKeys(key)
	require.NoError(t, err)
	require.NotContains(t, fields, "SandboxPort", "new metadata must remain compatible with older readers")

	mr.Del(key)
	_, state = localcache.ReadProxyRoute(t.Context(), id)
	require.Equal(t, localcache.RouteReadGone, state)
	allowPublic := false
	create.ctx = withCreateOriginRequest(create.ctx, &sandboxtypes.CreateCubeSandboxReq{
		CubeNetworkConfig: &sandboxtypes.CubeNetworkConfig{AllowPublicTraffic: &allowPublic},
	})
	require.NoError(t, create.setProxyToRedis())
	route, state = localcache.ReadProxyRoute(t.Context(), id)
	require.Equal(t, localcache.RouteReadFound, state)
	require.False(t, route.AllowPublicTraffic)
	require.Regexp(t, "^[0-9a-f]{64}$", route.TrafficAccessToken)

	mr.Close()
	create.masterRsp.TrafficAccessToken = ""
	require.ErrorContains(t, create.setProxyToRedis(), "inconclusive")
	require.Empty(t, create.masterRsp.TrafficAccessToken)
}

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
	originalRead := readEvacuationProxyRouteFn
	t.Cleanup(func() {
		setSandboxProxyMapFn, publishSandboxRouteInvalidateFn = originalSet, originalPublish
		readEvacuationProxyRouteFn = originalRead
	})
	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		return nil, localcache.RouteReadGone
	}
	writeErr := errors.New("Redis connection lost during write")

	cases := []struct {
		name        string
		ctx         context.Context
		annotations map[string]string
		writeErr    error
		want        int
	}{
		{name: "new create", ctx: context.Background()},
		{name: "new create uncertain write", ctx: context.Background(), writeErr: writeErr},
		{name: "evacuation replay", ctx: withEvacuationReplay(context.Background()), want: 1},
		{name: "evacuation uncertain write", ctx: withEvacuationReplay(context.Background()), writeErr: writeErr, want: 1},
		{name: "desired id", ctx: context.Background(), annotations: map[string]string{
			constants.CubeAnnotationDesiredSandboxID: "sb-desired",
		}, want: 1},
		{name: "desired id uncertain write", ctx: context.Background(), annotations: map[string]string{
			constants.CubeAnnotationDesiredSandboxID: "sb-desired",
		}, writeErr: writeErr, want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			published := 0
			setSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error { return tc.writeErr }
			publishSandboxRouteInvalidateFn = func(_ context.Context, sandboxID string) {
				require.Equal(t, "sandbox-1", sandboxID)
				published++
			}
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
			require.ErrorIs(t, createCtx.setProxyToRedis(), tc.writeErr)
			if published != tc.want {
				t.Fatalf("published=%d, want %d", published, tc.want)
			}
		})
	}
}

func TestSetProxyToRedisEvacuationPreservesRouteMetadata(t *testing.T) {
	originalSet, originalRead, originalPublish := setSandboxProxyMapFn, readEvacuationProxyRouteFn, publishSandboxRouteInvalidateFn
	t.Cleanup(func() {
		setSandboxProxyMapFn, readEvacuationProxyRouteFn, publishSandboxRouteInvalidateFn = originalSet, originalRead, originalPublish
	})

	for _, tc := range []struct {
		name        string
		state       localcache.RouteReadState
		allowPublic bool
	}{
		{name: "private route found", state: localcache.RouteReadFound},
		{name: "public route found", state: localcache.RouteReadFound, allowPublic: true},
		{name: "private route gone", state: localcache.RouteReadGone},
		{name: "private read inconclusive", state: localcache.RouteReadInconclusive},
		{name: "public read inconclusive", state: localcache.RouteReadInconclusive, allowPublic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const sandboxID = "sb-evacuated"
			prev := &proxytypes.SandboxProxyMap{
				HostID: "source", HostIP: "10.0.0.1", SandboxIP: "192.168.0.2",
				TrafficAccessToken: "original-access-token", CreatedAt: "100", SandboxPort: "9090",
			}
			reads, invalidations := 0, 0
			readEvacuationProxyRouteFn = func(_ context.Context, id string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
				require.Equal(t, sandboxID, id)
				reads++
				if tc.state == localcache.RouteReadFound {
					return prev, tc.state
				}
				return nil, tc.state
			}
			var stored *proxytypes.SandboxProxyMap
			setSandboxProxyMapFn = func(_ context.Context, route *proxytypes.SandboxProxyMap) error {
				stored = route
				return nil
			}
			publishSandboxRouteInvalidateFn = func(context.Context, string) { invalidations++ }
			ctx := withCreateOriginRequest(withEvacuationReplay(t.Context()), &sandboxtypes.CreateCubeSandboxReq{
				CubeNetworkConfig: &sandboxtypes.CubeNetworkConfig{AllowPublicTraffic: &tc.allowPublic},
			})
			c := &createSandboxContext{
				ctx:        ctx,
				selectHost: &node.Node{InsID: "target", IP: "10.0.0.2"},
				masterRsp:  &sandboxtypes.CreateCubeSandboxRes{SandboxID: sandboxID, SandboxIP: "192.168.0.3"},
				cubeletReq: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
			}
			err := c.setProxyToRedis()
			require.Equal(t, 1, reads)
			if tc.state == localcache.RouteReadInconclusive {
				require.ErrorContains(t, err, "inconclusive")
				require.Nil(t, stored)
				require.Empty(t, c.masterRsp.TrafficAccessToken)
				require.Zero(t, invalidations)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, invalidations)
			require.NotNil(t, stored)
			require.Equal(t, "target", stored.HostID)
			require.Equal(t, "10.0.0.2", stored.HostIP)
			require.Equal(t, c.masterRsp.SandboxIP, stored.SandboxIP)
			require.Equal(t, tc.allowPublic, stored.AllowPublicTraffic)
			require.Equal(t, stored.TrafficAccessToken, c.masterRsp.TrafficAccessToken)
			require.Equal(t, "8080", stored.SandboxPort)
			if tc.state == localcache.RouteReadFound {
				require.Equal(t, prev.CreatedAt, stored.CreatedAt)
				if tc.allowPublic {
					require.Empty(t, stored.TrafficAccessToken)
				} else {
					require.Equal(t, prev.TrafficAccessToken, stored.TrafficAccessToken)
				}
			} else {
				require.Regexp(t, "^[0-9a-f]{64}$", stored.TrafficAccessToken)
				require.NotEmpty(t, stored.CreatedAt)
			}
		})
	}
}

func TestSetProxyToRedisUsesPreparedEvacuationRoute(t *testing.T) {
	originalSet, originalRead, originalPublish := setSandboxProxyMapFn, readEvacuationProxyRouteFn, publishSandboxRouteInvalidateFn
	t.Cleanup(func() {
		setSandboxProxyMapFn, readEvacuationProxyRouteFn, publishSandboxRouteInvalidateFn = originalSet, originalRead, originalPublish
	})
	reads := 0
	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		reads++
		return nil, localcache.RouteReadInconclusive
	}
	var stored *proxytypes.SandboxProxyMap
	setSandboxProxyMapFn = func(_ context.Context, route *proxytypes.SandboxProxyMap) error {
		stored = route
		return errors.New("write failed")
	}
	publishSandboxRouteInvalidateFn = func(context.Context, string) {}
	prev := &proxytypes.SandboxProxyMap{
		AllowPublicTraffic: false, TrafficAccessToken: "kept-token", CreatedAt: "100",
	}
	ctx := withEvacuationPriorRoute(withEvacuationReplay(t.Context()), "source", prev, localcache.RouteReadFound)
	c := &createSandboxContext{
		ctx:        ctx,
		selectHost: &node.Node{InsID: "target", IP: "10.0.0.2"},
		masterRsp:  &sandboxtypes.CreateCubeSandboxRes{SandboxID: "sb-prepared", SandboxIP: "192.168.0.9"},
		cubeletReq: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String()},
	}
	err := c.setProxyToRedis()
	require.ErrorContains(t, err, "write failed")
	require.Zero(t, reads)
	require.Equal(t, "kept-token", stored.TrafficAccessToken)
	require.Equal(t, "100", stored.CreatedAt)
	require.False(t, stored.AllowPublicTraffic)
	require.Equal(t, "source", c.evacuationSourceNodeID)
	require.Equal(t, "kept-token", c.pendingEvacuationProxy.TrafficAccessToken)
	require.Equal(t, "192.168.0.9", c.pendingEvacuationProxy.SandboxIP)
}

func TestNewCreateFailoverTaskMarksEvacuationReplay(t *testing.T) {
	c := &createSandboxContext{
		ctx:        t.Context(),
		selectHost: &node.Node{InsID: "target"},
		masterRsp:  &sandboxtypes.CreateCubeSandboxRes{RequestID: "create"},
		cubeletReq: &cubebox.RunCubeSandboxRequest{
			RequestID:   "create-attempt",
			Annotations: map[string]string{constants.CubeAnnotationRootfsGeneration: "23"},
		},
	}
	require.False(t, c.newCreateFailoverTask("endpoint", "sb").EvacuationFailover)
	c.ctx = withEvacuationReplay(c.ctx)
	c.evacuationSourceNodeID = "source"
	c.pendingEvacuationProxy = &proxytypes.SandboxProxyMap{SandboxID: "sb", HostID: "target", SandboxIP: "192.168.0.2"}
	job := c.newCreateFailoverTask("endpoint", "sb")
	require.True(t, job.CreateFailover)
	require.True(t, job.EvacuationFailover)
	require.Equal(t, task.DestroySandbox, job.TaskType)
	require.Equal(t, "target", job.NodeID)
	require.Equal(t, "source", job.EvacuationSourceNodeID)
	require.Equal(t, "192.168.0.2", job.EvacuationPendingProxy.SandboxIP)
	require.Equal(t, "create-attempt", job.Request.(*cubebox.DestroyCubeSandboxRequest).GetRequestID())
}
