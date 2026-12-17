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

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// stubResumeReplay installs the patch set shared by the replay tests: a pause
// binding on the origin, a running probe on node-b, no re-placement and no
// route rewrite.
func stubResumeReplay(t *testing.T, db *gorm.DB, sandboxID, recordNodeID string,
	proxy func(context.Context, string) (*proxytypes.SandboxProxyMap, bool)) (deleteCalls, placementCalls *int) {
	t.Helper()
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "node-b-ip", Healthy: true})
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	origGetProxy := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
	getSandboxProxyMapFn = proxy

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: sandboxID, SnapshotID: "snap-x", NodeID: recordNodeID, NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "jfs", RemoteStatus: "ready",
		}, nil
	})
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, runningList(t))
	p.ApplyFunc(cubelet.Create, func(context.Context, string, *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
		t.Fatal("a resume replay must not create")
		return nil, nil
	})
	p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
	p.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error { return nil })
	deleteCalls = new(int)
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{"HostID": "node-b", "SandboxIP": "192.0.2.1"}, nil)
	p.ApplyFuncReturn(pausesnap.BeginResume, "reserved", nil)
	p.ApplyFunc(pausesnap.FinishResume, func(_ context.Context, id, snap, marker string) error {
		require.Equal(t, sandboxID, id)
		require.Equal(t, "snap-x", snap)
		require.Equal(t, "reserved", marker)
		*deleteCalls++
		return nil
	})

	origSetProxy := setSandboxProxyMapFn
	t.Cleanup(func() { setSandboxProxyMapFn = origSetProxy })
	setSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error {
		t.Error("the replay must keep the route written by the first attempt")
		return nil
	}
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	placementCalls = new(int)
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		*placementCalls++
		return &restoreplace.Placement{NodeID: "node-c", NodeIP: "node-c-ip", CrossNode: true}, nil
	}
	origCleanup := cleanupPausePackageAfterResume
	t.Cleanup(func() { cleanupPausePackageAfterResume = origCleanup })
	cleanupPausePackageAfterResume = func(context.Context, string, string, string, string, string) {}
	return deleteCalls, placementCalls
}

func TestResumeCapacityRejectionMovesToPeer(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID = "sb-move"
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox", RestartPolicy: "Never", Backend: "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	require.NoError(t, sandboxstatus.UpdateHost(ctx, sandboxID, "node-a", "Never"))
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: sandboxID, SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "jfs", RemoteStatus: "ready",
		}, nil
	})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	var created []string
	p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, endpoint string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		require.NoError(t, before())
		created = append(created, endpoint)
		if endpoint == "origin-ip" {
			return &cubebox.RunCubeSandboxResponse{
				RequestID: req.GetRequestID(), SandboxID: sandboxID,
				Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Conflict, RetMsg: "full"},
				ExtInfo: map[string][]byte{cubebox.ExtResumeCapacityRejected: []byte("true")},
			}, nil
		}
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(), SandboxID: sandboxID, SandboxIP: "10.1.0.8",
			Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
		}, nil
	})
	p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
	var dropped []string
	p.ApplyFunc(pausesnap.DropPausedTombstone, func(_ context.Context, _, _, node string) error {
		dropped = append(dropped, node)
		return nil
	})
	reverted := 0
	p.ApplyFunc(pausesnap.BeginResume, func(_ context.Context, _, _, nodeID, _, reqID string) (string, error) {
		return nodeID + ":" + reqID, nil
	})
	p.ApplyFunc(pausesnap.RevertResume, func(context.Context, string, string, string) error {
		reverted++
		return nil
	})
	p.ApplyFunc(pausesnap.FinishResume, func(context.Context, string, string, string) error { return nil })
	p.ApplyFunc(rebaseResumePolicy, func(context.Context, *types.UpdateRequest) error { return nil })
	p.ApplyFunc(refreshProxyMapAfterResume, func(context.Context, string, string, string, *cubebox.RunCubeSandboxResponse) error { return nil })
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{}, nil)
	p.ApplyFuncReturn(localcache.RouteReadHealthy, true)
	origGetProxy := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false }
	origCleanup := cleanupPausePackageAfterResume
	t.Cleanup(func() { cleanupPausePackageAfterResume = origCleanup })
	cleanupPausePackageAfterResume = func(context.Context, string, string, string, string, string) {}
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(_ context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		if len(in.ExcludeNodes) == 0 {
			return &restoreplace.Placement{NodeID: "node-a", NodeIP: "origin-ip"}, nil
		}
		require.Contains(t, in.ExcludeNodes, "node-a")
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
	}

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
	require.Equal(t, []string{"origin-ip", "node-b-ip"}, created)
	require.Equal(t, []string{"origin-ip"}, dropped)
	require.Equal(t, 1, reverted)
	place, err := sandboxspec.GetPlacement(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, "node-b", place.HostID)
}

