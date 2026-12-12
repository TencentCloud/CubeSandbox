// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type fakeSnapshotHooks struct {
	promoted int
}

func (f *fakeSnapshotHooks) Reserve(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeSnapshotHooks) Register(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeSnapshotHooks) ReleaseReservation(context.Context, string, string) error { return nil }
func (f *fakeSnapshotHooks) PromotePending(context.Context, string, string, string) (string, error) {
	f.promoted++
	return "", nil
}

func setFakeSnapshotHooks(t *testing.T) *fakeSnapshotHooks {
	t.Helper()
	hooks := &fakeSnapshotHooks{}
	orig := evacuationSnapshotHooks
	evacuationSnapshotHooks = hooks
	t.Cleanup(func() { evacuationSnapshotHooks = orig })
	return hooks
}

// stubRouteInvalidationPublish records cross-replica route invalidations.
func stubRouteInvalidationPublish(t *testing.T) *[]string {
	t.Helper()
	orig := publishSandboxRouteInvalidateFn
	t.Cleanup(func() { publishSandboxRouteInvalidateFn = orig })
	var ids []string
	publishSandboxRouteInvalidateFn = func(_ context.Context, sandboxID string) {
		ids = append(ids, sandboxID)
	}
	return &ids
}

// stubMoveEnv wires the common move seams; the returned counter tracks Create.
func stubMoveEnv(t *testing.T, db *gorm.DB, p *gomonkey.Patches) *int {
	t.Helper()
	calls := 0
	t.Cleanup(func() { localcache.DeleteSandboxCache("sb") })
	origCreate := evacuateCreateFn
	t.Cleanup(func() { evacuateCreateFn = origCreate })
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		calls++
		return &types.CreateCubeSandboxRes{Ret: &types.Ret{RetCode: 200}, HostID: "node-b", HostIP: "node-b-ip"}
	}
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(sandboxlock.WithLock,
		func(_ context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
			return fn(context.Background())
		})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	return &calls
}

func stubEvacuationTargetRoute(t *testing.T) {
	t.Helper()
	original := readEvacuationProxyRouteFn
	t.Cleanup(func() { readEvacuationProxyRouteFn = original })
	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		return &proxytypes.SandboxProxyMap{
			HostID: "node-b", HostIP: "node-b-ip", SandboxIP: "192.168.0.2",
			ContainerToHostPorts: map[string]string{"49983": "20001"},
		}, localcache.RouteReadFound
	}
}

func runningList(t *testing.T) func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	t.Helper()
	return func(_ context.Context, _ string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		id := req.GetId()
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         id,
			Containers: []*cubebox.Container{{Id: id, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	}
}

func TestExistingSandboxHostsSkipsSourceAndFilters(t *testing.T) {
	origList := inventoryNodeList
	t.Cleanup(func() { inventoryNodeList = origList })
	var nodes node.NodeList
	nodes.Append(&node.Node{InsID: "node-a", IP: "a-ip"})
	nodes.Append(&node.Node{InsID: "node-b", IP: "b-ip"})
	nodes.Append(&node.Node{InsID: "node-c", IP: "c-ip"})
	inventoryNodeList = func() node.NodeList { return nodes }

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		var items []*cubebox.CubeSandbox
		switch addr {
		case "a-ip":
			items = []*cubebox.CubeSandbox{{Id: "sb-a"}, {Id: "sb-only-source"}}
		case "b-ip":
			items = []*cubebox.CubeSandbox{{Id: "sb-a"}, {Id: "sb-b"}}
		default:
			items = []*cubebox.CubeSandbox{{Id: "sb-c"}}
		}
		return &cubebox.ListCubeSandboxResponse{Items: items}, nil
	})

	got := existingSandboxHosts(context.Background(), "node-a",
		map[string]struct{}{"sb-a": {}, "sb-b": {}, "sb-c": {}})
	require.Equal(t, []peerSandboxHost{{NodeID: "node-b", NodeIP: "b-ip"}}, got["sb-a"])
	require.Equal(t, []peerSandboxHost{{NodeID: "node-b", NodeIP: "b-ip"}}, got["sb-b"])
	require.Equal(t, []peerSandboxHost{{NodeID: "node-c", NodeIP: "c-ip"}}, got["sb-c"])
	require.NotContains(t, got, "sb-only-source")
	require.Nil(t, existingSandboxHosts(context.Background(), "node-a", nil))
}

