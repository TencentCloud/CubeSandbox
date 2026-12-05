// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package task

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestDestroyNodeLostSkipsEvacuatedSandbox covers a node-lost batch cleanup
// that finds the sandbox already routed to a healthy node: it must not destroy
// that instance or delete its route.
func TestDestroyNodeLostSkipsEvacuatedSandbox(t *testing.T) {
	const id = "sb-evacuated"
	t.Cleanup(localcache.ResetRouteBreakerForTest())

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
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
	proxyDeletes, destroys := 0, 0
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error {
		proxyDeletes++
		return nil
	})
	patches.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		destroys++
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})

	job := &Task{
		BaseInfo:       BaseInfo{InstanceType: cubebox.InstanceType_cubebox.String(), SandboxID: id},
		Ctx:            context.Background(),
		Request:        &cubebox.DestroyCubeSandboxRequest{SandboxID: id},
		CallEp:         "10.0.0.1:9999",
		TaskType:       DestroySandbox,
		NodeID:         "node-a",
		NodeLostTarget: true,
	}
	require.NoError(t, (&DestroySandboxTaskHandler{}).HandleTask(context.Background(), job))
	assert.Zero(t, destroys, "the live instance on another node must not be destroyed")
	assert.Zero(t, proxyDeletes, "the live route must not be deleted")
}

// TestDestroyTaskFollowsMovedRouteInsideLock covers the ordinary async delete:
// the route moved after the task was queued, so the destroy must follow the
// authoritative node.
func TestDestroyTaskFollowsMovedRouteInsideLock(t *testing.T) {
	const id = "sb-task-moved"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())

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
	patches.ApplyFunc(runAfterDestroyTaskSuccessHook, func(context.Context, string) error { return nil })
	origPurge := purgeDeletedRouteFn
	t.Cleanup(func() { purgeDeletedRouteFn = origPurge })
	purgeDeletedRouteFn = func(context.Context, string, string) error { return nil }

	job := &Task{
		BaseInfo: BaseInfo{InstanceType: cubebox.InstanceType_cubebox.String(), SandboxID: id},
		Ctx:      context.Background(),
		Request:  &cubebox.DestroyCubeSandboxRequest{SandboxID: id},
		CallEp:   "10.0.0.2:9999",
		NodeID:   "node-a",
		TaskType: DestroySandbox,
	}
	require.NoError(t, (&DestroySandboxTaskHandler{}).HandleTask(context.Background(), job))
	assert.Equal(t, "10.0.0.8", destroyAddr, "the destroy must follow the proxy map, not the queued endpoint")
}

// TestDestroyNodeLostFailsClosedWhenRouteUnreadable covers the read-breaker
// cooldown: an inconclusive route must not delete a live sandbox's route.
func TestDestroyNodeLostFailsClosedWhenRouteUnreadable(t *testing.T) {
	const id = "sb-nodelost-inconclusive"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	localcache.TripRouteBreakerForTest(time.Minute)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	proxyDeletes, destroys := 0, 0
	patches.ApplyFunc(localcache.DeleteSandboxProxyMap, func(context.Context, string) error {
		proxyDeletes++
		return nil
	})
	patches.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		destroys++
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})

	job := &Task{
		BaseInfo:       BaseInfo{InstanceType: cubebox.InstanceType_cubebox.String(), SandboxID: id},
		Ctx:            context.Background(),
		Request:        &cubebox.DestroyCubeSandboxRequest{SandboxID: id},
		CallEp:         "10.0.0.1:9999",
		NodeID:         "node-a",
		TaskType:       DestroySandbox,
		NodeLostTarget: true,
	}
	err := (&DestroySandboxTaskHandler{}).HandleTask(context.Background(), job)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inconclusive")
	assert.Zero(t, proxyDeletes, "an inconclusive read must not delete the live route")
	assert.Zero(t, destroys)
}

// TestDestroyTaskKeepsRouteWhenRemnantFails: a failed remnant destroy fails
// the task and keeps the route.
func TestDestroyTaskKeepsRouteWhenRemnantFails(t *testing.T) {
	const id = "sb-task-remnant-fail"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())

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

	job := &Task{
		BaseInfo: BaseInfo{InstanceType: cubebox.InstanceType_cubebox.String(), SandboxID: id},
		Ctx:      context.Background(),
		Request:  &cubebox.DestroyCubeSandboxRequest{SandboxID: id},
		CallEp:   "10.0.0.1:9999",
		NodeID:   "node-a",
		TaskType: DestroySandbox,
	}
	err := (&DestroySandboxTaskHandler{}).HandleTask(context.Background(), job)
	require.ErrorContains(t, err, "destroy cross-node resume remnant")
	assert.Zero(t, proxyDeletes, "a failed remnant must keep the route for retry")
}

// TestTaskEvacuatedToLiveNodeRouteGone: a conclusive route miss has no live
// route to protect.
func TestTaskEvacuatedToLiveNodeRouteGone(t *testing.T) {
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(localcache.ProxyRouteAbsent, func(context.Context, string) (bool, error) {
		return true, nil
	})

	evacuated, known := taskEvacuatedToLiveNode(context.Background(), "sb-gone", "node-a", "10.0.0.1")
	assert.False(t, evacuated)
	assert.True(t, known)
}
