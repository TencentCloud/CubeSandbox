// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func handleListAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	rsp := &types.ListCubeSandboxRes{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	defer func() {
		rt.RetCode = int64(rsp.Ret.RetCode)
	}()
	req := &types.ListCubeSandboxReq{}

	err := utils.DecodeHttpBody(c.Request.Body, req)
	if err != nil {
		if errors.Is(err, io.EOF) {
			req.RequestID = c.Query("requestID")
			req.HostID = c.Query("host_id")
			req.InstanceType = c.Query("instance_type")
			idx, err := strconv.ParseInt(c.Query("start_idx"), 10, 64)
			if err == nil {
				req.StartIdx = int(idx)
			}
			num, err := strconv.ParseInt(c.Query("size"), 10, 64)
			if err == nil {
				req.Size = int(num)
			}

			filters := make(map[string]string)
			filterParams := c.Query("filter.label_selector")
			for _, labels := range strings.Split(filterParams, ",") {
				if len(labels) > 0 {
					kv := strings.Split(labels, "=")
					if len(kv) >= 2 {
						filters[kv[0]] = kv[1]
					}
				}
			}
			if len(filters) > 0 {
				req.Filter = &types.CubeSandboxFilter{
					LabelSelector: filters,
				}
			}
		} else {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			rsp.Ret.RetMsg = err.Error()
			common.WriteListAPI(c, rsp)
			return
		}
	}

	rt.RequestID = req.RequestID
	// An unset instance type means "every pool": list is not addressed by
	// sandbox ID, so it cannot resolve a single pool from state. Defaulting it
	// to the product here would hide sandboxes that live in another pool (for
	// example a dedicated cubebox-kvm pool).
	rt.InstanceType = req.InstanceType
	ctx := log.WithLogger(c.Request.Context(), log.G(c.Request.Context()).WithFields(map[string]any{
		"RequestId":    req.RequestID,
		"InstanceType": req.InstanceType,
	}))
	rsp = sandbox.ListSandbox(ctx, req)
	common.WriteListAPI(c, rsp)
}