func TestEvacuateToTargetAdoptsRunningPeer(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-a", "OnFailure"))
	hooks := setFakeSnapshotHooks(t)
	stubEvacuationTargetRoute(t)

	p := gomonkey.NewPatches()
	defer p.Reset()
	createCalls := stubMoveEnv(t, db, p)
	p.ApplyFunc(cubelet.List, runningList(t))
	published := stubRouteInvalidationPublish(t)

	item, err := evacuateToTarget(ctx, "node-a", sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"},
		restoreSourceTemplate, nil, false, nil, nil,
		[]peerSandboxHost{{NodeID: "node-b", NodeIP: "node-b-ip"}}, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, "node-b", item.TargetNodeID)
	require.Zero(t, *createCalls, "the adopted instance must not be created again")
	require.Equal(t, []string{"sb"}, *published, "an adopted move must invalidate peer caches")
	require.Equal(t, 1, hooks.promoted)

	place, err := sandboxspec.GetPlacement(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", place.HostID)
	st, err := sandboxstatus.Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", st.HostID)
}

func TestEvacuationRetryRequiresPublishedTargetRoute(t *testing.T) {
	testEvacuationRetryRequiresPublishedTargetRoute(t, false)
}

func TestEvacuationPreReadInconclusiveDoesNotCreate(t *testing.T) {
	const id, source = "sb", "node-a"
	db := evacuationVolumeDB(t)
	ctx := t.Context()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, id, source, "OnFailure"))
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	mr := evacuationTestRedis(t, p)
	stubMoveEnv(t, db, p)
	mr.SetError("ERR test: cannot read prior route")
	creates := 0
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		creates++
		return &types.CreateCubeSandboxRes{Ret: &types.Ret{RetCode: 200}}
	}

	item, err := evacuateToTarget(ctx, source, sandboxspec.SpecRow{SandboxID: id, HostID: source},
		restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.ErrorContains(t, err, "inconclusive")
	require.Nil(t, item)
	require.Zero(t, creates)
	place, err := sandboxspec.GetPlacement(ctx, id)
	require.NoError(t, err)
	require.Equal(t, source, place.HostID)
}

