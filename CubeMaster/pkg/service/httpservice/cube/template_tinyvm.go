// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"errors"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// registerTinyVMTemplateRequest is the body of POST /cube/template/tinyvm.
// The Sandswap template ("name:version") must already be imported on the
// nodes that will run tinyvm sandboxes.
type registerTinyVMTemplateRequest struct {
	RequestID        string `json:"request_id,omitempty"`
	TemplateID       string `json:"template_id"`
	SandswapTemplate string `json:"sandswap_template"`
	DisplayName      string `json:"display_name,omitempty"`
	CPU              string `json:"cpu,omitempty"`
	MemoryMB         int64  `json:"memory_mb,omitempty"`
}

func registerTinyVMTemplateGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	req := &registerTinyVMTemplateRequest{}
	if err := common.GetBodyReq(c.Request, req); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		common.WriteAPI(c, &templateResponse{Res: &types.Res{Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_MasterParamsError),
			RetMsg:  err.Error(),
		}}})
		return
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = req.TemplateID
	}
	rt.RequestID = req.RequestID
	ctx := log.WithLogger(c.Request.Context(), log.G(c.Request.Context()).WithFields(map[string]any{
		"Action":     "RegisterTinyVMTemplate",
		"TemplateID": req.TemplateID,
	}))
	info, err := templatecenter.RegisterTinyVMTemplate(ctx, templatecenter.TinyVMTemplateSpec{
		TemplateID:       req.TemplateID,
		SandswapTemplate: req.SandswapTemplate,
		DisplayName:      req.DisplayName,
		CPU:              req.CPU,
		MemoryMB:         req.MemoryMB,
	})
	if err != nil {
		code := errorcode.ErrorCode_MasterInternalError
		switch {
		case errors.Is(err, templatecenter.ErrTinyVMTemplateInvalid):
			code = errorcode.ErrorCode_MasterParamsError
		case errors.Is(err, templatecenter.ErrDuplicateTemplate):
			code = errorcode.ErrorCode_Conflict
		case errors.Is(err, templatecenter.ErrTemplateStoreNotInitialized):
			code = errorcode.ErrorCode_DBError
		}
		rt.RetCode = int64(code)
		common.WriteAPI(c, &templateResponse{Res: &types.Res{Ret: &types.Ret{
			RetCode: int(code),
			RetMsg:  err.Error(),
		}}})
		return
	}
	rt.RetCode = int64(errorcode.ErrorCode_Success)
	common.WriteAPI(c, templateResponseFromInfo(info, nil))
}
