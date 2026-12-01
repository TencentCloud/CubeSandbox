// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestEvacuateCommittedCreateDoesNotTrySecondTarget(t *testing.T) {
	newOwnershipMoveTestDB(t)
	ctx := context.Background()
	req := &types.CreateCubeSandboxReq{
		InstanceType:  "cubebox",
		RestartPolicy: "OnFailure",
		Backend:       "jfs",
	}
	require.NoError(t, sandboxspec.Put(ctx, "sb-evac", req, sandboxspec.PutOptions{HostID: "source", HostIP: "10.0.0.1"}))
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-evac", "source", 0, "", "", "OnFailure"))
	specs, err := sandboxspec.ListByHost(ctx, "source")
	require.NoError(t, err)
	require.Len(t, specs, 1)

	targets := []*node.Node{
		{InsID: "target-1", IP: "10.0.0.2", Healthy: true},
		{InsID: "target-2", IP: "10.0.0.3", Healthy: true},
	}
	oldCreate := evacuateCreateFn
	t.Cleanup(func() { evacuateCreateFn = oldCreate })
	creates := 0
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		creates++
		return &types.CreateCubeSandboxRes{
			Ret:             &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
			CreateCommitted: true,
			HostID:          "target-1",
			HostIP:          "10.0.0.2",
		}
	}

	// The sandbox is running on target-1; only the ownership write is missing.
	// A bookkeeping failure must not make the evacuator try target-2.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, f func(context.Context) error) error {
		return f(ctx)
	})
	patches.ApplyFunc(sandboxstatus.SetPlacement, func(context.Context, string, string, int64, string, string, string) error {
		return sandboxstatus.ErrNotReady
	})

	item := evacuateOne(ctx, specs[0], "source", targets, false, nil, nil)
	require.Equal(t, 1, creates)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Len(t, item.Warnings, 1)
	require.Contains(t, item.Warnings[0], "bookkeeping_pending:")
	require.Contains(t, item.Warnings[0], sandboxstatus.ErrNotReady.Error())
	require.Equal(t, "target-1", item.TargetNodeID)
}

func TestEvacuateLockRejectsAlreadyMovedSandbox(t *testing.T) {
	db := newOwnershipMoveTestDB(t)
	ctx := context.Background()
	req := &types.CreateCubeSandboxReq{InstanceType: "cubebox", RestartPolicy: "OnFailure", Backend: "jfs"}
	require.NoError(t, sandboxspec.Put(ctx, "sb-moved", req, sandboxspec.PutOptions{HostID: "source", HostIP: "10.0.0.1"}))
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-moved", "source", 0, "", "", "OnFailure"))
	specs, err := sandboxspec.ListByHost(ctx, "source")
	require.NoError(t, err)

	// Simulate a concurrent run that already moved the sandbox.
	res := db.Exec("UPDATE t_cube_sandbox_spec SET host_id = 'target-1' WHERE sandbox_id = 'sb-moved'")
	require.NoError(t, res.Error)

	oldCreate := evacuateCreateFn
	t.Cleanup(func() { evacuateCreateFn = oldCreate })
	creates := 0
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		creates++
		return &types.CreateCubeSandboxRes{
			Ret:             &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
			CreateCommitted: true,
		}
	}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, f func(context.Context) error) error {
		return f(ctx)
	})

	item := evacuateOne(ctx, specs[0], "source", []*node.Node{{InsID: "target-1", IP: "10.0.0.2", Healthy: true}}, false, nil, nil)
	require.Equal(t, 0, creates)
	require.Equal(t, EvacuateSkipped, item.State)
	require.Equal(t, "already_moved", item.Reason)
}
