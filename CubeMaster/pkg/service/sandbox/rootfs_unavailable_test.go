// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapconcurrent"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestRootfsUnavailableCanRescheduleUnpinnedCreate mirrors
// TestNodeQuotaRejectionCanRescheduleUnpinnedCreate: an unpinned create whose
// node could not prepare the rootfs excludes that node and retries, and --
// unlike HostResourcesNotEnough -- never rewrites the master response code.
func TestRootfsUnavailableCanRescheduleUnpinnedCreate(t *testing.T) {
	errorcode.InitCubeCodeRetryMap(config.GetConfig())
	before := l
	l = &local{CreateRetryConf: &wrapconcurrent.ConcurrentHandle{}}
	l.CreateRetryConf.SetMaxRetry(5)
	t.Cleanup(func() { l = before })
	c := &createSandboxContext{
		ctx: context.Background(), selctx: selctx.New("rootfs"), selectHost: &node.Node{InsID: "bad-node"},
		masterRsp:  &types.CreateCubeSandboxRes{Ret: &types.Ret{}},
		cubeletRsp: &cubebox.RunCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"}},
	}
	require.True(t, c.errorCodeRetry())
	require.True(t, c.reschedule)
	require.False(t, c.loopRetry)
	require.True(t, c.selctx.FilterOut(c.selectHost))
	require.False(t, c.hasSetRet, "the cubelet code must not be rewritten while retries remain")
}

// TestRootfsUnavailableExhaustedKeepsCubeletCode covers retryTimes ==
// MaxRetry: the attempt is not retried, but -- unlike HostResourcesNotEnough,
// which is rewritten to SelectNodesNoRes -- the master response is left
// untouched so the Cubelet RootfsUnavailable code becomes the final code
// further up the call chain (sandbox_run.go line ~707).
func TestRootfsUnavailableExhaustedKeepsCubeletCode(t *testing.T) {
	errorcode.InitCubeCodeRetryMap(config.GetConfig())
	before := l
	l = &local{CreateRetryConf: &wrapconcurrent.ConcurrentHandle{}}
	l.CreateRetryConf.SetMaxRetry(5)
	t.Cleanup(func() { l = before })
	c := &createSandboxContext{
		ctx: context.Background(), selctx: selctx.New("rootfs-exhausted"), selectHost: &node.Node{InsID: "bad-node"},
		retryTimes: l.CreateRetryConf.MaxRetry(),
		masterRsp:  &types.CreateCubeSandboxRes{Ret: &types.Ret{}},
		cubeletRsp: &cubebox.RunCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist and download failed"}},
	}
	require.False(t, c.errorCodeRetry())
	require.False(t, c.loopRetry)
	require.False(t, c.hasSetRet)
	require.Equal(t, 0, c.masterRsp.Ret.RetCode)
}

// TestRootfsUnavailablePinnedCreateDoesNotReschedule covers a directHost
// (pinned) create: it must not reschedule even with retry budget left, and
// must not touch the master response either.
func TestRootfsUnavailablePinnedCreateDoesNotReschedule(t *testing.T) {
	errorcode.InitCubeCodeRetryMap(config.GetConfig())
	before := l
	l = &local{CreateRetryConf: &wrapconcurrent.ConcurrentHandle{}}
	l.CreateRetryConf.SetMaxRetry(5)
	t.Cleanup(func() { l = before })
	c := &createSandboxContext{
		ctx: context.Background(), directHost: true,
		retryTimes: 0,
		masterRsp:  &types.CreateCubeSandboxRes{Ret: &types.Ret{}},
		cubeletRsp: &cubebox.RunCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable, RetMsg: "pmem file not exist"}},
	}
	require.False(t, c.errorCodeRetry())
	require.False(t, c.reschedule)
	require.False(t, c.loopRetry)
	require.False(t, c.hasSetRet)
}

// TestResumeRetryReason covers the shared decision resumeFromPauseSnapshot
// uses to decide whether a failed resume attempt may move to another node.
func TestResumeRetryReason(t *testing.T) {
	successRsp := &cubebox.RunCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}
	capacityRsp := &cubebox.RunCubeSandboxResponse{
		Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Conflict},
		ExtInfo: map[string][]byte{cubebox.ExtResumeCapacityRejected: []byte("true")},
	}
	rootfsRsp := &cubebox.RunCubeSandboxResponse{
		Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_RootfsUnavailable},
		ExtInfo: map[string][]byte{cubebox.ExtResumeRootfsUnavailable: []byte("true")},
	}
	neitherRsp := &cubebox.RunCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_UpdateLocalMetaDataFailed}}

	for _, tc := range []struct {
		name   string
		result volumeCreateResult
		want   string
	}{
		{"no response", volumeCreateResult{}, ""},
		{"something was created", volumeCreateResult{rsp: rootfsRsp, createdSandboxID: "sb"}, ""},
		{"guarded but not settled", volumeCreateResult{rsp: rootfsRsp, guarded: true, failureSettled: false}, ""},
		{"guarded and settled", volumeCreateResult{rsp: rootfsRsp, guarded: true, failureSettled: true}, "rootfs unavailable"},
		{"not guarded, capacity", volumeCreateResult{rsp: capacityRsp}, "capacity"},
		{"not guarded, rootfs unavailable", volumeCreateResult{rsp: rootfsRsp}, "rootfs unavailable"},
		{"neither flag", volumeCreateResult{rsp: neitherRsp}, ""},
		{"success", volumeCreateResult{rsp: successRsp}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, resumeRetryReason(tc.result))
		})
	}
}
