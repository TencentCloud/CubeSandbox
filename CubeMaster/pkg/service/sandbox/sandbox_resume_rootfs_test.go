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

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestResumeRootfsUnavailableMovesToPeer mirrors
// TestResumeCapacityRejectionMovesToPeer: the origin reports
// ExtResumeRootfsUnavailable instead of ExtResumeCapacityRejected, and the
// resume must move to the peer placement just the same way.
func TestResumeRootfsUnavailableMovesToPeer(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID = "sb-move-rootfs"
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
				Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"},
				ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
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

// TestResumeRootfsUnavailableOnEveryNodeFails: when every candidate node
// reports rootfs unavailable, the resume exhausts maxResumePlacementAttempts
// (3) and surfaces the Cubelet RootfsUnavailable code -- it is not rewritten,
// mirroring errorCodeRetry's handling of the create path.
func TestResumeRootfsUnavailableOnEveryNodeFails(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID = "sb-exhausted-rootfs"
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
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(), SandboxID: sandboxID,
			Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"},
			ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
		}, nil
	})
	p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
	p.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error { return nil })
	reverted := 0
	p.ApplyFunc(pausesnap.BeginResume, func(_ context.Context, _, _, nodeID, _, reqID string) (string, error) {
		return nodeID + ":" + reqID, nil
	})
	p.ApplyFunc(pausesnap.RevertResume, func(context.Context, string, string, string) error {
		reverted++
		return nil
	})
	p.ApplyFunc(pausesnap.FinishResume, func(context.Context, string, string, string) error { return nil })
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
	placementCalls := 0
	decidePauseResumePlacementFn = func(_ context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		placementCalls++
		switch placementCalls {
		case 1:
			require.Empty(t, in.ExcludeNodes)
			return &restoreplace.Placement{NodeID: "node-a", NodeIP: "origin-ip"}, nil
		case 2:
			require.Contains(t, in.ExcludeNodes, "node-a")
			return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
		default:
			require.Contains(t, in.ExcludeNodes, "node-b")
			return &restoreplace.Placement{NodeID: "node-c", NodeIP: "node-c-ip", CrossNode: true}, nil
		}
	}

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_RootfsUnavailable), res.Ret.RetCode)
	require.Equal(t, []string{"origin-ip", "node-b-ip", "node-c-ip"}, created, "exactly 3 attempts (maxResumePlacementAttempts)")
	// The first two rejections revert RESUMING inside the retry loop before
	// moving to the next node; the third (final, unretried) rejection reverts
	// it in the post-loop rejection path instead.
	require.Equal(t, 3, reverted)
}

// TestResumeRootfsUnavailableStaysWhenPinned mirrors
// TestResumeCapacityRejectionStaysWhenPinned: a local (xfs) snapshot cannot
// cross nodes, so a rootfs-unavailable rejection must not trigger placement.
func TestResumeRootfsUnavailableStaysWhenPinned(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: "sb-pinned-rootfs", SnapshotID: "snap-x", NodeID: "node-a", NodeIP: "origin-ip",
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
			Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist"},
			ExtInfo:   map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
		}, nil
	})
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		t.Fatal("a local snapshot must not be re-placed")
		return nil, nil
	}
	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: "sb-pinned-rootfs", InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_RootfsUnavailable), res.Ret.RetCode)
	require.Equal(t, 1, creates)
}

