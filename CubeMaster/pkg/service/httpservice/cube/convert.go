// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

var (
	convertTemplateFn = templatecenter.ConvertTemplate
	convertSnapshotFn = templatecenter.ConvertSnapshot
)

type convertBackendRequest struct {
	SourceID   string `json:"source_id,omitempty"`
	TemplateID string `json:"template_id,omitempty"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	Backend    string `json:"backend,omitempty"`
}

type convertBackendResponse struct {
	*types.Res
	SourceID    string `json:"source_id,omitempty"`
	ID          string `json:"id,omitempty"`
	Backend     string `json:"backend,omitempty"`
	Alias       string `json:"alias,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	NodeID      string `json:"node_id,omitempty"`
}

func convertTemplateGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	extendSnapshotWriteDeadline(c.Writer)
	common.WriteAPI(c, convertTemplate(c.Request, rt))
}

func convertSnapshotGinHandler(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	extendSnapshotWriteDeadline(c.Writer)
	common.WriteAPI(c, convertSnapshot(c.Request, rt))
}

func convertTemplate(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	body := &convertBackendRequest{}
	if err := common.GetBodyReq(r, body); err != nil {
		return convertFailure(errorcode.ErrorCode_MasterParamsError, err.Error(), nil)
	}
	sourceID := firstNonEmptyTrimmed(body.TemplateID, body.SourceID)
	if sourceID == "" {
		return convertFailure(errorcode.ErrorCode_MasterParamsError, "template_id is required", nil)
	}
	ctx := log.WithLogger(r.Context(), log.G(r.Context()).WithFields(map[string]any{
		"Action":     "ConvertTemplate",
		"TemplateID": sourceID,
		"Backend":    body.Backend,
	}))
	resolved, err := resolveTemplateIdentifierFn(ctx, sourceID)
	if err != nil {
		return convertMappedError(rt, err, nil)
	}
	result, err := convertTemplateFn(ctx, resolved, body.Backend)
	if err != nil {
		return convertMappedError(rt, err, result)
	}
	return convertSuccess(rt, result)
}

func convertSnapshot(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	body := &convertBackendRequest{}
	if err := common.GetBodyReq(r, body); err != nil {
		return convertFailure(errorcode.ErrorCode_MasterParamsError, err.Error(), nil)
	}
	sourceID := firstNonEmptyTrimmed(body.SnapshotID, body.SourceID)
	if sourceID == "" {
		return convertFailure(errorcode.ErrorCode_MasterParamsError, "snapshot_id is required", nil)
	}
	ctx := log.WithLogger(r.Context(), log.G(r.Context()).WithFields(map[string]any{
		"Action":     "ConvertSnapshot",
		"SnapshotID": sourceID,
		"Backend":    body.Backend,
	}))
	result, err := convertSnapshotFn(ctx, sourceID, body.Backend)
	if err != nil {
		return convertMappedError(rt, err, result)
	}
	return convertSuccess(rt, result)
}

func convertSuccess(rt *CubeLog.RequestTrace, result *templatecenter.ConvertResult) *convertBackendResponse {
	if rt != nil {
		rt.RetCode = int64(errorcode.ErrorCode_Success)
	}
	resp := &convertBackendResponse{
		Res: &types.Res{Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  "success",
		}},
	}
	if result != nil {
		resp.SourceID = result.SourceID
		resp.ID = result.ID
		resp.Backend = result.Backend
		resp.Alias = result.Alias
		resp.DisplayName = result.DisplayName
		resp.NodeID = result.NodeID
	}
	return resp
}

func convertMappedError(rt *CubeLog.RequestTrace, err error, result *templatecenter.ConvertResult) *convertBackendResponse {
	code := errorcode.ErrorCode_MasterInternalError
	switch {
	case errors.Is(err, templatecenter.ErrTemplateNotFound),
		errors.Is(err, templatecenter.ErrSnapshotNotFound):
		code = errorcode.ErrorCode_NotFound
	case errors.Is(err, templatecenter.ErrConvertSameBackend),
		errors.Is(err, templatecenter.ErrConvertUnsupportedBackend),
		errors.Is(err, templatecenter.ErrInvalidAlias):
		code = errorcode.ErrorCode_MasterParamsError
	case errors.Is(err, templatecenter.ErrConvertSourceNotReady),
		errors.Is(err, templatecenter.ErrConvertRemoteNotReady),
		errors.Is(err, templatecenter.ErrConvertNoCompatibleNode),
		errors.Is(err, templatecenter.ErrTemplateNotReady):
		code = errorcode.ErrorCode_Conflict
	}
	if rt != nil {
		rt.RetCode = int64(code)
	}
	return convertFailure(code, err.Error(), result)
}

func convertFailure(code errorcode.ErrorCode, msg string, result *templatecenter.ConvertResult) *convertBackendResponse {
	resp := &convertBackendResponse{
		Res: &types.Res{Ret: &types.Ret{
			RetCode: int(code),
			RetMsg:  msg,
		}},
	}
	if result != nil {
		resp.SourceID = result.SourceID
		resp.ID = result.ID
		resp.Backend = result.Backend
		resp.NodeID = result.NodeID
	}
	return resp
}
