// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func createIdempotentSandboxGinHandler(c *gin.Context) {
	if c.GetHeader("Idempotency-Key") == "" {
		common.WriteResponse(c.Writer, http.StatusBadRequest, &types.Res{
			Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  "Idempotency-Key is required",
			},
		})
		return
	}
	createSandboxGinHandler(c)
}

func createSandboxGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, createSandbox(c.Request, rt))
}

func deleteSandboxGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, deleteSandbox(c.Request, rt))
}

// deleteSandboxByIDGinHandler serves DELETE /cube/sandbox/:sandbox_id.
func deleteSandboxByIDGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, deleteSandboxByID(c.Request, rt, c.Param("sandbox_id")))
}
