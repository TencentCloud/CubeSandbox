// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func Exec(ctx context.Context, req *types.ExecRequest) (rsp *types.Res) {
	rsp = &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	defer func() {
		logger := log.G(ctx).WithFields(map[string]interface{}{
			"RequestId": req.RequestID,
			"RetCode":   int64(rsp.Ret.RetCode),
		})
		logger.Infof("Exec:%+v", utils.InterfaceToString(req))
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			logger.Errorf("Exec fail:%+v", utils.InterfaceToString(rsp))
		}
	}()

	if req.SandboxID == "" || req.ContainerID == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide sandbox id and container id"
		return
	}
	if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
		rsp.Ret = ret
		return
	}

	if len(req.Args) == 0 {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide args"
		return
	}

	hostIP, found := SandboxHostIP(ctx, req.SandboxID)
	if !found {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "sandbox not found"
		return
	}
	calleeEndpoint := cubelet.GetCubeletAddr(hostIP)

	cubeletReq := &cubebox.ExecCubeSandboxRequest{
		RequestID:   req.RequestID,
		SandboxId:   req.SandboxID,
		ContainerId: req.ContainerID,
		Terminal:    req.Terminal,
		Args:        req.Args,
		Env:         req.Env,
		Cwd:         req.Cwd,
	}
	cubeRsp, err := cubelet.Exec(ctx, calleeEndpoint, cubeletReq)
	if err != nil || cubeRsp == nil {
		// A failed dial may mean the sandbox moved; drop the cached route.
		expireResolvedRouteOnFailure(req.SandboxID, hostIP)
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		if err != nil {
			rsp.Ret.RetMsg = err.Error()
		} else {
			rsp.Ret.RetMsg = "cubelet response is nil"
		}
		return
	}
	rsp.Ret.RetCode = int(cubeRsp.GetRet().GetRetCode())
	rsp.Ret.RetMsg = cubeRsp.GetRet().GetRetMsg()
	if isSandboxMissingOnNode(cubeRsp.GetRet()) {
		// The sandbox is not on the node the route named; drop the route.
		expireResolvedRouteOnFailure(req.SandboxID, hostIP)
	}
	return
}

// isSandboxMissingOnNode reports Cubelet's "failed to get sandbox" error.
func isSandboxMissingOnNode(ret *cubeleterrorcode.Ret) bool {
	if ret == nil || ret.GetRetCode() != cubeleterrorcode.ErrorCode_InvalidParamFormat {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(ret.GetRetMsg()), "failed to get sandbox")
}