// TestResumeRetryReasonGuardSettlementGatesPlacement exercises
// resumeFromPauseSnapshot through createWithDispatchGuard directly (patched
// at that boundary, the same seam TestGuardedCreateRetriesAfterRootfsUnavailableSettlement
// and TestGuardedCreateDoesNotRetryUnsettledRootfsUnavailable exercise from the
// create path -- the deeper admission.BeginCreate/DB mechanics are covered
// there), covering the two guarded cases resumeRetryReason distinguishes: a
// settled guard (ExtVolumeAttachNotStarted observed by the volume-admission
// layer) still moves to the peer, while an unsettled one must not -- moving
// on would let the next node collide with a still-held reservation.
func TestResumeRetryReasonGuardSettlementGatesPlacement(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failureSettled bool
		wantMoved      bool
	}{
		{"settled guard moves to peer", true, true},
		{"unsettled guard does not move", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := evacuationVolumeDB(t)
			ctx := context.Background()
			t.Cleanup(localcache.ResetRouteBreakerForTest())
			const id = "sb-guard"

			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
			p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return &pausesnap.Record{
					SandboxID: id, SnapshotID: "snap-guard", NodeID: "node-a", NodeIP: "origin-ip",
					InstanceType: "cubebox", Status: "READY", Backend: "jfs", RemoteStatus: "ready",
				}, nil
			})
			p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
			p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				return &cubebox.ListCubeSandboxResponse{}, nil
			})
			p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
			p.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error { return nil })
			p.ApplyFunc(pausesnap.BeginResume, func(_ context.Context, _, _, nodeID, _, reqID string) (string, error) {
				return nodeID + ":" + reqID, nil
			})
			reverted := 0
			p.ApplyFunc(pausesnap.RevertResume, func(context.Context, string, string, string) error {
				reverted++
				return nil
			})
			p.ApplyFunc(pausesnap.FinishResume, func(context.Context, string, string, string) error { return nil })
			p.ApplyFunc(rebaseResumePolicy, func(context.Context, *types.UpdateRequest) error { return nil })
			p.ApplyFunc(refreshProxyMapAfterResume, func(context.Context, string, string, string, *cubebox.RunCubeSandboxResponse) error { return nil })
			p.ApplyFuncReturn(commitResumeMove, nil)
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
			placementCalls := 0
			decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
				placementCalls++
				return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
			}
			calls := 0
			p.ApplyFunc(createWithDispatchGuard, func(_ context.Context, endpoint string, req *cubebox.RunCubeSandboxRequest, _ []string, before func() error) (volumeCreateResult, error) {
				calls++
				require.NoError(t, before())
				if calls == 1 {
					return volumeCreateResult{
						rsp: &cubebox.RunCubeSandboxResponse{
							RequestID: req.GetRequestID(),
							Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist"},
							ExtInfo:   map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
						},
						guarded:        true,
						failureSettled: tc.failureSettled,
					}, nil
				}
				return volumeCreateResult{
					rsp: &cubebox.RunCubeSandboxResponse{
						RequestID: req.GetRequestID(), SandboxID: id, SandboxIP: "10.1.0.9",
						Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
					},
					guarded:          true,
					createdSandboxID: id,
				}, nil
			})

			res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: id, InstanceType: "cubebox"}, "origin-ip")
			// resumePlacement itself (attempt 0) delegates to
			// decidePauseResumePlacementFn when the backend can cross nodes, so
			// placementCalls counts attempt 0's placement too, not just a retry's.
			if tc.wantMoved {
				require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
				require.Equal(t, 2, calls)
				require.Equal(t, 2, placementCalls)
				require.Equal(t, 1, reverted)
			} else {
				require.Equal(t, int(cubeleterrorcode.ErrorCode_RootfsUnavailable), res.Ret.RetCode)
				require.Equal(t, 1, calls)
				require.Equal(t, 1, placementCalls, "no retry placement beyond attempt 0's own")
				// Nothing was created, so RESUMING reverts to READY regardless of
				// guard settlement; settlement only gates whether a *retry* on
				// another node is safe.
				require.Equal(t, 1, reverted)
			}
		})
	}
}

// TestResumeNoSpaceLeftWithRootfsFlagMovesToPeer covers the mixed-version
// signal: Cubelet rewrites a disk-full rootfs failure's code back to
// NoSpaceLeftOnDevice (for old-Master compatibility) but still sets
// ExtResumeRootfsUnavailable. resumeRetryReason/resumeRootfsUnavailable key
// only on that ExtInfo flag, not the ret code, so the resume loop must still
// move to the peer exactly as it would for a bare RootfsUnavailable code.
func TestResumeNoSpaceLeftWithRootfsFlagMovesToPeer(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID = "sb-move-nospace"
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
				Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_NoSpaceLeftOnDevice, RetMsg: "pmem file not exist and download failed: no space left on device"},
				ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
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

