// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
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

func TestEvacuateToTargetNotRunningFallsBackToCreate(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-a", "OnFailure"))
	hooks := setFakeSnapshotHooks(t)

	p := gomonkey.NewPatches()
	defer p.Reset()
	createCalls := stubMoveEnv(t, db, p)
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
