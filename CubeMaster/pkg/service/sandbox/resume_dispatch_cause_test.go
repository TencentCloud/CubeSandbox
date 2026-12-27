// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// ── C: dispatchContext synchronously reflects an already-lost HeldContext ──

// TestDispatchContextWithAlreadyLostHeldContextIsDoneSynchronously drives
// dispatchContext from inside a real sandboxlock.WithLock(KeepAlive) once
// HeldContext has already observed the lock lost (the key was stolen and
// the renewer's own timer already canceled it). dispatchContext must check
// held.Err() synchronously -- ctx.Err() on the returned context must be
// non-nil the instant the call returns, with no goroutine scheduling in
// between, and its cause must be sandboxlock.ErrLockLost.
func TestDispatchContextWithAlreadyLostHeldContextIsDoneSynchronously(t *testing.T) {
	mr := miniredis.RunT(t)
	wrapper := wrapredis.GetRedisConnPoolWrap("dispatch-ctx-lost-test", &config.RedisConf{Nodes: mr.Addr(), MaxRetry: 1})
	t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })

	const sandboxID = "sb-dispatch-ctx-lost"

	type result struct {
		errImmediatelyNonNil bool
		cause                error
	}
	resultCh := make(chan result, 1)
	lockErrCh := make(chan error, 1)
	go func() {
		lockErrCh <- sandboxlock.WithLock(context.Background(), sandboxID, sandboxlock.Options{TTL: 100 * time.Millisecond, KeepAlive: true}, func(lockedCtx context.Context) error {
			held := sandboxlock.HeldContext(lockedCtx)
			_, _ = wrapper.Do("SET", rediskey.LockSandbox(sandboxID), "stolen-token")
			<-held.Done() // wait until the renewer's own timer has declared it lost.

			dctx, cancel := dispatchContext(lockedCtx, time.Now().Add(time.Hour))
			defer cancel()
			resultCh <- result{errImmediatelyNonNil: dctx.Err() != nil, cause: context.Cause(dctx)}
			return nil
		})
	}()

	res := <-resultCh
	require.NoError(t, <-lockErrCh)
	require.True(t, res.errImmediatelyNonNil, "dispatchContext must return an already-Done ctx when HeldContext is already lost, with no dispatch ever started")
	require.ErrorIs(t, res.cause, sandboxlock.ErrLockLost)
}

// ── D: withDispatchCause ────────────────────────────────────────────────────

func TestWithDispatchCauseAddsLockLostCauseToAPlainError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(sandboxlock.ErrLockLost)

	original := errors.New("dispatch failed")
	got := withDispatchCause(ctx, original)

	require.ErrorIs(t, got, original)
	require.Contains(t, got.Error(), "lock lost")
}

func TestWithDispatchCauseLeavesACodedErrorUnchanged(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(sandboxlock.ErrLockLost)

	coded := ret.Err(errorcode.ErrorCode_ReqCubeAPIFailed, "cubelet rejected the request")
	got := withDispatchCause(ctx, coded)

	require.Same(t, coded, got)
}

func TestWithDispatchCauseLeavesTheErrorUnchangedWhenCtxIsNotDone(t *testing.T) {
	original := errors.New("dispatch failed")
	got := withDispatchCause(context.Background(), original)

	require.Same(t, original, got)
}

func TestWithDispatchCauseLeavesTheErrorUnchangedOnAPlainCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	original := errors.New("dispatch failed")
	got := withDispatchCause(ctx, original)

	require.Same(t, original, got)
}

