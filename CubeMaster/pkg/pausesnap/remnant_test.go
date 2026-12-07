// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pausesnap

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestDestroyCrossNodeRemnantReturnsErrors(t *testing.T) {
	const id = "sb-remnant"
	req := &cubebox.DestroyCubeSandboxRequest{SandboxID: id}
	rec := &Record{SandboxID: id, NodeID: "node-a", NodeIP: "10.0.0.1"}
	ctx := context.Background()

	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	origDestroy, origAddr := destroyOnCubelet, cubeletAddr
	t.Cleanup(func() { destroyOnCubelet, cubeletAddr = origDestroy, origAddr })
	cubeletAddr = func(ip string) string { return ip }

	// Node view not loaded: fail closed.
	err := DestroyCrossNodeRemnant(ctx, req, rec, "node-b", "10.0.0.8")
	require.ErrorContains(t, err, "node view is not ready")

	// Node view ready but the target was removed: skip the node call.
	localcache.SetNodeForTest(&node.Node{InsID: "node-x", IP: "10.0.0.9", Healthy: true})
	called := false
	destroyOnCubelet = func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		called = true
		return nil, errors.New("must not be called")
	}
	require.NoError(t, DestroyCrossNodeRemnant(ctx, req, rec, "node-b", "10.0.0.8"))
	require.False(t, called)

	localcache.SetNodeForTest(&node.Node{InsID: "node-b", IP: "10.0.0.8", Healthy: true})

	// Transport failure.
	destroyOnCubelet = func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		return nil, errors.New("dial timeout")
	}
	err = DestroyCrossNodeRemnant(ctx, req, rec, "node-b", "10.0.0.8")
	require.ErrorContains(t, err, "dial timeout")

	// Non-success reply that is not "not found".
	destroyOnCubelet = func(context.Context, string, *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		return &cubebox.DestroyCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode_Unknown,
			RetMsg:  "boom",
		}}, nil
	}
	err = DestroyCrossNodeRemnant(ctx, req, rec, "node-b", "10.0.0.8")
	require.ErrorContains(t, err, "boom")

	// Not moved: nothing to do.
	assert.NoError(t, DestroyCrossNodeRemnant(ctx, req, rec, "node-a", "10.0.0.1"))
}
