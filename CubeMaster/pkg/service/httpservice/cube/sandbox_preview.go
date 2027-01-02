// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	jsoniter "github.com/json-iterator/go"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	api "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

var previewConstructCubeletReqFn = sandbox.ConstructCubeletReq
var previewDealCubeboxCreateReqWithTemplateFn = dealCubeboxCreateReqWithTemplate

type sandboxPreviewResponse struct {
	*types.Res
	APIRequest     *types.CreateCubeSandboxReq `json:"api_request,omitempty"`
	MergedRequest  *types.CreateCubeSandboxReq `json:"merged_request,omitempty"`
	CubeletRequest *api.RunCubeSandboxRequest  `json:"cubelet_request,omitempty"`
}

func handleSandboxPreviewAction(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	common.WriteAPI(c, previewSandbox(c.Request, rt))
}

func previewSandbox(r *http.Request, rt *CubeLog.RequestTrace) interface{} {
	req, err := constructCreateReq(r)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  err.Error(),
				},
			},
		}
	}
	if err := rejectCallerSuppliedQos(req); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &sandboxPreviewResponse{
			Res: &types.Res{Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_MasterParamsError),
				RetMsg:  err.Error(),
			}},
		}
	}

	rt.RequestID = req.RequestID
	rt.InstanceType = req.InstanceType
	ctx := log.WithLogger(r.Context(), log.G(r.Context()).WithFields(map[string]any{
		"RequestId":    req.RequestID,
		"InstanceType": req.InstanceType,
		"Action":       "PreviewSandbox",
	}))

	apiReq, err := cloneCreateReq(req)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterInternalError),
					RetMsg:  err.Error(),
				},
			},
		}
	}
	mergedReq, err := cloneCreateReq(req)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterInternalError),
					RetMsg:  err.Error(),
				},
			},
		}
	}
	if err = previewDealCubeboxCreateReqWithTemplateFn(ctx, mergedReq); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  err.Error(),
				},
			},
			APIRequest: apiReq,
		}
	}
	responseMergedReq, err := sanitizeTemplateCreateRequest(mergedReq)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterInternalError),
					RetMsg:  "failed to sanitize response",
				},
			},
			APIRequest: apiReq,
		}
	}

	cubeletReqInput, err := cloneCreateReq(mergedReq)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterInternalError),
					RetMsg:  err.Error(),
				},
			},
			APIRequest:    apiReq,
			MergedRequest: responseMergedReq,
		}
	}
	cubeletReq, err := previewConstructCubeletReqFn(ctx, cubeletReqInput)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterParamsError),
					RetMsg:  err.Error(),
				},
			},
			APIRequest:    apiReq,
			MergedRequest: responseMergedReq,
		}
	}

	cubeletRequest, err := redactPreviewPluginVolumeSources(cubeletReq)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
		return &sandboxPreviewResponse{
			Res: &types.Res{
				RequestID: req.RequestID,
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_MasterInternalError),
					RetMsg:  "failed to sanitize response",
				},
			},
			APIRequest:    apiReq,
			MergedRequest: responseMergedReq,
		}
	}

	rt.RetCode = int64(errorcode.ErrorCode_Success)
	return &sandboxPreviewResponse{
		Res: &types.Res{
			RequestID: req.RequestID,
			Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_Success),
				RetMsg:  "success",
			},
		},
		APIRequest:     apiReq,
		MergedRequest:  responseMergedReq,
		CubeletRequest: cubeletRequest,
	}
}

func redactPreviewPluginVolumeSources(req *api.RunCubeSandboxRequest) (*api.RunCubeSandboxRequest, error) {
	if req == nil {
		return nil, nil
	}
	payload, err := jsoniter.Marshal(req)
	if err != nil {
		log.G(context.Background()).Errorf("redact preview cubelet_request: deep clone failed: %v", err)
		return nil, err
	}
	cloned := &api.RunCubeSandboxRequest{}
	if err := jsoniter.Unmarshal(payload, cloned); err != nil {
		log.G(context.Background()).Errorf("redact preview cubelet_request: deep clone failed: %v", err)
		return nil, err
	}
	api.RedactPluginVolumeAnnotations(cloned.Annotations)
	stripTemplateResponseAnnotations(cloned.Annotations)
	for _, container := range cloned.Containers {
		if container == nil {
			continue
		}
		stripTemplateResponseAnnotations(container.Annotations)
		if container.Image != nil {
			stripTemplateResponseAnnotations(container.Image.Annotations)
		}
	}
	redactCubeletInjectSecrets(cloned.CubeNetworkConfig)
	return cloned, nil
}

func redactCubeletInjectSecrets(cfg *api.CubeNetworkConfig) {
	if cfg == nil {
		return
	}
	for _, rule := range cfg.Rules {
		if rule == nil || rule.Action == nil {
			continue
		}
		for _, inject := range rule.Action.Inject {
			if inject != nil {
				inject.Secret = ""
			}
		}
	}
}

func cloneCreateReq(req *types.CreateCubeSandboxReq) (*types.CreateCubeSandboxReq, error) {
	payload, err := jsoniter.Marshal(req)
	if err != nil {
		return nil, err
	}
	out := &types.CreateCubeSandboxReq{}
	if err = jsoniter.Unmarshal(payload, out); err != nil {
		return nil, err
	}
	return out, nil
}
