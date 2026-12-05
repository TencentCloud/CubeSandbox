// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestSandboxRouteRefreshesWhenCachedNodeUnroutable covers #2387 (node gone)
// and the evacuation window (unhealthy / marked down): a fresh cache entry
// naming such a node must not short-circuit the proxy-map read.
func TestSandboxRouteRefreshesWhenCachedNodeUnroutable(t *testing.T) {
	cases := []struct {
		name  string
		nodes []*node.Node
	}{
		{
			name:  "node removed",
			nodes: []*node.Node{{InsID: "node-x", IP: "10.0.0.9", Healthy: true}},
		},
		{
			name: "node unhealthy",
			nodes: []*node.Node{
				{InsID: "node-a", IP: "10.0.0.1", Healthy: false},
				{InsID: "node-x", IP: "10.0.0.9", Healthy: true},
			},
		},
		{
			name: "node marked down",
			nodes: []*node.Node{{
				InsID: "node-a", IP: "10.0.0.1", Healthy: true,
				NodeLabels: map[string]string{constants.NodeDispositionLabel: constants.NodeDispositionDown},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := localcache.ResetNodeCacheForTest()
			t.Cleanup(restore)
			for _, n := range tc.nodes {
				localcache.SetNodeForTest(n)
			}
			localcache.DeleteSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
			localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
				SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
			})
			reads := countProxyReads(t, &basetypes.SandboxProxyMap{
				SandboxID: routeTestSandboxID, HostID: "node-b", HostIP: "10.0.0.2",
			})

			ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
			require.True(t, ok)
			assert.Equal(t, "10.0.0.2", ip, "an unroutable cached node must fall through to the proxy map")
			assert.Equal(t, 1, *reads)
		})
	}
}

// TestSandboxRouteDegradedWindowPreventsRedisStorm covers a proxy map that
// still names the unroutable node: the re-read is re-used for a short window,
// and an explicit expiry breaks it immediately.
func TestSandboxRouteDegradedWindowPreventsRedisStorm(t *testing.T) {
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-x", IP: "10.0.0.9", Healthy: true})
	localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: false})
	localcache.DeleteSandboxCache(routeTestSandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
	localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
		SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{
		SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1", ip)
	assert.Equal(t, 1, *reads, "the first read confirms the failed node")

	ip, ok = SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1", ip)
	assert.Equal(t, 1, *reads, "the degraded window must suppress a second Redis read")

	localcache.ExpireSandboxCache(routeTestSandboxID)
	_, ok = SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, 2, *reads, "an explicit expiry must break the window")
}

// TestDealRspDataPausedDoesNotOverwriteRoute covers a scan returning the
// pre-resume PAUSED ghost on the origin node.
func TestDealRspDataPausedDoesNotOverwriteRoute(t *testing.T) {
	const id = routeTestSandboxID
	deliver := func(t *testing.T, hostIP string) {
		t.Helper()
		resChan := make(chan *types.SandboxBriefData, 1)
		done := make(chan struct{})
		resChan <- &types.SandboxBriefData{
			SandboxID: id, HostID: "node-a", HostIP: hostIP,
			Status: int32(cubebox.ContainerState_CONTAINER_PAUSED),
		}
		close(resChan)
		dealRspData(context.Background(), done, resChan, &types.ListCubeSandboxRes{})
		<-done
	}

	localcache.DeleteSandboxCache(id)
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })
	localcache.SetSandboxCache(id, &localcache.SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	localcache.ExpireSandboxCache(id)
	deliver(t, "10.0.0.2")
	assert.Equal(t, "10.0.0.1", localcache.GetSandboxCache(id).HostIP,
		"a PAUSED scan must not overwrite even an expired route")

	localcache.TombstoneSandboxCache(id)
	deliver(t, "10.0.0.2")
	assert.True(t, localcache.IsTombstone(localcache.GetSandboxCache(id)),
		"a PAUSED scan must not resurrect a tombstone")

	localcache.DeleteSandboxCache(id)
	deliver(t, "10.0.0.2")
	cached := localcache.GetSandboxCache(id)
	require.NotNil(t, cached)
	assert.Equal(t, "10.0.0.2", cached.HostIP, "an unknown ID may be seeded")
}