func testEvacuationRetryRequiresPublishedTargetRoute(t *testing.T, readFailed bool) {
	t.Helper()
	const id, source, target, targetIP = "sb", "node-a", "node-b", "10.0.0.2"
	db := evacuationVolumeDB(t)
	ctx := t.Context()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, id, source, "OnFailure"))
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	mr := evacuationTestRedis(t, p)
	stubMoveEnv(t, db, p)
	p.ApplyFunc(cubelet.List, runningList(t))
	proxyInvalidations := 0
	p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(_ context.Context, sandboxID, hostIP string) error {
		require.Equal(t, id, sandboxID)
		require.Equal(t, targetIP, hostIP)
		proxyInvalidations++
		return nil
	})
	published := stubRouteInvalidationPublish(t)
	hooks := setFakeSnapshotHooks(t)
	key := rediskey.SandboxProxy(id)
	mr.HSet(key, "HostID", source, "HostIP", "10.0.0.1", "SandboxIP", "192.168.0.1",
		"AllowPublicTraffic", "false", "TrafficAccessToken", "existing-token", "CreatedAt", "123")

	// The Cubelet create completed, but Redis rejected route publication.
	// Run the real failover handler with the job built for that create.
	originalWrite := setSandboxProxyMapFn
	t.Cleanup(func() { setSandboxProxyMapFn = originalWrite })
	var job *task.Task
	writeErr := errors.New("test: route write did not apply")
	setSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error { return writeErr }
	wantError := "route write did not apply"
	wantInvalidations := []string{id}
	if readFailed {
		wantError = "inconclusive"
		wantInvalidations = nil
		mr.SetError("ERR test: cannot read prior route")
	}
	evacuateCreateFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		create := &createSandboxContext{
			ctx:        withCreateOriginRequest(ctx, req),
			selectHost: &node.Node{InsID: target, IP: targetIP},
			masterRsp:  &types.CreateCubeSandboxRes{SandboxID: id, HostID: target, HostIP: targetIP, SandboxIP: "192.168.0.2"},
			cubeletReq: &cubebox.RunCubeSandboxRequest{InstanceType: "cubebox", RequestID: "evac-create"},
		}
		err := create.setProxyToRedis()
		require.ErrorContains(t, err, wantError)
		job = create.newCreateFailoverTask(targetIP+":9999", id)
		create.masterRsp.Ret = &types.Ret{RetCode: 500, RetMsg: err.Error()}
		return create.masterRsp
	}
	spec := sandboxspec.SpecRow{SandboxID: id, HostID: source}
	item, err := evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.ErrorContains(t, err, wantError)
	require.Nil(t, item)
	require.NotNil(t, job)
	mr.SetError("")
	p.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		t.Error("failover must retain the running instance")
		return nil, errors.New("unexpected destroy")
	})
	require.NoError(t, (&task.DestroySandboxTaskHandler{}).HandleTask(ctx, job))
	require.Equal(t, wantInvalidations, *published)

	// No placement may commit through either recovery path while the shared
	// route still names the source, even though Cubelet lists the target.
	setSandboxProxyMapFn = originalWrite
	replays := 0
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		replays++
		return &types.CreateCubeSandboxRes{
			HostID: target, HostIP: targetIP, Ret: &types.Ret{RetCode: int(cubeleterrorcode.ErrorCode_PreConditionFailed)},
		}
	}
	peer := []peerSandboxHost{{NodeID: target, NodeIP: targetIP}}
	item, err = evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, peer, "")
	require.ErrorContains(t, err, "route reconciliation required")
	require.Nil(t, item)
	require.Zero(t, replays, "a running candidate with a stale route must not trigger another create")
	item, err = evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.ErrorContains(t, err, "route reconciliation required")
	require.Nil(t, item)
	require.Equal(t, 1, replays)
	require.Zero(t, hooks.promoted)
	require.Zero(t, proxyInvalidations)
	require.Equal(t, wantInvalidations, *published)
	place, err := sandboxspec.GetPlacement(ctx, id)
	require.NoError(t, err)
	require.Equal(t, source, place.HostID)
	status, err := sandboxstatus.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, source, status.HostID)
	require.Equal(t, source, mr.HGet(key, "HostID"))
	require.Equal(t, "existing-token", mr.HGet(key, "TrafficAccessToken"))

	// A route that has only policy metadata cannot serve the target.
	mr.HSet(key, "HostID", target, "HostIP", targetIP)
	mr.HDel(key, "SandboxIP")
	item, err = evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, peer, "")
	require.ErrorContains(t, err, "route reconciliation required")
	require.Nil(t, item)

	// Once the route is reconciled, a retry can safely adopt the same instance.
	mr.HSet(key, "HostID", target, "HostIP", targetIP, "SandboxIP", "192.168.0.2", "49983", "20001")
	item, err = evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, peer, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, 1, replays)
	require.Equal(t, 1, hooks.promoted)
	require.Equal(t, 1, proxyInvalidations)
	place, err = sandboxspec.GetPlacement(ctx, id)
	require.NoError(t, err)
	require.Equal(t, target, place.HostID)
}

func TestEvacuateToTargetNotRunningFallsBackToCreate(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-a", "OnFailure"))
	hooks := setFakeSnapshotHooks(t)

	p := gomonkey.NewPatches()
	defer p.Reset()
	createCalls := stubMoveEnv(t, db, p)
	stubEvacuationTargetRoute(t)
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         "sb",
			Containers: []*cubebox.Container{{Id: "sb", State: cubebox.ContainerState_CONTAINER_PAUSED}},
		}}}, nil
	})

	item, err := evacuateToTarget(ctx, "node-a", sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"},
		restoreSourceTemplate, nil, false, nil, nil,
		[]peerSandboxHost{{NodeID: "node-b", NodeIP: "node-b-ip"}}, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, 1, *createCalls)
	require.Zero(t, hooks.promoted)
}

func TestEvacuateToTargetRefusesCreateWithoutPlan(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-a", "OnFailure"))

	p := gomonkey.NewPatches()
	defer p.Reset()
	createCalls := stubMoveEnv(t, db, p)
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})

	item, err := evacuateToTarget(ctx, "node-a", sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"},
		"", nil, false, nil, nil,
		[]peerSandboxHost{{NodeID: "node-b", NodeIP: "node-b-ip"}}, "origin_snapshot_unavailable")
	require.NoError(t, err)
	require.Equal(t, EvacuateSkipped, item.State)
	require.Equal(t, "origin_snapshot_unavailable", item.Reason)
	require.Zero(t, *createCalls, "an unusable restore plan must never create")
}

