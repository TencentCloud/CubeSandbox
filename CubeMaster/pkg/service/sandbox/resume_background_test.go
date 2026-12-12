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
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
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

func TestResumeDispatchBudgetDefaultsAndConfigured(t *testing.T) {
	p := gomonkey.NewPatches()
	defer p.Reset()

	p.ApplyFunc(config.GetConfig, func() *config.Config { return nil })
	require.Equal(t, defaultResumeDispatchBudget, resumeDispatchBudget())

	p.ApplyFunc(config.GetConfig, func() *config.Config { return &config.Config{CubeletConf: nil} })
	require.Equal(t, defaultResumeDispatchBudget, resumeDispatchBudget())

	p.ApplyFunc(config.GetConfig, func() *config.Config { return &config.Config{CubeletConf: &config.CubeletConf{}} })
	require.Equal(t, defaultResumeDispatchBudget, resumeDispatchBudget())

	p.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{CreateTimeoutInsec: 42}}
	})
	require.Equal(t, 42*time.Second, resumeDispatchBudget())
}

func resumeBackgroundTestRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)
	wrapper := wrapredis.GetRedisConnPoolWrap("resume-background-test", &config.RedisConf{
		Nodes: mr.Addr(), MaxRetry: 1,
	})
	t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })
	p.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{RedisConf: &config.RedisConf{Nodes: mr.Addr()}}
	})
	return mr
}

func TestResumeBackgroundDoneMarkThenClaimIsOneShot(t *testing.T) {
	resumeBackgroundTestRedis(t)
	ctx := context.Background()
	const id = "sb-mark-claim"

	require.False(t, claimResumeBackgroundDone(ctx, id), "nothing marked yet")

	markResumeBackgroundDone(ctx, id, "req-1")
	require.True(t, claimResumeBackgroundDone(ctx, id), "the first claim must consume the mark")
	require.False(t, claimResumeBackgroundDone(ctx, id), "a second claim must find nothing left")
}

func TestResumeBackgroundDoneClearDropsAPendingMark(t *testing.T) {
	resumeBackgroundTestRedis(t)
	ctx := context.Background()
	const id = "sb-clear"

	markResumeBackgroundDone(ctx, id, "req-1")
	clearResumeBackgroundDone(ctx, id)
	require.False(t, claimResumeBackgroundDone(ctx, id), "a cleared mark must not be claimable")
}

func TestResumeBackgroundDoneWithoutRedisIsSafe(t *testing.T) {
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(config.GetConfig, func() *config.Config { return &config.Config{RedisConf: nil} })
	ctx := context.Background()
	markResumeBackgroundDone(ctx, "sb-no-redis", "req-1") // must not panic
	require.False(t, claimResumeBackgroundDone(ctx, "sb-no-redis"))
	clearResumeBackgroundDone(ctx, "sb-no-redis") // must not panic
}

// TestResumeAlreadyRunningClaimsBackgroundDoneViaLostBinding covers the
// branch where the pause binding is already gone (ErrNotFound) and a live
// instance is found running: without a claimable background-done record,
// the caller sees "already running"; with one, the caller instead gets the
// background resume's own success.
func TestResumeAlreadyRunningClaimsBackgroundDoneViaLostBinding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claimed bool
		wantOK  bool
	}{
		{"no background-done record", false, false},
		{"claims the background-done record", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return nil, pausesnap.ErrNotFound
			})
			p.ApplyFunc(runningHostForLostResume, func(context.Context, string, string) string {
				return "10.0.0.5"
			})
			origClaim := claimResumeBackgroundDoneFn
			t.Cleanup(func() { claimResumeBackgroundDoneFn = origClaim })
			claimCalls := 0
			claimResumeBackgroundDoneFn = func(context.Context, string) bool {
				claimCalls++
				return tc.claimed
			}

			res := resumeFromPauseSnapshot(context.Background(), &types.UpdateRequest{RequestID: "r", SandboxID: "sb-lost-binding", InstanceType: "cubebox"}, "origin-ip")
			require.Equal(t, 1, claimCalls)
			if tc.wantOK {
				require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
			} else {
				require.Equal(t, int(cubeleterrorcode.ErrorCode_TaskStateInvalid), res.Ret.RetCode)
				require.Contains(t, res.Ret.RetMsg, "already running")
			}
		})
	}
}

// TestResumeAlreadyRunningClaimsBackgroundDoneViaHealError covers the other
// "already running" source: recoverTimedOutPauseForResume (reconciling a
// FAILED binding) itself concludes errResumeAlreadyRunning. Same claim gate.
func TestResumeAlreadyRunningClaimsBackgroundDoneViaHealError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claimed bool
		wantOK  bool
	}{
		{"no background-done record", false, false},
		{"claims the background-done record", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return &pausesnap.Record{SandboxID: "sb-heal-already-running", Status: pausesnap.StatusFailed}, nil
			})
			p.ApplyFunc(recoverTimedOutPauseForResume, func(context.Context, *types.UpdateRequest, *pausesnap.Record, string) (*pausesnap.Record, error) {
				return nil, errResumeAlreadyRunning
			})
			origClaim := claimResumeBackgroundDoneFn
			t.Cleanup(func() { claimResumeBackgroundDoneFn = origClaim })
			claimCalls := 0
			claimResumeBackgroundDoneFn = func(context.Context, string) bool {
				claimCalls++
				return tc.claimed
			}

			res := resumeFromPauseSnapshot(context.Background(), &types.UpdateRequest{RequestID: "r", SandboxID: "sb-heal-already-running", InstanceType: "cubebox"}, "origin-ip")
			require.Equal(t, 1, claimCalls)
			if tc.wantOK {
				require.Equal(t, int(errorcode.ErrorCode_Success), res.Ret.RetCode)
			} else {
				require.Equal(t, int(cubeleterrorcode.ErrorCode_TaskStateInvalid), res.Ret.RetCode)
				require.Contains(t, res.Ret.RetMsg, "already running")
			}
		})
	}
}