// TestResumeAnswerMentionsTheLockLossWhenDispatchIsCanceledByIt drives the
// same lock-loss sequence as TestResumeStopsDispatchingWhenLockLost
// (sandbox_resume_lock_loss_test.go), but through withDispatchCause's own
// wrapping path: the stub returns a plain error (not a structured response)
// as a real gRPC client call would once its ctx is canceled, so
// resumeFromPauseSnapshot's answer must say so via err.Error(), not a bare
// "context canceled".
func TestResumeAnswerMentionsTheLockLossWhenDispatchIsCanceledByIt(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID, snapID = "sb-lock-lost-cause", "snap-lock-lost-cause"
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: sandboxID, SnapshotID: snapID, Status: pausesnap.StatusReady,
		NodeID: "node-a", NodeIP: "origin-ip", InstanceType: "cubebox", Backend: "jfs", RemoteStatus: "ready",
	}).Error)
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox", RestartPolicy: "Never", Backend: "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "origin-ip"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	mr := miniredis.RunT(t)
	wrapper := wrapredis.GetRedisConnPoolWrap("lock-lost-cause-test", &config.RedisConf{Nodes: mr.Addr(), MaxRetry: 1})
	t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })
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

	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(dispatchCtx context.Context, _ string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		_ = before() // reserves (BeginResume) before dispatch, as production does.
		_, _ = wrapper.Do("SET", rediskey.LockSandbox(sandboxID), "stolen-token")
		<-dispatchCtx.Done() // as a real gRPC call would once its ctx is canceled.
		return nil, dispatchCtx.Err()
	})

	rspCh := make(chan *types.Res, 1)
	lockErrCh := make(chan error, 1)
	go func() {
		lockErrCh <- sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{TTL: 300 * time.Millisecond, KeepAlive: true}, func(lockedCtx context.Context) error {
			rspCh <- resumeFromPauseSnapshot(lockedCtx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
			return nil
		})
	}()

	var rsp *types.Res
	select {
	case rsp = <-rspCh:
	case <-time.After(5 * time.Second):
		t.Fatal("resumeFromPauseSnapshot never returned")
	}
	require.NoError(t, <-lockErrCh)

	require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "lock lost", "the resume answer must mention the lock loss, not a bare \"context canceled\": %s", rsp.Ret.RetMsg)
	require.Equal(t, 1, createCalls)
}

// ── E: losing the lock mid-attempt leaves the record RESUMING for reconcile ─

// TestResumeLeavesRecordResumingWhenDispatchErrorsOutAfterLockLoss covers the
// production-like path distinct from TestResumeStopsDispatchingWhenLockLost:
// there, CreatePrepared returned a *structured response* with an error code
// (RootfsUnavailable), which the existing revert-to-READY cleanup handles.
// Here CreatePrepared returns a plain Go error (as a real gRPC call would
// once its ctx is canceled), so there is no response to report a
// createdSandboxID for cleanup to target -- the pause record must stay
// RESUMING, left for the next call's reconcile, and only one Create must
// have been attempted.
func TestResumeLeavesRecordResumingWhenDispatchErrorsOutAfterLockLoss(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID, snapID = "sb-resuming-left", "snap-resuming-left"
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: sandboxID, SnapshotID: snapID, Status: pausesnap.StatusReady,
		NodeID: "node-a", NodeIP: "origin-ip", InstanceType: "cubebox", Backend: "jfs", RemoteStatus: "ready",
	}).Error)
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox", RestartPolicy: "Never", Backend: "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "origin-ip"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	mr := miniredis.RunT(t)
	wrapper := wrapredis.GetRedisConnPoolWrap("resuming-left-test", &config.RedisConf{Nodes: mr.Addr(), MaxRetry: 1})
	t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })

	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })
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

	placementCalls := 0
	origPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = origPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		placementCalls++
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
	}

	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(dispatchCtx context.Context, _ string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		_ = before() // reserves (BeginResume) before dispatch, as production does -- marker becomes RESUMING.
		_, _ = wrapper.Do("SET", rediskey.LockSandbox(sandboxID), "stolen-token")
		<-dispatchCtx.Done()
		// No response at all, as a real gRPC call fails once its ctx is
		// canceled -- there is no createdSandboxID for any cleanup to target.
		return nil, dispatchCtx.Err()
	})

	rspCh := make(chan *types.Res, 1)
	lockErrCh := make(chan error, 1)
	go func() {
		lockErrCh <- sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{TTL: 300 * time.Millisecond, KeepAlive: true}, func(lockedCtx context.Context) error {
			rspCh <- resumeFromPauseSnapshot(lockedCtx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
			return nil
		})
	}()

	var rsp *types.Res
	select {
	case rsp = <-rspCh:
	case <-time.After(5 * time.Second):
		t.Fatal("resumeFromPauseSnapshot never returned")
	}
	require.NoError(t, <-lockErrCh)

	require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)
	require.Equal(t, 1, createCalls, "losing the lock must stop dispatch after the in-flight attempt, not retry")
	require.Equal(t, 1, placementCalls, "no retry placement once the lock is lost")

	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", sandboxID, snapID).First(&row).Error)
	require.Equal(t, pausesnap.StatusResuming, row.Status, "with no response to clean up against, the record must stay RESUMING for the next call's reconcile")
}
