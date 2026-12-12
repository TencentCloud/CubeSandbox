// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func stubResumeBackgroundDoneFns(t *testing.T) (markCalls, clearCalls *int, markedID, markedReqID *string) {
	t.Helper()
	origMark, origClear := markResumeBackgroundDoneFn, clearResumeBackgroundDoneFn
	t.Cleanup(func() {
		markResumeBackgroundDoneFn = origMark
		clearResumeBackgroundDoneFn = origClear
	})
	markCalls, clearCalls = new(int), new(int)
	markedID, markedReqID = new(string), new(string)
	markResumeBackgroundDoneFn = func(ctx context.Context, sandboxID, requestID string) {
		*markCalls++
		*markedID, *markedReqID = sandboxID, requestID
	}
	clearResumeBackgroundDoneFn = func(ctx context.Context, sandboxID string) {
		*clearCalls++
	}
	return
}

// TestUpdateResumeMarksBackgroundDoneWhenCallerGone: Update's own request ctx
// (captured before context.WithoutCancel) is canceled while the resume is
// still running inside the lock -- modeling the client giving up after
// CubeAPI already answered 202. The resume itself still completes
// successfully (Update's WithoutCancel ctx is unaffected), and the success
// must be recorded as a background completion so the caller's next resume
// call can claim it.
func TestUpdateResumeMarksBackgroundDoneWhenCallerGone(t *testing.T) {
	const sandboxID = "sb-resume-bg-mark"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "127.0.0.1"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	parent, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, id string, opts sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
	patches.ApplyFunc(resumeFromPauseSnapshot, func(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
		// The caller gave up while this (detached) resume kept running.
		cancel()
		return &types.Res{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
	})
	markCalls, clearCalls, markedID, markedReqID := stubResumeBackgroundDoneFns(t)

	rsp := Update(parent, &types.UpdateRequest{RequestID: "req-bg-mark", SandboxID: sandboxID, InstanceType: "cubebox", Action: "resume"})

	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Equal(t, 1, *markCalls)
	require.Equal(t, sandboxID, *markedID)
	require.Equal(t, "req-bg-mark", *markedReqID)
	require.Zero(t, *clearCalls)
}

// TestUpdateResumeClearsBackgroundDoneForLiveCaller: the mirror of the above
// -- the caller's ctx is never canceled, so a successful resume must clear
// any stale background-done record instead of marking a new one.
func TestUpdateResumeClearsBackgroundDoneForLiveCaller(t *testing.T) {
	const sandboxID = "sb-resume-bg-clear"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "127.0.0.1"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, id string, opts sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
	patches.ApplyFunc(resumeFromPauseSnapshot, func(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
		return &types.Res{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
	})
	markCalls, clearCalls, _, _ := stubResumeBackgroundDoneFns(t)

	rsp := Update(context.Background(), &types.UpdateRequest{RequestID: "req-bg-clear", SandboxID: sandboxID, InstanceType: "cubebox", Action: "resume"})

	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Zero(t, *markCalls)
	require.Equal(t, 1, *clearCalls)
}

// TestUpdateResumeFailureDoesNotTouchBackgroundDone: a failed resume (even
// with a gone caller) must not mark or clear -- only a Success result
// decides the marker, so a transient failure cannot wipe out an unrelated
// earlier background-done record a concurrent call might still need.
func TestUpdateResumeFailureDoesNotTouchBackgroundDone(t *testing.T) {
	const sandboxID = "sb-resume-bg-fail"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "127.0.0.1"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	parent, cancel := context.WithCancel(context.Background())
	cancel()

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, id string, opts sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
	patches.ApplyFunc(resumeFromPauseSnapshot, func(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
		return &types.Res{Ret: &types.Ret{RetCode: int(cubeleterrorcode.ErrorCode_RootfsUnavailable), RetMsg: "boom"}}
	})
	markCalls, clearCalls, _, _ := stubResumeBackgroundDoneFns(t)

	rsp := Update(parent, &types.UpdateRequest{RequestID: "req-bg-fail", SandboxID: sandboxID, InstanceType: "cubebox", Action: "resume"})

	require.NotEqual(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Zero(t, *markCalls)
	require.Zero(t, *clearCalls)
}

// TestUpdatePauseSuccessClearsBackgroundDone: a successful pause must clear
// any stale resume-background-done record for the sandbox (the ticket's
// "pause success clears the marker" case) -- a resume result left behind by
// an earlier background completion must not be handed out as the outcome of
// an unrelated, later pause.
func TestUpdatePauseSuccessClearsBackgroundDone(t *testing.T) {
	const sandboxID = "sb-pause-bg-clear"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "127.0.0.1"})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, id string, opts sandboxlock.Options, fn func(context.Context) error) error {
		return fn(ctx)
	})
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Common: &config.CommonConf{}}
	})
	// releasePausedSandboxRoute (part of the success cleanup) touches the
	// shared Redis route cache, which this unit test does not stand up;
	// nothing under test here exercises it.
	patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})
	patches.ApplyFunc(sandboxspec.Get, func(ctx context.Context, id string) (*types.CreateCubeSandboxReq, error) {
		return nil, sandboxspec.ErrSandboxSpecNotFound
	})
	patches.ApplyFunc(pausesnap.GetBySandbox, func(ctx context.Context, id string) (*pausesnap.Record, error) {
		return nil, nil
	})
	patches.ApplyFunc(pausesnap.Begin, func(ctx context.Context, id, nodeID, nodeIP, instanceType, backend string) (string, error) {
		return "snap-pause-bg", nil
	})
	patches.ApplyFunc(pausesnap.Complete, func(ctx context.Context, id, snapID, nodeID, nodeIP, instanceType string, volumeIDs []string, exportUUIDs string) error {
		return nil
	})
	patches.ApplyFunc(volrefcount.ApplyFromExtInfo, func(ctx context.Context, extInfo map[string][]byte) {})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(ctx context.Context, ep string,
		req *cubebox.UpdateCubeSandboxRequest, timeout time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		return &cubebox.UpdateCubeSandboxResponse{
			RequestID: req.GetRequestID(),
			Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
		}, nil
	})
	markCalls, clearCalls, _, _ := stubResumeBackgroundDoneFns(t)

	rsp := Update(context.Background(), &types.UpdateRequest{RequestID: "req-pause-bg-clear", SandboxID: sandboxID, InstanceType: "cubebox", Action: "pause"})

	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Zero(t, *markCalls, "pause must never mark a resume-background-done record")
	require.Equal(t, 1, *clearCalls)
}