// TestResumeDispatchBudgetStopsRetryOnceSpent: the resume dispatch budget is
// configured tiny, and the first node's attempt itself takes longer than the
// budget (simulating a slow rootfs fetch). Once the budget is spent, the
// loop must not place or create on another node even though the first
// node's own failure would otherwise be retryable.
func TestResumeDispatchBudgetStopsRetryOnceSpent(t *testing.T) {
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{CreateTimeoutInsec: 1}}
	})

	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID = "sb-budget-spent"
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox", RestartPolicy: "Never", Backend: "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	require.NoError(t, sandboxstatus.UpdateHost(ctx, sandboxID, "node-a", "Never"))
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: sandboxID, SnapshotID: "snap-budget", NodeID: "node-a", NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "jfs", RemoteStatus: "ready",
		}, nil
	})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	p.ApplyFunc(pausesnap.BeginResume, func(_ context.Context, _, _, nodeID, _, reqID string) (string, error) {
		return nodeID + ":" + reqID, nil
	})
	p.ApplyFunc(pausesnap.RevertResume, func(context.Context, string, string, string) error { return nil })
	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, endpoint string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		require.NoError(t, before())
		// Outlive the 1-second budget before returning the (otherwise
		// retryable) failure, as a slow rootfs fetch would.
		time.Sleep(1100 * time.Millisecond)
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(), SandboxID: sandboxID,
			Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"},
			ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
		}, nil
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

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_RootfsUnavailable), res.Ret.RetCode)
	require.Equal(t, 1, createCalls, "the spent budget must stop the loop after the first (slow) attempt")
	require.Equal(t, 1, placementCalls, "no retry placement once the dispatch budget is spent")
}

// TestResumeDispatchBudgetSpentPreDispatchNotReportedAsLockLoss: the budget
// is already spent when the second placement attempt would reserve its
// dispatch, so the pre-dispatch check's "budget spent, dispatch not started"
// path runs. A spent budget still holds the lock, so the answer must not
// claim the lifecycle lock was lost.
func TestResumeDispatchBudgetSpentPreDispatchNotReportedAsLockLoss(t *testing.T) {
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{CreateTimeoutInsec: 1}}
	})

	db := evacuationVolumeDB(t)
	ctx := context.Background()
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	const sandboxID = "sb-budget-pre-dispatch"
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox", RestartPolicy: "Never", Backend: "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	require.NoError(t, sandboxstatus.UpdateHost(ctx, sandboxID, "node-a", "Never"))
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID: sandboxID, SnapshotID: "snap-budget-pre", NodeID: "node-a", NodeIP: "origin-ip",
			InstanceType: "cubebox", Status: "READY", Backend: "jfs", RemoteStatus: "ready",
		}, nil
	})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		return &cubebox.ListCubeSandboxResponse{}, nil
	})
	p.ApplyFunc(pausesnap.BeginResume, func(_ context.Context, _, _, nodeID, _, reqID string) (string, error) {
		return nodeID + ":" + reqID, nil
	})
	p.ApplyFunc(pausesnap.RevertResume, func(context.Context, string, string, string) error { return nil })
	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, endpoint string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		require.NoError(t, before())
		if createCalls == 1 {
			// The first attempt spends most (not all) of the 1-second
			// budget, as a slow rootfs fetch would, and returns a retryable
			// rejection: the post-attempt budget check must still pass so
			// the loop enters a second placement whose dispatch reservation
			// then finds the budget spent.
			time.Sleep(800 * time.Millisecond)
			return &cubebox.RunCubeSandboxResponse{
				RequestID: req.GetRequestID(), SandboxID: sandboxID,
				Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"},
				ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
			}, nil
		}
		t.Fatal("no second dispatch may start once the budget is spent")
		return nil, nil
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
		// The second placement is decided before its dispatch reservation:
		// sleeping here spends what is left of the 1s budget after the
		// first attempt, so the pre-dispatch check sees dispatchCtx.Err()
		// with a DeadlineExceeded cause, not a lock loss.
		if placementCalls == 2 {
			time.Sleep(1200 * time.Millisecond)
		}
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "node-b-ip", CrossNode: true}, nil
	}

	res := resumeFromPauseSnapshot(ctx, &types.UpdateRequest{RequestID: "r", SandboxID: sandboxID, InstanceType: "cubebox"}, "origin-ip")
	require.Equal(t, 1, createCalls, "only the first attempt may dispatch")
	require.Equal(t, 2, placementCalls, "the retry placement runs but its dispatch must not start")
	require.NotContains(t, res.Ret.RetMsg, "sandbox lifecycle lock lost",
		"a budget spent before a dispatch must be reported as a spent budget, not as a lost lock")
	require.Contains(t, res.Ret.RetMsg, "dispatch budget spent")
}
