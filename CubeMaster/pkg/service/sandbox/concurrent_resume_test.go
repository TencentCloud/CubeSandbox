// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestConcurrentResumesPlaceOnlyOnce drives two real, concurrent
// Update(resume) calls for the same sandbox through the real sandboxlock
// (backed by miniredis, KeepAlive on, exactly as Update wires it) and real
// pausesnap state. The first call holds the lock inside its Cubelet
// CreatePrepared dispatch; the second must block waiting for the lock (never
// dispatch its own Create) and, once the first finishes and releases,
// proceed through resumeFromPauseSnapshot's "already running" path --
// Cubelet Create must have been called exactly once in total, matching the
// acceptance criterion "two concurrent resumes place only once".
func TestConcurrentResumesPlaceOnlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name           string
		firstCanceled  bool
		wantSecondCode int
	}{
		{"first caller gone: second sees already-running", true, int(cubeleterrorcode.ErrorCode_TaskStateInvalid)},
		{"first caller stayed: second sees already-running", false, int(cubeleterrorcode.ErrorCode_TaskStateInvalid)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := evacuationVolumeDB(t)
			const sandboxID, snapID = "sb-concurrent-resume", "snap-concurrent-resume"
			require.NoError(t, db.Create(&models.PauseSnapshotRecord{
				SandboxID: sandboxID, SnapshotID: snapID, Status: pausesnap.StatusReady,
				NodeID: "node-a", NodeIP: "127.0.0.1", InstanceType: "cubebox", Backend: "xfs",
			}).Error)
			require.NoError(t, sandboxspec.Put(context.Background(), sandboxID, &types.CreateCubeSandboxReq{
				InstanceType: "cubebox", RestartPolicy: "Never", Backend: "xfs",
			}, sandboxspec.PutOptions{HostID: "node-a"}))

			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "127.0.0.1"})
			t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
			t.Cleanup(localcache.ResetRouteBreakerForTest())

			mr := miniredis.RunT(t)
			wrapper := wrapredis.GetRedisConnPoolWrap("concurrent-resume-test", &config.RedisConf{Nodes: mr.Addr(), MaxRetry: 1})
			t.Cleanup(func() { _ = wrapper.RedisConnPool.Close() })

			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(wrapredis.GetRedis, func() *wrapredis.RedisWrap { return wrapper })
			// Host resolution (route cache / pause-binding lookup) is not
			// what this test exercises; keep it trivially authoritative for
			// both calls so the lock behavior is what's under test.
			p.ApplyFunc(resolveSandboxHostAuthoritative, func(context.Context, string) (string, string, hostSource) {
				return "node-a", "127.0.0.1", hostSourcePause
			})
			p.ApplyFunc(config.GetConfig, func() *config.Config {
				return &config.Config{Common: &config.CommonConf{}, RedisConf: &config.RedisConf{Nodes: mr.Addr()},
					CubeletConf: &config.CubeletConf{CreateTimeoutInsec: 600}}
			})
			p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
			p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
			p.ApplyFunc(cubeproxy.InvalidateBackendCache, func(context.Context, string, string) error { return nil })
			p.ApplyFunc(pausesnap.DropPausedTombstone, func(context.Context, string, string, string) error { return nil })
			p.ApplyFunc(rebaseResumePolicy, func(context.Context, *types.UpdateRequest) error { return nil })
			p.ApplyFunc(refreshProxyMapAfterResume, func(context.Context, string, string, string, *cubebox.RunCubeSandboxResponse) error { return nil })
			origGetProxy := getSandboxProxyMapFn
			t.Cleanup(func() { getSandboxProxyMapFn = origGetProxy })
			getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) { return nil, false }
			origCleanup := cleanupPausePackageAfterResume
			t.Cleanup(func() { cleanupPausePackageAfterResume = origCleanup })
			cleanupPausePackageAfterResume = func(context.Context, string, string, string, string, string) {}
			// The second call's resumeFromPauseSnapshot reaches this only
			// after the binding is gone (the first call's success deleted
			// it); the sandbox really is running on node-a by then.
			p.ApplyFunc(runningHostForLostResume, func(context.Context, string, string) string { return "127.0.0.1" })

			createCalls := 0
			var createMu sync.Mutex
			var createErr error
			started := make(chan struct{})
			proceed := make(chan struct{})
			p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, endpoint string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
				createMu.Lock()
				createCalls++
				n := createCalls
				createMu.Unlock()
				// require/t.Fatal must never run on a goroutine other than the
				// test's own: report problems back over createErr instead and
				// let the test goroutine assert on it after joining both calls.
				if n != 1 {
					createMu.Lock()
					if createErr == nil {
						createErr = fmt.Errorf("Cubelet Create must be dispatched at most once across both concurrent resumes, got call #%d", n)
					}
					createMu.Unlock()
				}
				if err := before(); err != nil {
					createMu.Lock()
					if createErr == nil {
						createErr = fmt.Errorf("before(): %w", err)
					}
					createMu.Unlock()
				}
				close(started)
				<-proceed
				return &cubebox.RunCubeSandboxResponse{
					RequestID: req.GetRequestID(), SandboxID: sandboxID, SandboxIP: "10.0.0.9",
					Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
				}, nil
			})

			firstCtx, firstCancel := context.WithCancel(context.Background())
			t.Cleanup(firstCancel)
			firstRspCh := make(chan *types.Res, 1)
			go func() {
				firstRspCh <- Update(firstCtx, &types.UpdateRequest{RequestID: "req-first", SandboxID: sandboxID, InstanceType: "cubebox", Action: "resume"})
			}()
			select {
			case <-started: // the first call now holds the lock and is dispatching Create.
			case <-time.After(5 * time.Second):
				t.Fatal("the first resume never reached CreatePrepared")
			}
			if tc.firstCanceled {
				firstCancel() // the client gave up; Update's WithoutCancel ctx keeps running.
			}

			secondRspCh := make(chan *types.Res, 1)
			go func() {
				secondRspCh <- Update(context.Background(), &types.UpdateRequest{RequestID: "req-second", SandboxID: sandboxID, InstanceType: "cubebox", Action: "resume"})
			}()
			// Give the second call a real chance to reach (and block on)
			// WithLock before releasing the first.
			time.Sleep(60 * time.Millisecond)
			select {
			case rsp := <-secondRspCh:
				t.Fatalf("the second resume must wait for the lock, not return early with %+v", rsp.Ret)
			default:
			}

			close(proceed)
			firstRsp := <-firstRspCh
			require.Equal(t, int(errorcode.ErrorCode_Success), firstRsp.Ret.RetCode)

			var secondRsp *types.Res
			select {
			case secondRsp = <-secondRspCh:
			case <-time.After(5 * time.Second):
				t.Fatal("the second resume never returned after the lock was released")
			}
			require.NoError(t, createErr)
			require.Equal(t, tc.wantSecondCode, secondRsp.Ret.RetCode)
			createMu.Lock()
			require.Equal(t, 1, createCalls, "exactly one placement across both concurrent resumes")
			createMu.Unlock()
		})
	}
}