// TestResumeRootfsUnavailableStopsWhenCallerDeadlineSpent: the first attempt
// reports RootfsUnavailable, and the ctx resumeFromPauseSnapshot was called
// with is canceled while Cubelet is "in flight" (from inside the
// CreatePrepared stub). On the real API path Update() always runs this on a
// context.WithoutCancel derivative, so an HTTP client disconnect can no
// longer reach here -- but resumeFromPauseSnapshot itself has no such
// guarantee from its other callers (e.g. an idle-wake reconciliation with its
// own deadline), so this exercises the same ctx.Err() check generically: the
// loop still reverts RESUMING back to READY (on a context detached from
// whatever ctx it was given, so the revert itself is not aborted), but must
// not place or create again once it observes ctx.Err(). Uses real
// pausesnap.BeginResume/RevertResume/GetBySandbox against
// evacuationVolumeDB's PauseSnapshotRecord table so the final READY status
// is asserted from the DB itself, not a stub.
func TestResumeRootfsUnavailableStopsWhenCallerDeadlineSpent(t *testing.T) {
	db := evacuationVolumeDB(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID, snapID = "sb-caller-gone", "snap-caller-gone"
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: sandboxID, SnapshotID: snapID, Status: pausesnap.StatusReady,
		NodeID: "node-a", NodeIP: "origin-ip", InstanceType: "cubebox", Backend: "jfs", RemoteStatus: "ready",
	}).Error)

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{}, nil)
	p.ApplyFuncReturn(localcache.RouteReadHealthy, true)
	origGetProxy := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false }
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	placementCalls := 0
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		placementCalls++
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, _ string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		require.NoError(t, before(), "BeginResume (real, against the test DB) must succeed before dispatch")
		// Simulate the caller giving up while this attempt is in flight.
		cancel()
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(),
			Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"},
			ExtInfo:   map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
		}, nil
	})

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")

	require.Equal(t, int(cubeleterrorcode.ErrorCode_RootfsUnavailable), res.Ret.RetCode)
	require.Equal(t, 1, createCalls, "the caller going away must stop the loop before a second node is tried")
	// resumePlacement (attempt 0's own placement) already delegates to
	// decidePauseResumePlacementFn once, same as the other resume tests; the
	// assertion here is that there is no *second* (retry) placement call.
	require.Equal(t, 1, placementCalls, "no retry placement once ctx is done")

	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", sandboxID, snapID).First(&row).Error)
	require.Equal(t, pausesnap.StatusReady, row.Status, "the revert (on a context detached from the canceled caller) must still land")
	require.Empty(t, row.LastError)
}

// TestResumeLockLostBeforeDispatchLeavesNoResumingBinding: when the resume
// lock is already lost when the dispatch would start, the reservation must
// not be written at all. CreatePrepared's connection dial ignores the
// context, so without the pre-dispatch check BeginResume could flip the
// binding to RESUMING for a Create that never leaves this process, leaving
// reconcileResuming to clean it up on the next resume.
func TestResumeLockLostBeforeDispatchLeavesNoResumingBinding(t *testing.T) {
	db := evacuationVolumeDB(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID, snapID = "sb-lock-lost-dispatch", "snap-lock-lost-dispatch"
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: sandboxID, SnapshotID: snapID, Status: pausesnap.StatusReady,
		NodeID: "node-a", NodeIP: "origin-ip", InstanceType: "cubebox", Backend: "jfs", RemoteStatus: "ready",
	}).Error)

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{}, nil)
	p.ApplyFuncReturn(localcache.RouteReadHealthy, true)
	origGetProxy := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false }
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
	}

	// The whole resume runs under an already-lost KeepAlive lock.
	heldCtx := sandboxlock.HeldContextForTest(sandboxlock.ErrLockLost)
	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(context.Context, string, *cubebox.RunCubeSandboxRequest, func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		return &cubebox.RunCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})

	res := resumeFromPauseSnapshot(heldCtx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")

	require.Zero(t, createCalls, "no Create may be attempted once the lock is already lost")
	require.NotEqual(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode, "a resume that never dispatched must not report success")
	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", sandboxID, snapID).First(&row).Error)
	require.Equal(t, pausesnap.StatusReady, row.Status, "the binding must stay READY: BeginResume was never called")
	require.Empty(t, row.LastError)
}