func TestResumeCapacityRejectionStaysWhenPinned(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: "sb", SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "xfs",
		}, nil
	})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	creates := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, _ func() error) (*cubebox.RunCubeSandboxResponse, error) {
		creates++
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(),
			Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Conflict, RetMsg: "full"},
			ExtInfo:   map[string][]byte{cubebox.ExtResumeCapacityRejected: []byte("true")},
		}, nil
	})
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		t.Fatal("a local snapshot must not be re-placed")
		return nil, nil
	}
	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: "sb", InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_Conflict), res.Ret.RetCode)
	require.Equal(t, 1, creates)
}

func TestResumeMetadataRejectionDoesNotMove(t *testing.T) {
	ctx := context.Background()
	// The previous test can leave a host cached for "sb". Resume then confirms
	// that route with Redis EXISTS. The unit-test runners have no Redis, so
	// the dial opens the route breaker and resume stops before Cubelet reports
	// the metadata error.
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	localcache.DeleteSandboxCache("sb")
	t.Cleanup(func() { localcache.DeleteSandboxCache("sb") })
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool { return true })
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: "sb", SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "jfs", RemoteStatus: "ready",
		}, nil
	})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{}, nil)
	p.ApplyFuncReturn(localcache.RouteReadHealthy, true)
	origGetProxy := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false }
	creates := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, _ func() error) (*cubebox.RunCubeSandboxResponse, error) {
		creates++
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(),
			Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_UpdateLocalMetaDataFailed, RetMsg: "resource admission unavailable"},
		}, nil
	})
	calls := 0
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		calls++
		return &restoreplace.Placement{NodeID: "node-a", NodeIP: "origin-ip"}, nil
	}
	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: "sb", InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_UpdateLocalMetaDataFailed), res.Ret.RetCode)
	require.Equal(t, 1, creates)
	require.Equal(t, 1, calls)
}

func TestResumeAdoptsAlreadyRunningTarget(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	const sandboxID = "sb"
	require.NoError(t, sandboxstatus.UpdateHost(ctx, sandboxID, "node-a", "OnFailure"))
	localcache.DeleteSandboxCache(sandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	deleteCalls, placementCalls := stubResumeReplay(t, db, sandboxID, "node-a",
		func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false })

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID}, "node-b-ip")
	require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
	require.Zero(t, *placementCalls, "an existing instance must not be re-placed")
	require.Equal(t, 1, *deleteCalls)

	place, err := sandboxspec.GetPlacement(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, "node-b", place.HostID)
	st, err := sandboxstatus.Get(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, "node-b", st.HostID)
	cached := localcache.GetSandboxCache(sandboxID)
	require.NotNil(t, cached)
	require.Equal(t, "node-b-ip", cached.HostIP)
}

func TestExistingCrossNodeResumeTargetGating(t *testing.T) {
	baseRec := func() *pausesnap.Record {
		return &pausesnap.Record{SandboxID: "sb", NodeID: "node-a", NodeIP: "origin-ip", Backend: "jfs", RemoteStatus: "ready"}
	}
	hostMount := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationHostDirMount: `[{"hostPath":"/data","mountPath":"/mnt"}]`,
	}}
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "node-b-ip", Healthy: true})
	origGetProxy := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return nil, false
	}
	t.Cleanup(localcache.ResetRouteBreakerForTest())

	cases := []struct {
		name    string
		rec     *pausesnap.Record
		req     *types.CreateCubeSandboxReq
		hostIP  string
		running bool
		want    bool
		wantErr bool
	}{
		{name: "nil record", rec: nil, hostIP: "node-b-ip"},
		{name: "not cross-node backend", rec: func() *pausesnap.Record {
			r := baseRec()
			r.Backend = "xfs"
			return r
		}(), hostIP: "node-b-ip"},
		{name: "remote not ready", rec: func() *pausesnap.Record {
			r := baseRec()
			r.RemoteStatus = "syncing"
			return r
		}(), hostIP: "node-b-ip"},
		{name: "host mount pins origin", rec: baseRec(), req: hostMount, hostIP: "node-b-ip"},
		{name: "no host", rec: baseRec()},
		{name: "host is origin", rec: baseRec(), hostIP: "origin-ip"},
		{name: "host not running", rec: baseRec(), hostIP: "node-b-ip"},
		{name: "running peer", rec: baseRec(), hostIP: "node-b-ip", running: true, want: true},
		{name: "running peer without node id", rec: baseRec(), hostIP: "192.0.2.77", running: true, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := gomonkey.NewPatches()
			defer p.Reset()
			p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
			p.ApplyFunc(cubelet.List, func(_ context.Context, addr string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				if !tc.running {
					return &cubebox.ListCubeSandboxResponse{}, nil
				}
				id := req.GetId()
				return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
					Id:         id,
					Containers: []*cubebox.Container{{Id: id, State: cubebox.ContainerState_CONTAINER_RUNNING}},
				}}}, nil
			})

			nodeID, nodeIP, ok, err := existingCrossNodeResumeTarget(context.Background(), tc.rec, tc.req, tc.hostIP)
			if tc.wantErr {
				require.Error(t, err)
				require.False(t, ok)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, ok)
			if tc.want {
				require.Equal(t, "node-b", nodeID)
				require.Equal(t, "node-b-ip", nodeIP)
			}
		})
	}
}

