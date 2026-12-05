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
)

func TestResumeAdoptsAlreadyRunningTarget(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	const sandboxID = "sb"
	require.NoError(t, sandboxstatus.UpdateHost(ctx, sandboxID, "node-a", "OnFailure"))
	localcache.DeleteSandboxCache(sandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "node-b-ip"})

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: sandboxID, SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "s3", RemoteStatus: "ready",
		}, nil
	})
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, runningList(t))
	p.ApplyFunc(cubelet.Create, func(context.Context, string, *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
		t.Fatal("the breadcrumb replay must not create")
		return nil, nil
	})
	p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
	p.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error { return nil })
	deleteCalls := 0
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{"HostID": "node-b", "SandboxIP": "192.0.2.1"}, nil)
	p.ApplyFuncReturn(pausesnap.BeginResume, "reserved", nil)
	p.ApplyFunc(pausesnap.FinishResume, func(_ context.Context, id, snap, marker string) error {
		require.Equal(t, sandboxID, id)
		require.Equal(t, "snap-x", snap)
		require.Equal(t, "reserved", marker)
		deleteCalls++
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
	placementCalls := 0
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		placementCalls++
		return &restoreplace.Placement{NodeID: "node-c", NodeIP: "node-c-ip", CrossNode: true}, nil
	}
	origCleanup := cleanupPausePackageAfterResume
	t.Cleanup(func() { cleanupPausePackageAfterResume = origCleanup })
	cleanupPausePackageAfterResume = func(context.Context, string, string, string, string, string) {}

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID}, "node-b-ip")
	require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
	require.Zero(t, placementCalls, "an existing instance must not be re-placed")
	require.Equal(t, 1, deleteCalls)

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
		return &pausesnap.Record{SandboxID: "sb", NodeID: "node-a", NodeIP: "origin-ip", Backend: "s3", RemoteStatus: "ready"}
	}
	hostMount := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationHostDirMount: `[{"hostPath":"/data","mountPath":"/mnt"}]`,
	}}
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "node-b-ip"})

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
