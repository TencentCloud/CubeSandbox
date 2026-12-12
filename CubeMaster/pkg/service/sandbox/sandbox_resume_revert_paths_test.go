// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// All three tests below prove the ctx-cancellation-safety of revertResume
// (context.WithoutCancel + 2s timeout) at the three remaining call sites.
// ctx cannot literally be pre-canceled at function entry for these: that
// would also fail the real pausesnap.BeginResume call before a marker is
// ever set (verified empirically -- gorm/sqlite does check ctx.Err()), so no
// revert would ever have anything to roll back and the test would be
// vacuous. Instead, each test lets BeginResume (or, for reconcileResuming,
// the pre-seeded RESUMING row) establish real state on a still-live ctx,
// then cancels ctx from inside the mock that makes the *next* step fail --
// matching how an internal caller with its own deadline (not Update, which
// always hands resumeFromPauseSnapshot a WithoutCancel ctx) could have its
// ctx expire mid-attempt.

// TestResumePeerAdoptionFailureRevertsResumingOnCanceledCtx: the peer
// adoption branch (existingCrossNodeResumeTarget finds a running peer) --
// BeginResume succeeds on a still-live ctx, then ctx is canceled right
// before commitResumeMove fails. The revert must still land.
func TestResumePeerAdoptionFailureRevertsResumingOnCanceledCtx(t *testing.T) {
	db := evacuationVolumeDB(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const id, snap = "sb-adopt-fail-canceled", "snap-adopt-fail-canceled"
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady,
		NodeID: "node-a", NodeIP: "10.0.0.1", Backend: "jfs", RemoteStatus: "ready",
	}).Error)

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	p.ApplyFuncReturn(existingCrossNodeResumeTarget, "node-b", "10.0.0.2", true, nil)
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{"HostID": "node-b", "SandboxIP": "10.30.0.1"}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p.ApplyFunc(commitResumeMove, func(context.Context, string, string, string, *types.CreateCubeSandboxReq) error {
		cancel() // the caller's own ctx expires while this durable update is in flight.
		return errors.New("db hiccup")
	})

	rsp := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{SandboxID: id, RequestID: "r", Action: "resume", InstanceType: "cubebox"}, "10.0.0.2")
	require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)

	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", id, snap).First(&row).Error)
	require.Equal(t, pausesnap.StatusReady, row.Status, "peer adoption failure must revert RESUMING back to READY even once ctx is canceled")
	require.Empty(t, row.LastError)
}

// TestResumePostLoopCleanupRevertsResumingOnCanceledCtx: createWithDispatchGuard
// returns an RPC error with a non-empty createdSandboxID (guarded) --
// cleanupFailedPauseResume confirms the half-created instance is gone, and
// the retained pause binding must revert to READY even though ctx was
// canceled between BeginResume (via the guard's before() callback, on a
// still-live ctx) and the RPC failure.
func TestResumePostLoopCleanupRevertsResumingOnCanceledCtx(t *testing.T) {
	db := evacuationVolumeDB(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const id, snap = "sb-cleanup-fail-canceled", "snap-cleanup-fail-canceled"
	// Pinned (xfs): resumePlacement reuses the pause record's own
	// node directly, so the dispatched target is the same as the origin and
	// no target-tombstone cleanup is needed.
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady,
		NodeID: "node-a", NodeIP: "10.0.0.1", Backend: "xfs",
	}).Error)

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rpcErr := errors.New("rpc transport failed")
	p.ApplyFunc(createWithDispatchGuard, func(dispatchCtx context.Context, _ string, req *cubebox.RunCubeSandboxRequest, _ []string, before func() error) (volumeCreateResult, error) {
		// before() runs the real pausesnap.BeginResume closure on a ctx that
		// is still live at this point.
		require.NoError(t, before())
		cancel() // ctx expires while the (guarded) Create RPC is in flight.
		return volumeCreateResult{
			rsp:              &cubebox.RunCubeSandboxResponse{RequestID: req.GetRequestID()},
			guarded:          true,
			createdSandboxID: "half-created-sandbox",
		}, rpcErr
	})
	p.ApplyFuncReturn(cleanupFailedPauseResume, true)
	p.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error {
		t.Error("same-host dispatch must not need a target tombstone drop")
		return nil
	})

	rsp := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{SandboxID: id, RequestID: "r", Action: "resume", InstanceType: "cubebox"}, "10.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)

	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", id, snap).First(&row).Error)
	require.Equal(t, pausesnap.StatusReady, row.Status, "the post-loop cleanup path must revert RESUMING back to READY even once ctx is canceled")
	require.Empty(t, row.LastError)
}

