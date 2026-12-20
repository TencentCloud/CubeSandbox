// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func deleteSandbox(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	req := &types.DeleteCubeSandboxReq{}
	if err := utils.DecodeHttpBody(r.Body, req); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &types.Res{
			Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  err.Error(),
			},
		}
	}
	return deleteSandboxByRequest(r.Context(), rt, req)
}

// deleteSandboxByID implements DELETE /cube/sandbox/:sandbox_id. The path
// is authoritative; any sandbox_id in the body is ignored.
func deleteSandboxByID(r *http.Request, rt *CubeLog.RequestTrace, pathSandboxID string) interface{} {
	req := &types.DeleteCubeSandboxReq{}
	if err := common.DecodeOptionalBody(r, req); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &types.Res{
			Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  err.Error(),
			},
		}
	}
	req.SandboxID = pathSandboxID
	return deleteSandboxByRequest(r.Context(), rt, req)
}

// deleteSandboxByRequest runs the delete once req.SandboxID is set.
func deleteSandboxByRequest(ctx context.Context, rt *CubeLog.RequestTrace, req *types.DeleteCubeSandboxReq) interface{} {
	if req.RequestID == "" {
		req.RequestID = uuid.New().String()
	}
	if req.InstanceType == "" {
		req.InstanceType = cubebox.InstanceType_cubebox.String()
	}
	rt.RequestID = req.RequestID
	rt.InstanceType = req.InstanceType
	ctx = log.WithLogger(ctx, log.G(ctx).WithFields(map[string]interface{}{
		"RequestId":    req.RequestID,
		"InstanceId":   req.SandboxID,
		"InstanceType": req.InstanceType,
	}))
	if sandbox.WebhooksEnabledFor(webhook.TypeKilled) {
		ctx = webhook.WithKillReason(ctx, "request")
	}
	ret := sandbox.DestroySandbox(ctx, req)
	rt.RetCode = int64(ret.Ret.RetCode)
	return ret
}