// TestSandboxInfoRetriesOnceOnNewHostWhenCachedNodeReturnsEmpty covers a
// healthy node that no longer hosts a sandbox another replica resumed.
func TestSandboxInfoRetriesOnceOnNewHostWhenCachedNodeReturnsEmpty(t *testing.T) {
	const sandboxID = "sb-info-self-heal"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	t.Cleanup(localcache.ResetRouteBreakerForTest())

	var listed []string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{
			SandboxID: sandboxID, HostID: "node-b", HostIP: "10.0.0.2", SandboxIP: "192.168.0.2",
		}, true
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{InsID: "node-for-" + ip, IP: ip, Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
	patches.ApplyFunc(cubelet.List, func(_ context.Context, addr string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		listed = append(listed, addr)
		if addr != "10.0.0.2:50051" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		id := req.GetId()
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id: id, Containers: []*cubebox.Container{{Id: id, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	rsp := SandboxInfo(context.Background(), &types.GetCubeSandboxReq{RequestID: "r", SandboxID: sandboxID})
	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode, rsp.Ret.RetMsg)
	require.Len(t, rsp.Data, 1)
	assert.Equal(t, "10.0.0.2", rsp.Data[0].HostIP)
	assert.Equal(t, []string{"10.0.0.1:50051", "10.0.0.2:50051"}, listed,
		"the read-through must retry the new host exactly once")
}

// TestCallCubeletReResolvesMovedRouteInsideLock covers a delete that resolved
// the origin before the lock while a concurrent move put the sandbox on
// another node; the destroy must follow the authoritative route.
func TestCallCubeletReResolvesMovedRouteInsideLock(t *testing.T) {
	const id = "sb-delete-moved"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(context.Context, string, string, string, *pausesnap.Record) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{SandboxID: id, HostID: "node-b", HostIP: "10.0.0.8"}, true
	})
	patches.ApplyFunc(localcache.GetNode, func(nodeID string) (*node.Node, bool) {
		if nodeID == "node-b" {
			return &node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		if ip == "10.0.0.8" {
			return &node.Node{InsID: "node-b", IP: ip, Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	var destroyAddr string
	patches.ApplyFunc(cubelet.Destroy, func(_ context.Context, addr string, _ *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		destroyAddr = addr
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error { return nil })
	patches.ApplyFunc(purgeDeletedSandboxRoute, func(context.Context, string, string) {})
	patches.ApplyFunc(runAfterDestroySandboxSuccessHook, func(context.Context, string) error { return nil })

	err := callCubelet(context.Background(), "node-a", "10.0.0.1:9999",
		&cubebox.DestroyCubeSandboxRequest{SandboxID: id})
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.8", destroyAddr, "the destroy must follow the proxy map, not the pre-lock endpoint")
}

// TestDestroyCrossNodeResumeRemnantDestroysTarget covers a Delete that meets a
// pause binding on the origin while the route points at the node a failed
// resume already created the sandbox on.
func TestDestroyCrossNodeResumeRemnantDestroysTarget(t *testing.T) {
	const id = "sb-resume-remnant"
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true})
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true})
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		if ip == "10.0.0.8" || ip == "10.0.0.1" {
			return &node.Node{InsID: "node-for-" + ip, IP: ip, Healthy: true}, true
		}
		return nil, false
	})
	var destroyed []string
	patches.ApplyFunc(cubelet.Destroy, func(_ context.Context, addr string, _ *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		destroyed = append(destroyed, addr)
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})
	req := &cubebox.DestroyCubeSandboxRequest{SandboxID: id}
	rec := &pausesnap.Record{SandboxID: id, NodeID: "node-a", NodeIP: "10.0.0.1"}

	require.NoError(t, pausesnap.DestroyCrossNodeRemnant(context.Background(), req, rec, "node-b", "10.0.0.8"))
	require.Equal(t, []string{"10.0.0.8"}, destroyed, "the remnant on the authoritative node must be destroyed")

	destroyed = nil
	require.NoError(t, pausesnap.DestroyCrossNodeRemnant(context.Background(), req, rec, "node-a", "10.0.0.1"))
	assert.Empty(t, destroyed, "a binding on the same node is not a remnant")
}

// TestSandboxInfoSelfHealRetryTransportErrorKeepsReqCubeAPIFailed covers a
// moved sandbox whose new node is unreachable: the caller must see a transport
// failure, not a fabricated NotFound.
func TestSandboxInfoSelfHealRetryTransportErrorKeepsReqCubeAPIFailed(t *testing.T) {
	const sandboxID = "sb-info-self-heal-error"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	t.Cleanup(localcache.ResetRouteBreakerForTest())

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{
			SandboxID: sandboxID, HostID: "node-b", HostIP: "10.0.0.2", SandboxIP: "192.168.0.2",
		}, true
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{InsID: "node-for-" + ip, IP: ip, Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
	patches.ApplyFunc(cubelet.List, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		if addr == "10.0.0.1:50051" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return nil, errors.New("dial 10.0.0.2: connect: connection refused")
	})

	rsp := SandboxInfo(context.Background(), &types.GetCubeSandboxReq{RequestID: "r", SandboxID: sandboxID})
	assert.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)
	assert.Contains(t, rsp.Ret.RetMsg, "connection refused")
}

// TestExecExpiresMovedSandboxRoute covers Cubelet's business "failed to get
// sandbox" error, which a healthy node returns after the sandbox moved.
func TestExecExpiresMovedSandboxRoute(t *testing.T) {
	const sandboxID = "sb-exec-moved"
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{InsID: "node-a", IP: ip, Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.Exec, func(context.Context, string, *cubebox.ExecCubeSandboxRequest) (*cubebox.ExecCubeSandboxResponse, error) {
		return &cubebox.ExecCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat,
			RetMsg:  "failed to get sandbox: not found",
		}}, nil
	})

	seed := func(hostIP string) {
		localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID, HostID: "node-a", HostIP: hostIP,
		})
	}
	seed("10.0.0.1")
	rsp := Exec(context.Background(), &types.ExecRequest{
		RequestID: "r", SandboxID: sandboxID, ContainerID: sandboxID, Args: []string{"true"}, InstanceType: "cubebox",
	})
	require.Equal(t, int(cubeleterrorcode.ErrorCode_InvalidParamFormat), rsp.Ret.RetCode)
	assert.Nil(t, localcache.GetFreshSandboxCache(sandboxID), "the moved sandbox route must be expired")

	// A different InvalidParamFormat message must not expire the route.
	patches.ApplyFunc(cubelet.Exec, func(context.Context, string, *cubebox.ExecCubeSandboxRequest) (*cubebox.ExecCubeSandboxResponse, error) {
		return &cubebox.ExecCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat,
			RetMsg:  "missing container",
		}}, nil
	})
	seed("10.0.0.1")
	Exec(context.Background(), &types.ExecRequest{
		RequestID: "r2", SandboxID: sandboxID, ContainerID: sandboxID, Args: []string{"true"}, InstanceType: "cubebox",
	})
	assert.NotNil(t, localcache.GetFreshSandboxCache(sandboxID))
}

