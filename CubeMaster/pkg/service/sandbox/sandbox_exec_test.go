// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// TestExecExpiresMovedSandboxRoute covers Cubelet's business "failed to get
// sandbox" error, which a healthy node returns after the sandbox moved.
func TestExecExpiresMovedSandboxRoute(t *testing.T) {
	const sandboxID = "sb-exec-moved"
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(localcache.GetNodesByIp, func(ip string) (*node.Node, bool) {
		return &node.Node{InsID: "node-a", IP: ip, Healthy: true}, true
	})
	patches.ApplyFunc(cubelet.Exec, func(context.Context, string, *cubebox.ExecCubeSandboxRequest) (*cubebox.ExecCubeSandboxResponse, error) {
		return &cubebox.ExecCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat,
			RetMsg:  "failed to get sandbox: not found",
		}}, nil
	})

	seed := func(hostIP string) {
		localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID, HostID: "node-a", HostIP: hostIP,
		})
	}
	seed("10.0.0.1")
	rsp := Exec(context.Background(), &types.ExecRequest{
		RequestID: "r", SandboxID: sandboxID, ContainerID: sandboxID, Args: []string{"true"}, InstanceType: "cubebox",
	})
	require.Equal(t, int(cubeleterrorcode.ErrorCode_InvalidParamFormat), rsp.Ret.RetCode)
	assert.Nil(t, localcache.GetFreshSandboxCache(sandboxID), "the moved sandbox route must be expired")

	// A different InvalidParamFormat message must not expire the route.
	patches.ApplyFunc(cubelet.Exec, func(context.Context, string, *cubebox.ExecCubeSandboxRequest) (*cubebox.ExecCubeSandboxResponse, error) {
		return &cubebox.ExecCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{
			RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat,
			RetMsg:  "missing container",
		}}, nil
	})
	seed("10.0.0.1")
	Exec(context.Background(), &types.ExecRequest{
		RequestID: "r2", SandboxID: sandboxID, ContainerID: sandboxID, Args: []string{"true"}, InstanceType: "cubebox",
	})
	assert.NotNil(t, localcache.GetFreshSandboxCache(sandboxID))
}