func TestEvacuateOneAdoptsPeerWhenPlanUnusable(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-a", "OnFailure"))
	setFakeSnapshotHooks(t)
	stubEvacuationTargetRoute(t)

	p := gomonkey.NewPatches()
	defer p.Reset()
	createCalls := stubMoveEnv(t, db, p)
	p.ApplyFunc(cubelet.List, runningList(t))

	req := &types.CreateCubeSandboxReq{
		RestartPolicy: "OnFailure",
		Backend:       "jfs",
		Annotations:   map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: "snap-gone"},
	}
	prefetched := onePrefetch(req, nil, nil, nil)
	prefetched.existingHosts = map[string][]peerSandboxHost{
		"sb": {{NodeID: "node-b", NodeIP: "node-b-ip"}},
	}

	item := evacuateOne(ctx, sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a", Backend: "jfs"},
		"node-a", false, prefetched)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, "node-b", item.TargetNodeID)
	require.Zero(t, *createCalls, "a running peer must be adopted even without a restore plan")
}

func TestEvacuationStatusHostDoesNotSkipAsAlreadyMoved(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-b", "OnFailure"))
	p := gomonkey.NewPatches()
	defer p.Reset()
	creates := stubMoveEnv(t, db, p)
	p.ApplyFunc(cubelet.List, runningList(t))
	peer := []peerSandboxHost{{NodeID: "node-b", NodeIP: "node-b-ip"}}
	spec := sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"}

	original := readEvacuationProxyRouteFn
	t.Cleanup(func() { readEvacuationProxyRouteFn = original })
	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		return &proxytypes.SandboxProxyMap{
			HostID: "node-a", HostIP: "node-a-ip", SandboxIP: "192.168.0.1",
			ContainerToHostPorts: map[string]string{"49983": "20001"},
		}, localcache.RouteReadFound
	}
	item, err := evacuateToTarget(ctx, "node-a", spec, restoreSourceTemplate, nil, false, nil, nil, peer, "")
	require.ErrorContains(t, err, "route reconciliation required")
	require.Nil(t, item)
	require.Zero(t, *creates)
	place, err := sandboxspec.GetPlacement(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-a", place.HostID)

	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		return &proxytypes.SandboxProxyMap{
			HostID: "node-b", HostIP: "node-b-ip", SandboxIP: "192.168.0.2",
			ContainerToHostPorts: map[string]string{"49983": "20002"},
		}, localcache.RouteReadFound
	}
	item, err = evacuateToTarget(ctx, "node-a", spec, restoreSourceTemplate, nil, false, nil, nil, peer, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, "node-b", item.TargetNodeID)
	require.Zero(t, *creates)
}

func TestEvacuationLegacyStatusRequiresDialableRoute(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	p := gomonkey.NewPatches()
	defer p.Reset()
	creates := stubMoveEnv(t, db, p)
	p.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure"}, nil
	})
	p.ApplyFunc(sandboxspec.GetPlacement, func(context.Context, string) (sandboxspec.Placement, error) {
		return sandboxspec.Placement{}, nil
	})
	p.ApplyFunc(sandboxstatus.Get, func(context.Context, string) (*models.SandboxStatus, error) {
		return &models.SandboxStatus{HostID: "node-b"}, nil
	})
	p.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
		if id == "node-b" {
			return &node.Node{InsID: "node-b", IP: "node-b-ip"}, true
		}
		return nil, false
	})
	spec := sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"}
	original := readEvacuationProxyRouteFn
	t.Cleanup(func() { readEvacuationProxyRouteFn = original })
	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		return &proxytypes.SandboxProxyMap{
			HostID: "node-a", HostIP: "node-a-ip", SandboxIP: "192.168.0.1",
			ContainerToHostPorts: map[string]string{"49983": "20001"},
		}, localcache.RouteReadFound
	}
	item, err := evacuateToTarget(ctx, "node-a", spec, restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.ErrorContains(t, err, "route reconciliation required")
	require.Nil(t, item)
	require.Zero(t, *creates)

	readEvacuationProxyRouteFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, localcache.RouteReadState) {
		return &proxytypes.SandboxProxyMap{
			HostID: "node-b", HostIP: "node-b-ip", SandboxIP: "192.168.0.2",
			ContainerToHostPorts: map[string]string{"49983": "20002"},
		}, localcache.RouteReadFound
	}
	item, err = evacuateToTarget(ctx, "node-a", spec, restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSkipped, item.State)
	require.Equal(t, "already_moved", item.Reason)
	require.Zero(t, *creates)
}

