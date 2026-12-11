// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapconcurrent"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	codes "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestGuardedCreateRetriesAfterRootfsUnavailableSettlement models
// TestGuardedCreateUsesExistingRetryPolicyAfterSettlement for the new
// RootfsUnavailable code: a volume-guarded create whose first node cannot
// prepare the rootfs settles its admission guard (ExtVolumeAttachNotStarted)
// and the scheduler retries on another node without seeing admission.ErrBusy.
func TestGuardedCreateRetriesAfterRootfsUnavailableSettlement(t *testing.T) {
	errorcode.InitCubeCodeRetryMap(config.GetConfig())
	before := l
	l = &local{CreateRetryConf: &wrapconcurrent.ConcurrentHandle{}}
	l.CreateRetryConf.SetMaxRetry(5)
	t.Cleanup(func() { l = before })

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	db, id, c := newGuardedCreateFixture(t, patches)
	firstHost, nextHost := c.selectHost, &node.Node{IP: "127.0.0.2"}
	c.directHost = false
	c.selctx = &selctx.SelectorCtx{}
	patches.ApplyFunc(scheduler.Select, func(sc *selctx.SelectorCtx) (*node.Node, error) {
		require.True(t, sc.FilterOut(firstHost), "the rootfs-unavailable node must be excluded from rescheduling")
		return nextHost, nil
	})
	patches.ApplyFunc(localcache.GetNode, func(string) (*node.Node, bool) { return c.selectHost, true })

	calls := 0
	patches.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, ep string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
		calls++
		if calls == 2 {
			var row models.VolumeRecord
			require.NoError(t, db.WithContext(ctx).First(&row, id).Error)
			require.Zero(t, row.InFlightCreates, "settle the first guard before the second attempt")
			require.Equal(t, cubelet.GetCubeletAddr(nextHost.HostIP()), ep)
		} else {
			require.Equal(t, cubelet.GetCubeletAddr(firstHost.HostIP()), ep)
		}
		require.NoError(t, admit())
		// The second node fails with a non-retry code so the loop ends there.
		code := codes.ErrorCode_RootfsUnavailable
		if calls > 1 {
			code = codes.ErrorCode_PreConditionFailed
		}
		return &cubebox.RunCubeSandboxResponse{
			RequestID: req.GetRequestID(),
			Ret:       &codes.Ret{RetCode: code},
			ExtInfo:   map[string][]byte{cubebox.ExtVolumeAttachNotStarted: []byte("true")},
		}, nil
	})

	c.handleCubelet()
	require.Equal(t, 2, calls)
	require.Equal(t, int(codes.ErrorCode_PreConditionFailed), c.masterRsp.Ret.RetCode)
	var row models.VolumeRecord
	require.NoError(t, db.First(&row, id).Error)
	require.Zero(t, row.InFlightCreates)
}

// TestGuardedCreateDoesNotRetryUnsettledRootfsUnavailable: when the first
// node's rootfs failure reaches CreatePrepared without the
// ExtVolumeAttachNotStarted/ExtVolumeCreateRolledBack settlement markers, the
// guard stays held and callCubelet stops before errorCodeRetry -- a second
// CreatePrepared would otherwise find the guard still held and get
// admission.ErrBusy.
func TestGuardedCreateDoesNotRetryUnsettledRootfsUnavailable(t *testing.T) {
	errorcode.InitCubeCodeRetryMap(config.GetConfig())
	before := l
	l = &local{CreateRetryConf: &wrapconcurrent.ConcurrentHandle{}}
	l.CreateRetryConf.SetMaxRetry(5)
	t.Cleanup(func() { l = before })

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	db, id, c := newGuardedCreateFixture(t, patches)
	c.directHost = false
	c.selctx = &selctx.SelectorCtx{}
	patches.ApplyFunc(scheduler.Select, func(sc *selctx.SelectorCtx) (*node.Node, error) {
		t.Fatal("an unsettled guard must not be rescheduled")
		return nil, nil
	})
	patches.ApplyFunc(localcache.GetNode, func(string) (*node.Node, bool) { return c.selectHost, true })

	calls := 0
	patches.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, ep string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
		calls++
		require.NoError(t, admit())
		// No ExtVolumeAttachNotStarted/ExtVolumeCreateRolledBack marker: the
		// guard stays held.
		return &cubebox.RunCubeSandboxResponse{RequestID: req.GetRequestID(), Ret: &codes.Ret{RetCode: codes.ErrorCode_RootfsUnavailable}}, nil
	})

	c.handleCubelet()
	require.Equal(t, 1, calls)
	require.Equal(t, int(codes.ErrorCode_RootfsUnavailable), c.masterRsp.Ret.RetCode)
	var row models.VolumeRecord
	require.NoError(t, db.First(&row, id).Error)
	require.Equal(t, int64(1), row.InFlightCreates, "the unsettled guard must still be held")
}