// TestCallCubeletKeepsRouteWhenRemnantFails: a failed remnant destroy keeps the
// route for retry.
func TestCallCubeletKeepsRouteWhenRemnantFails(t *testing.T) {
	const id = "sb-remnant-fail"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{SandboxID: id, SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "10.0.0.1"}, nil
	})
	patches.ApplyFunc(pausesnap.TryDeletePausedWithRecord, func(context.Context, string, string, string, *pausesnap.Record) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc(pausesnap.DestroyCrossNodeRemnant, func(context.Context, *cubebox.DestroyCubeSandboxRequest, *pausesnap.Record, string, string) error {
		return errors.New("remnant failed")
	})
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return &basetypes.SandboxProxyMap{SandboxID: id, HostID: "node-b", HostIP: "10.0.0.8"}, true
	})
	patches.ApplyFunc(localcache.GetNode, func(nodeID string) (*node.Node, bool) {
		if nodeID == "node-b" {
			return &node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		if ip == "10.0.0.8" {
			return &node.Node{InsID: "node-b", IP: ip, Healthy: true}, true
		}
		return nil, false
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	proxyDeletes := 0
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error {
		proxyDeletes++
		return nil
	})

	err := callCubelet(context.Background(), "node-a", "10.0.0.1:9999",
		&cubebox.DestroyCubeSandboxRequest{SandboxID: id})
	require.ErrorContains(t, err, "remnant cleanup failed")
	assert.Zero(t, proxyDeletes, "a failed remnant must keep the route for retry")
}

// TestSandboxInfoSkipsSelfHealWithinWindow: repeated Info calls reuse one
// self-heal read.
func TestSandboxInfoSkipsSelfHealWithinWindow(t *testing.T) {
	const sandboxID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	localcache.DeleteSandboxCache(sandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true})
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	t.Cleanup(localcache.ResetRouteBreakerForTest())

	origWindow := infoSelfHealWindow
	t.Cleanup(func() { infoSelfHealWindow = origWindow })
	infoSelfHealWindow = 200 * time.Millisecond

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	reads := 0
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		reads++
		return &basetypes.SandboxProxyMap{
			SandboxID: sandboxID, HostID: "node-a", HostIP: "10.0.0.1", SandboxIP: "192.168.0.2",
		}, true
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})

	call := func() {
		t.Helper()
		rsp := SandboxInfo(context.Background(), &types.GetCubeSandboxReq{RequestID: "r", SandboxID: sandboxID})
		require.Equal(t, int(errorcode.ErrorCode_NotFoundAtCubelet), rsp.Ret.RetCode)
	}
	call()
	call()
	assert.Equal(t, 1, reads, "the self-heal window must suppress the second Redis read")

	time.Sleep(250 * time.Millisecond)
	call()
	assert.Equal(t, 2, reads, "the window must expire")
}