func TestEvacuationWriteFailureRepublishThenAdopt(t *testing.T) {
	const id, source, target, targetIP = "sb", "node-a", "node-b", "10.0.0.2"
	db := evacuationVolumeDB(t)
	ctx := t.Context()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, id, source, "OnFailure"))
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	mr := evacuationTestRedis(t, p)
	stubMoveEnv(t, db, p)
	p.ApplyFunc(cubelet.List, runningList(t))
	p.ApplyFunc(localcache.GetNode, func(nodeID string) (*node.Node, bool) {
		if nodeID == target {
			return &node.Node{InsID: target, IP: targetIP, Healthy: true}, true
		}
		return nil, false
	})
	p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
	p.ApplyFunc(cubelet.Destroy, func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		t.Error("failover must retain the running instance")
		return nil, errors.New("unexpected destroy")
	})
	key := rediskey.SandboxProxy(id)
	mr.HSet(key, "HostID", source, "HostIP", "10.0.0.1", "SandboxIP", "192.168.0.1",
		"AllowPublicTraffic", "false", "TrafficAccessToken", "existing-token", "CreatedAt", "123")

	originalWrite := setSandboxProxyMapFn
	t.Cleanup(func() { setSandboxProxyMapFn = originalWrite })
	var job *task.Task
	setSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error {
		return errors.New("route write did not apply")
	}
	prevEnable := config.GetConfig().CubeletConf.EnableExposedPort
	config.GetConfig().CubeletConf.EnableExposedPort = true
	t.Cleanup(func() { config.GetConfig().CubeletConf.EnableExposedPort = prevEnable })
	evacuateCreateFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		create := &createSandboxContext{
			ctx:             withCreateOriginRequest(ctx, req),
			selectHost:      &node.Node{InsID: target, IP: targetIP},
			masterRsp:       &types.CreateCubeSandboxRes{SandboxID: id, HostID: target, HostIP: targetIP, SandboxIP: "192.168.0.8"},
			cubeletReq:      &cubebox.RunCubeSandboxRequest{InstanceType: "cubebox", RequestID: "evac-create"},
			cubeletRspPorts: map[string]string{"49983": "20001"},
		}
		err := create.setProxyToRedis()
		require.ErrorContains(t, err, "route write did not apply")
		job = create.newCreateFailoverTask(targetIP+":9999", id)
		create.masterRsp.Ret = &types.Ret{RetCode: 500, RetMsg: err.Error()}
		return create.masterRsp
	}
	spec := sandboxspec.SpecRow{SandboxID: id, HostID: source}
	item, err := evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.ErrorContains(t, err, "route write did not apply")
	require.Nil(t, item)
	require.NotNil(t, job)
	require.NotNil(t, job.EvacuationPendingProxy)
	require.Equal(t, source, job.EvacuationSourceNodeID)
	require.Equal(t, "existing-token", job.EvacuationPendingProxy.TrafficAccessToken)

	require.NoError(t, (&task.DestroySandboxTaskHandler{}).HandleTask(ctx, job))
	require.Equal(t, target, mr.HGet(key, "HostID"))
	require.Equal(t, targetIP, mr.HGet(key, "HostIP"))
	require.Equal(t, "192.168.0.8", mr.HGet(key, "SandboxIP"))
	require.Equal(t, "existing-token", mr.HGet(key, "TrafficAccessToken"))
	require.Equal(t, "false", mr.HGet(key, "AllowPublicTraffic"))

	creates := 0
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		creates++
		return nil
	}
	peer := []peerSandboxHost{{NodeID: target, NodeIP: targetIP}}
	item, err = evacuateToTarget(ctx, source, spec, restoreSourceTemplate, nil, false, nil, nil, peer, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, target, item.TargetNodeID)
	require.Zero(t, creates)
	place, err := sandboxspec.GetPlacement(ctx, id)
	require.NoError(t, err)
	require.Equal(t, target, place.HostID)
}
