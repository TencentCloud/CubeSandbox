// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/runtimevolume"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"gorm.io/gorm"
)

// Tests that replace this seam must not run in parallel.
var attachRuntimeVolumeFn = runtimevolume.Attach

func handleSandboxVolumeAttachAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	var req runtimevolume.AttachRequest
	if err := common.GetBodyReq(c.Request, &req); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		common.WriteAPI(c, &types.Res{Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_MasterParamsError),
			RetMsg:  "invalid runtime volume attach request",
		}})
		return
	}
	rt.RequestID = req.RequestID
	rt.InstanceID = req.SandboxID
	rt.InstanceType = "cubebox"
	ctx := log.WithLogger(c.Request.Context(), log.G(c.Request.Context()).WithFields(map[string]interface{}{
		"RequestId":  req.RequestID,
		"InstanceId": req.SandboxID,
		"Action":     "AttachRuntimeVolume",
	}))
	err := attachRuntimeVolumeFn(CubeLog.WithRequestTrace(ctx, rt), req)
	ret := runtimeVolumeAttachRet(err)
	rt.RetCode = int64(ret.RetCode)
	common.WriteAPI(c, &types.Res{RequestID: req.RequestID, Ret: ret})
}

func runtimeVolumeAttachRet(err error) *types.Ret {
	code, message := errorcode.ErrorCode_MasterInternalError, "runtime volume attach failed"
	switch {
	case err == nil:
		code, message = errorcode.ErrorCode_Success, "success"
	case errors.Is(err, sandbox.ErrRuntimeAttachInvalidRequest):
		code, message = errorcode.ErrorCode_MasterParamsError, "runtime volume attach requires valid requestID, sandbox_id, volume_id and container_path"
	case errors.Is(err, sandbox.ErrRuntimeAttachUnresolved):
		code, message = errorcode.ErrorCode_Conflict, "runtime volume attach outcome is unresolved; retry with the original requestID to read the recorded outcome"
	case errors.Is(err, sandbox.ErrRuntimeAttachRejected):
		code, message = errorcode.ErrorCode_Conflict, "runtime volume attach did not publish a mount; this requestID replays the rejection, use a new requestID for a new attempt"
	case errors.Is(err, sandbox.ErrRuntimeAttachConflict):
		code, message = errorcode.ErrorCode_Conflict, "runtime volume attach conflicts with an existing request or mount"
	case errors.Is(err, sandboxspec.ErrRuntimeAttachPending),
		errors.Is(err, pausesnap.ErrBindingExists),
		errors.Is(err, admission.ErrBusy), errors.Is(err, admission.ErrVolumeReplaced),
		errors.Is(err, sandboxlock.ErrLockNotAcquired),
		errors.Is(err, templatecenter.ErrTemplateAttemptInProgress):
		code, message = errorcode.ErrorCode_Conflict, "runtime volume attach conflicts with another lifecycle or volume operation"
	case errors.Is(err, runtimevolume.ErrAttachUnsupported):
		code, message = errorcode.ErrorCode_Conflict, "runtime volume attach is not supported for this sandbox"
	case errors.Is(err, sandboxspec.ErrSandboxSpecNotFound),
		errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, sandboxid.ErrNotFound):
		code, message = errorcode.ErrorCode_NotFound, "sandbox or volume not found"
	case errors.Is(err, runtimevolume.ErrNodeUnavailable), errors.Is(err, sandboxlock.ErrRedisUnavailable):
		code, message = errorcode.ErrorCode_MasterUnavailable, "runtime volume attach is temporarily unavailable"
	}
	return &types.Ret{RetCode: int(code), RetMsg: message}
}
