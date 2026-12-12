// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestResumeStopsDispatchingWhenLockLost drives resumeFromPauseSnapshot
// inside the real, exported sandboxlock.WithLock (backed by miniredis,
// KeepAlive on, matching how Update wires the resume lock). While the first
// Cubelet dispatch is in flight, something else steals the lock key (a
// crashed-then-resurrected holder, a manual redis edit, anything) -- the
// in-flight dispatch ctx must be canceled (observed directly inside the
// CreatePrepared stub), and once that attempt's own retryable failure
// (RootfsUnavailable, a movable s3/ready backend) would otherwise move to
// another node, the loop must not: no second placement, no second Create,
// and the pause record must still end up READY.
func TestResumeStopsDispatchingWhenLockLost(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID, snapID = "sb-lock-lost", "snap-lock-lost"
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
	wrapper := wrapredis.GetRedisConnPoolWrap("lock-lost-test", &config.RedisConf{Nodes: mr.Addr(), MaxRetry: 1})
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

	type createOutcome struct {
		dispatchCtxDone bool
		dispatchCause   error
	}
	createCalls := 0
	outcomeCh := make(chan createOutcome, 1)
	p.ApplyFunc(cubelet.CreatePrepared, func(dispatchCtx context.Context, _ string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		_ = before() // reserves (BeginResume) before dispatch, as production does.
		// Someone else overwrites the lock key: a crashed-then-resurrected
		// holder, or a manual redis edit -- the renewer's next tick must
		// find the token mismatch and cancel this attempt's dispatch ctx.
		_, _ = wrapper.Do("SET", rediskey.LockSandbox(sandboxID), "stolen-token")
		var done bool
		select {
		case <-dispatchCtx.Done():
			done = true
		case <-time.After(2 * time.Second):
			done = false
		}
		outcomeCh <- createOutcome{dispatchCtxDone: done, dispatchCause: context.Cause(dispatchCtx)}
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(), SandboxID: sandboxID,
			Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"},
			ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
		}, nil
	})

	rspCh := make(chan *types.Res, 1)
	lockErrCh := make(chan error, 1)
	heldCh := make(chan context.Context, 1)
	go func() {
		lockErrCh <- sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{TTL: 300 * time.Millisecond, KeepAlive: true}, func(lockedCtx context.Context) error {
			heldCh <- sandboxlock.HeldContext(lockedCtx)
			rspCh <- resumeFromPauseSnapshot(lockedCtx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
			return nil
		})
	}()
	held := <-heldCh

	var outcome createOutcome
	select {
	case outcome = <-outcomeCh:
	case <-time.After(5 * time.Second):
		t.Fatal("CreatePrepared was never dispatched")
	}
	require.True(t, outcome.dispatchCtxDone, "the in-flight dispatch ctx must be canceled once the lock is lost")
	// dispatchCtx itself is a plain WithDeadline derivative canceled via its
	// own cancel func (no custom cause); the lock-loss cause lives on the
	// HeldContext it was derived from.
	require.ErrorIs(t, context.Cause(held), sandboxlock.ErrLockLost)

	var rsp *types.Res
	select {
	case rsp = <-rspCh:
	case <-time.After(5 * time.Second):
		t.Fatal("resumeFromPauseSnapshot never returned")
	}
	require.NoError(t, <-lockErrCh)

	require.Equal(t, int(cubeleterrorcode.ErrorCode_RootfsUnavailable), rsp.Ret.RetCode)
	require.Equal(t, 1, createCalls, "losing the lock must stop dispatch after the in-flight attempt, not retry")
	require.Equal(t, 1, placementCalls, "no retry placement once the lock is lost")

	var row models.PauseSnapshotRecord
	require.NoError(t, db.Where("sandbox_id = ? AND snapshot_id = ?", sandboxID, snapID).First(&row).Error)
	require.Equal(t, pausesnap.StatusReady, row.Status, "the record must end READY even though the lock was lost mid-attempt")
}