// TestReconcileResumingRevertsOnCanceledCtx: a RESUMING binding whose
// probe finds no container at all on the recorded cross-node target (the
// dispatched Create never reached Cubelet, or Cubelet lost it) must revert
// to READY, even when ctx is already canceled when resumeFromPauseSnapshot
// is called -- reconcileResuming runs before any BeginResume call, so unlike
// the other two paths here ctx can be canceled from the very start.
// TestReconcileResumingRevertsOnCanceledCtx: a RESUMING binding whose
// probe finds no container at all on the recorded cross-node target (the
// dispatched Create never reached Cubelet, or Cubelet lost it) must revert
// to READY, even when ctx is canceled while the probe is in flight.
// ctx cannot be pre-canceled at function entry here either: the preceding
// pausesnap.GetBySandbox read (unmocked, real) would itself fail with
// "context canceled" before ever reaching the RESUMING check, taking the
// generic "load pause snapshot" error path instead of reconcileResuming --
// so ctx starts live and is canceled from inside the probe mock instead,
// matching the other two tests' pattern.
func TestReconcileResumingRevertsOnCanceledCtx(t *testing.T) {
	db := evacuationVolumeDB(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const id, snap = "sb-reconcile-canceled", "snap-reconcile-canceled"
	marker, err := json.Marshal(pausesnap.ResumeDispatch{NodeID: "node-b", NodeIP: "10.0.0.2", RequestID: "req-dispatched"})
	require.NoError(t, err)
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusResuming, LastError: string(marker),
		NodeID: "node-a", NodeIP: "10.0.0.1", Backend: "jfs", RemoteStatus: "ready",
	}).Error)

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	p.ApplyFuncReturn(localcache.ResolveNodeIP, "10.0.0.2")
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	// Once reconcileResuming reverts, rec is READY in memory and
	// resumeFromPauseSnapshot immediately tries a fresh resume attempt on
	// the now-canceled ctx. Keep that continuation out of the way (no peer
	// to adopt, any placement) so it fails fast on its own -- real
	// pausesnap.BeginResume naturally errors on the canceled ctx (as proven
	// empirically), so no second marker is ever set and nothing but the
	// revert above touches the DB.
	p.ApplyFuncReturn(existingCrossNodeResumeTarget, "", "", false, nil)
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		return &restoreplace.Placement{NodeID: "node-c", NodeIP: "10.0.0.3", CrossNode: true}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// No container at all on the dispatched target: the Create never landed
	// (or Cubelet lost it) -- reconcileResuming's revert branch. ctx expires
	// while this probe is in flight.
	p.ApplyFunc(probeCubeletSandboxItem, func(context.Context, string, string) (*cubebox.CubeSandbox, *cubebox.Container, error) {
		cancel()
		return nil, nil, nil
	})

	rsp := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{SandboxID: id, RequestID: "r", Action: "resume", InstanceType: "cubebox"}, "10.0.0.1")
	require.NotEqual(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)

	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", id, snap).First(&row).Error)
	require.Equal(t, pausesnap.StatusReady, row.Status, "reconcileResuming must revert the interrupted RESUMING binding back to READY even once ctx is canceled")
	require.Empty(t, row.LastError)
}
