// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

type templateReplicaStorageResponse struct {
	*types.Res
	*templatecenter.TemplateReplicaStorage
}

func getTemplateReplicaStorageGinHandler(c *gin.Context) {
	common.WriteAPI(c, getTemplateReplicaStorage(c.Request, CubeLog.GetTraceInfo(c.Request.Context())))
}

func getTemplateReplicaStorage(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	failure := func(code errorcode.ErrorCode, message string) interface{} {
		rt.RetCode = int64(code)
		return &templateReplicaStorageResponse{Res: &types.Res{Ret: &types.Ret{RetCode: int(code), RetMsg: message}}}
	}
	id := strings.TrimSpace(r.URL.Query().Get("template_id"))
	if id == "" {
		return failure(errorcode.ErrorCode_MasterParamsError, "template_id is required")
	}
	resolved, err := resolveTemplateIdentifierFn(r.Context(), id)
	if err != nil {
		if errors.Is(err, templatecenter.ErrTemplateNotFound) {
			return failure(errorcode.ErrorCode_NotFound, "template not found")
		}
		return failure(errorcode.ErrorCode_MasterInternalError, "failed to resolve template")
	}
	info, err := getTemplateInfoFn(r.Context(), resolved)
	if err != nil {
		if errors.Is(err, templatecenter.ErrTemplateNotFound) {
			return failure(errorcode.ErrorCode_NotFound, "template not found")
		}
		return failure(errorcode.ErrorCode_MasterInternalError, "failed to read template")
	}
	result := templatecenter.CollectTemplateReplicaStorage(r.Context(), info)
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	return &templateReplicaStorageResponse{Res: &types.Res{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"}}, TemplateReplicaStorage: result}
}