// TestResumeAdoptsProxyMapTargetDespiteStaleLocalCache covers a retry landing
// on another replica: the process cache still names the origin, the shared
// proxy map names the node the earlier attempt created on, and that instance
// is running. The retry must record the move, not schedule another Create.
func TestResumeAdoptsProxyMapTargetDespiteStaleLocalCache(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	const sandboxID = "sb-cross-replica"
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox", RestartPolicy: "OnFailure", Backend: "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	require.NoError(t, sandboxstatus.UpdateHost(ctx, sandboxID, "node-a", "OnFailure"))
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: "node-a", HostIP: "origin-ip",
	})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	_, placementCalls := stubResumeReplay(t, db, sandboxID, "node-a",
		func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
			return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-b", HostIP: "node-b-ip"}, true
		})

	// The request resolved the origin from this replica's stale cache.
	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID}, "origin-ip")
	require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
	require.Zero(t, *placementCalls, "the shared proxy map already names the created target")

	place, err := sandboxspec.GetPlacement(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, "node-b", place.HostID)
	st, err := sandboxstatus.Get(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, "node-b", st.HostID)
	cached := localcache.GetSandboxCache(sandboxID)
	require.NotNil(t, cached)
	require.Equal(t, "node-b-ip", cached.HostIP)
}

// TestExistingCrossNodeResumeTargetProbeErrorOnHealthyNodeIsInconclusive:
// a probe failure on a healthy authoritative node is inconclusive.
func TestExistingCrossNodeResumeTargetProbeErrorOnHealthyNodeIsInconclusive(t *testing.T) {
	const id = "sb-probe-error"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "node-b-ip", Healthy: true})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: id, HostID: "node-b", HostIP: "node-b-ip"}, true
	}
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return nil, errors.New("list timeout")
	})

	rec := &pausesnap.Record{SandboxID: id, NodeID: "node-a", NodeIP: "origin-ip", Backend: "jfs", RemoteStatus: "ready"}
	_, _, ok, err := existingCrossNodeResumeTarget(context.Background(), rec, nil, "origin-ip")
	require.False(t, ok)
	require.ErrorContains(t, err, "liveness is unknown")
}

// TestExistingCrossNodeResumeTargetProbeErrorOnUnhealthyNodeFallsThrough:
// an unhealthy target may be recovered elsewhere.
func TestExistingCrossNodeResumeTargetProbeErrorOnUnhealthyNodeFallsThrough(t *testing.T) {
	const id = "sb-probe-error-unhealthy"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "node-b-ip", Healthy: false})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: id, HostID: "node-b", HostIP: "node-b-ip"}, true
	}
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return nil, errors.New("list timeout")
	})

	rec := &pausesnap.Record{SandboxID: id, NodeID: "node-a", NodeIP: "origin-ip", Backend: "jfs", RemoteStatus: "ready"}
	_, _, ok, err := existingCrossNodeResumeTarget(context.Background(), rec, nil, "origin-ip")
	require.False(t, ok)
	require.NoError(t, err)
}

// TestExistingCrossNodeResumeTargetStaleRouteRequiresLiveProbe: a degraded
// route needs a live probe, otherwise fail closed.
func TestExistingCrossNodeResumeTargetStaleRouteRequiresLiveProbe(t *testing.T) {
	const id = "sb-stale-route"
	localcache.ResetRouteBreakerForTest()()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-d", IP: "node-d-ip", Healthy: true})
	localcache.SetSandboxCache(id, &localcache.SandboxCache{SandboxID: id, HostID: "node-c", HostIP: "node-c-ip"})
	localcache.ExpireSandboxCache(id)
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false }

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool { return false })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(_ context.Context, addr string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		if addr != "node-d-ip" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		listID := req.GetId()
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id: listID, Containers: []*cubebox.Container{{Id: listID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	rec := &pausesnap.Record{SandboxID: id, NodeID: "node-a", NodeIP: "origin-ip", Backend: "jfs", RemoteStatus: "ready"}

	// The request candidate is running: adopt it.
	nodeID, nodeIP, ok, err := existingCrossNodeResumeTarget(context.Background(), rec, nil, "node-d-ip")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "node-d", nodeID)
	require.Equal(t, "node-d-ip", nodeIP)

	// No candidate is running: fail closed rather than schedule.
	_, _, ok, err = existingCrossNodeResumeTarget(context.Background(), rec, nil, "origin-ip")
	require.False(t, ok)
	require.ErrorContains(t, err, "not authoritative")
}
