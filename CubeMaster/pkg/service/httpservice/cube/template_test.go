// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestConstructCreateReqDefaultsToCubeboxForTemplateRestore(t *testing.T) {
	req := httptest.NewRequest("POST", "/cube/sandbox", strings.NewReader(`{
		"requestID":"req-1",
		"annotations":{
			"cube.master.appsnapshot.template.id":"template-1",
			"cube.master.appsnapshot.template.version":"v2"
		}
	}`))

	got, err := constructCreateReq(req)
	if err != nil {
		t.Fatalf("constructCreateReq failed: %v", err)
	}
	assert.Equal(t, cubebox.InstanceType_cubebox.String(), got.InstanceType)
	assert.Equal(t, "v2", got.Annotations[constants.CubeAnnotationAppSnapshotVersion])
	assert.Equal(t, "v2", got.Annotations[constants.CubeAnnotationAppSnapshotTemplateVersion])
}

func TestConstructCreateReqPreservesDistributionScope(t *testing.T) {
	req := httptest.NewRequest("POST", "/cube/template", strings.NewReader(`{
		"requestID":"req-scope",
		"distribution_scope":["node-a","10.0.0.2"]
	}`))

	got, err := constructCreateReq(req)
	if err != nil {
		t.Fatalf("constructCreateReq failed: %v", err)
	}
	assert.Equal(t, []string{"node-a", "10.0.0.2"}, got.DistributionScope)
}

func TestConstructCreateReqScrubsClientSuppliedAlias(t *testing.T) {
	req := httptest.NewRequest("POST", "/cube/sandbox", strings.NewReader(`{
		"requestID":"req-alias",
		"annotations":{
			"cube.master.appsnapshot.template.id":"template-1"
		},
		"labels":{
			"cube.master.appsnapshot.template.alias":"forged",
			"user.label":"keep-me"
		}
	}`))

	got, err := constructCreateReq(req)
	if err != nil {
		t.Fatalf("constructCreateReq failed: %v", err)
	}
	if _, ok := got.Labels[constants.CubeAnnotationAppSnapshotTemplateAlias]; ok {
		t.Fatal("client-supplied alias label must be scrubbed")
	}
	assert.Equal(t, "keep-me", got.Labels["user.label"])
}

func TestCreateTemplateRejectsCallerSuppliedNetworkQosAnnotation(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/cube/template", strings.NewReader(`{
		"requestID":"req-qos",
		"annotations":{"cube.master.net":"{}"}
	}`))
	rt := &CubeLog.RequestTrace{}
	resp := createTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "template-managed")
	assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
}

func TestCreateTemplateRejectsCallerSuppliedBlockIOQosAnnotation(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/cube/template", strings.NewReader(`{
		"requestID":"req-qos",
		"annotations":{"cube.master.blk.qos":"{}"}
	}`))
	rt := &CubeLog.RequestTrace{}
	resp := createTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "template-managed")
	assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
}

func TestFilesystemQosAnnotationRemainsCallerManaged(t *testing.T) {
	const filesystemQos = `{"bandwidth": {"size": 1024}}`
	req := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		constants.CubeAnnotationsFSQos: filesystemQos,
	}}

	assert.NoError(t, rejectCallerSuppliedQos(req))
	sanitized, err := sanitizeTemplateCreateRequest(req)
	assert.NoError(t, err)
	assert.Equal(t, filesystemQos, sanitized.Annotations[constants.CubeAnnotationsFSQos])
	sanitized.Annotations[constants.CubeAnnotationsFSQos] = "changed"
	assert.Equal(t, filesystemQos, req.Annotations[constants.CubeAnnotationsFSQos])
}

func sampleCredentialBearingCreateRequest(templateID string) *types.CreateCubeSandboxReq {
	return &types.CreateCubeSandboxReq{
		Request: &types.Request{RequestID: "req-preview"},
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID: templateID,
			constants.CubeAnnotationsNetWork:              `{"Qos":{"BandWidth":{"Size":1250000,"RefillTime":100}}}`,
			constants.CubeAnnotationsBlkQos:               `{"bandwidth":{"size":67108864,"refill_time":1000}}`,
		},
		Containers: []*types.Container{{
			Image: &types.ImageSpec{
				Token: "image-token",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID:        "rfs-1",
					constants.CubeAnnotationRootfsArtifactToken:     "download-secret",
					constants.CubeAnnotationRootfsArtifactURL:       "http://master:8089/cube/template/artifact/download?artifact_id=rfs-1&token=download-secret",
					constants.CubeAnnotationRootfsArtifactDirectURL: "https://s3/presigned",
					constants.CubeAnnotationsImageToken:             "image-token",
				},
			},
		}},
		CubeNetworkConfig: &types.CubeNetworkConfig{
			Rules: []*types.EgressRule{{
				Action: &types.EgressRuleAction{
					Allow: true,
					Inject: []*types.EgressRuleInject{{
						Header: "Authorization",
						Secret: "upstream-secret",
					}},
				},
			}},
		},
	}
}

func assertCreateRequestCredentialsRedacted(t *testing.T, got, orig *types.CreateCubeSandboxReq) {
	t.Helper()
	assert.Equal(t, "download-secret", orig.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactToken])
	assert.Equal(t, "upstream-secret", orig.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
	assert.NotContains(t, got.Annotations, constants.CubeAnnotationsNetWork)
	assert.NotContains(t, got.Annotations, constants.CubeAnnotationsBlkQos)
	assert.Empty(t, got.Containers[0].Image.Token)
	assert.NotContains(t, got.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactToken)
	assert.NotContains(t, got.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactURL)
	assert.NotContains(t, got.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactDirectURL)
	assert.NotContains(t, got.Containers[0].Image.Annotations, constants.CubeAnnotationsImageToken)
	assert.Equal(t, "rfs-1", got.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactID])
	assert.Empty(t, got.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
}

func TestDeleteTemplateMapsAttemptInProgressToConflict(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() {
		deleteTemplateFn = origDeleteTemplateFn
	})
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		return fmtWrapped(templatecenter.ErrTemplateAttemptInProgress, "build still running")
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template", strings.NewReader(`{"RequestID":"req-1","template_id":"tpl-1"}`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Conflict), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "build still running")
	assert.Equal(t, int64(errorcode.ErrorCode_Conflict), rt.RetCode)
}

func TestDeleteTemplateMapsCleanupLocatorMissingToNotFound(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() {
		deleteTemplateFn = origDeleteTemplateFn
	})
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		return fmtWrapped(templatecenter.ErrTemplateCleanupLocatorMissing, "historical locator missing")
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template", strings.NewReader(`{"RequestID":"req-2","template_id":"tpl-2"}`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_NotFound), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "historical locator missing")
	assert.Equal(t, int64(errorcode.ErrorCode_NotFound), rt.RetCode)
}

func TestDeleteTemplateSuccessResponse(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() {
		deleteTemplateFn = origDeleteTemplateFn
	})
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		return nil
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template", strings.NewReader(`{"RequestID":"req-3","template_id":"tpl-3","instance_type":"cubebox"}`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, "tpl-3", got.TemplateID)
	assert.Equal(t, "req-3", got.RequestID)
	assert.Equal(t, "cubebox", rt.InstanceType)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func fmtWrapped(base error, msg string) error {
	return errors.Join(base, errors.New(msg))
}

func TestDeleteTemplateRejectsMissingTemplateID(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/cube/template", strings.NewReader(`{"RequestID":"req-4"}`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Equal(t, "template_id is required", got.Ret.RetMsg)
}

func TestDeleteTemplateRequestBodyUsesTemplateDeleteRequestSchema(t *testing.T) {
	body, err := json.Marshal(&deleteTemplateRequest{
		RequestID:    "req-5",
		TemplateID:   "tpl-5",
		InstanceType: "cubebox",
	})
	if err != nil {
		t.Fatalf("marshal deleteTemplateRequest failed: %v", err)
	}
	assert.Contains(t, string(body), `"template_id":"tpl-5"`)
	assert.Contains(t, string(body), `"RequestID":"req-5"`)
}

func TestGetTemplateIncludeRequest(t *testing.T) {
	origGetTemplateInfoFn := getTemplateInfoFn
	origGetTemplateRequestFn := getTemplateRequestFn
	origResolveTemplateIdentifierFn := resolveTemplateIdentifierFn
	t.Cleanup(func() {
		getTemplateInfoFn = origGetTemplateInfoFn
		getTemplateRequestFn = origGetTemplateRequestFn
		resolveTemplateIdentifierFn = origResolveTemplateIdentifierFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	getTemplateInfoFn = func(ctx context.Context, templateID string) (*templatecenter.TemplateInfo, error) {
		return &templatecenter.TemplateInfo{
			TemplateID:   templateID,
			InstanceType: "cubebox",
			Version:      "v2",
			Status:       "READY",
			ConfiguredQos: &qos.Config{
				Network: &qos.NetworkConfig{BandwidthMbps: 100, PacketsPerSecond: 5000},
				BlockIO: &qos.BlockIOConfig{ThroughputMiBps: 64, IOPS: 1000},
			},
		}, nil
	}
	var storedReq *types.CreateCubeSandboxReq
	getTemplateRequestFn = func(ctx context.Context, templateID string) (*types.CreateCubeSandboxReq, error) {
		storedReq = sampleCredentialBearingCreateRequest(templateID)
		return storedReq, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/cube/template?template_id=tpl-include&include_request=true", nil)
	rt := &CubeLog.RequestTrace{}
	resp := getTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	if assert.NotNil(t, got.CreateRequest) {
		assert.Equal(t, "tpl-include", got.CreateRequest.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		assertCreateRequestCredentialsRedacted(t, got.CreateRequest, storedReq)
	}
	assert.Equal(t, uint32(100), got.ConfiguredQos.Network.BandwidthMbps)
	assert.Equal(t, uint32(5000), got.ConfiguredQos.Network.PacketsPerSecond)
	assert.Equal(t, uint32(64), got.ConfiguredQos.BlockIO.ThroughputMiBps)
	assert.Equal(t, uint32(1000), got.ConfiguredQos.BlockIO.IOPS)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func TestGetTemplateIncludesFailedJobWithoutPersistedRequest(t *testing.T) {
	origGetTemplateInfoFn := getTemplateInfoFn
	origGetTemplateRequestFn := getTemplateRequestFn
	origResolveTemplateIdentifierFn := resolveTemplateIdentifierFn
	t.Cleanup(func() {
		getTemplateInfoFn = origGetTemplateInfoFn
		getTemplateRequestFn = origGetTemplateRequestFn
		resolveTemplateIdentifierFn = origResolveTemplateIdentifierFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	getTemplateInfoFn = func(ctx context.Context, templateID string) (*templatecenter.TemplateInfo, error) {
		return &templatecenter.TemplateInfo{
			TemplateID: templateID,
			Status:     templatecenter.StatusFailed,
			LastError:  "source image pull timed out",
		}, nil
	}
	getTemplateRequestFn = func(ctx context.Context, templateID string) (*types.CreateCubeSandboxReq, error) {
		return nil, templatecenter.ErrTemplateNotFound
	}

	req := httptest.NewRequest(http.MethodGet, "/cube/template?template_id=tpl-failed&include_request=true", nil)
	rt := &CubeLog.RequestTrace{}
	resp := getTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, templatecenter.StatusFailed, got.Status)
	assert.Equal(t, "source image pull timed out", got.LastError)
	assert.Nil(t, got.CreateRequest)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func TestGetTemplateResolvesAliasBeforeLookup(t *testing.T) {
	origGetTemplateInfoFn := getTemplateInfoFn
	origGetTemplateRequestFn := getTemplateRequestFn
	origResolveTemplateIdentifierFn := resolveTemplateIdentifierFn
	t.Cleanup(func() {
		getTemplateInfoFn = origGetTemplateInfoFn
		getTemplateRequestFn = origGetTemplateRequestFn
		resolveTemplateIdentifierFn = origResolveTemplateIdentifierFn
	})

	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		assert.Equal(t, "stable-python", identifier)
		return "tpl-resolved", nil
	}
	getTemplateInfoFn = func(ctx context.Context, templateID string) (*templatecenter.TemplateInfo, error) {
		assert.Equal(t, "tpl-resolved", templateID)
		return &templatecenter.TemplateInfo{
			TemplateID:   templateID,
			InstanceType: "cubebox",
			Version:      "v2",
			Status:       "READY",
			DisplayName:  "stable-python",
		}, nil
	}
	getTemplateRequestFn = func(ctx context.Context, templateID string) (*types.CreateCubeSandboxReq, error) {
		assert.Equal(t, "tpl-resolved", templateID)
		return &types.CreateCubeSandboxReq{
			Request: &types.Request{RequestID: "req-preview"},
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: templateID,
			},
		}, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/cube/template?template_id=stable-python&include_request=true", nil)
	rt := &CubeLog.RequestTrace{}
	resp := getTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, "tpl-resolved", got.TemplateID)
	assert.Equal(t, "stable-python", got.DisplayName)
	if assert.NotNil(t, got.CreateRequest) {
		assert.Equal(t, "tpl-resolved", got.CreateRequest.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	}
}

func TestGetTemplateIncludesDisplayMetadata(t *testing.T) {
	origGetTemplateInfoFn := getTemplateInfoFn
	origResolveTemplateIdentifierFn := resolveTemplateIdentifierFn
	t.Cleanup(func() {
		getTemplateInfoFn = origGetTemplateInfoFn
		resolveTemplateIdentifierFn = origResolveTemplateIdentifierFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	getTemplateInfoFn = func(ctx context.Context, templateID string) (*templatecenter.TemplateInfo, error) {
		return &templatecenter.TemplateInfo{
			TemplateID:   templateID,
			InstanceType: "cubebox",
			Version:      "v2",
			Status:       "READY",
			DisplayName:  "python-template",
			CreatedAt:    "2026-06-17 12:00:00",
			ImageInfo:    "docker.io/library/python:3.12",
		}, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/cube/template?template_id=tpl-metadata", nil)
	rt := &CubeLog.RequestTrace{}
	resp := getTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, "python-template", got.DisplayName)
	assert.Equal(t, "2026-06-17 12:00:00", got.CreatedAt)
	assert.Equal(t, "docker.io/library/python:3.12", got.ImageInfo)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

// TestSetTemplateAliasHandler_ResolvesIdentifier_And_ReturnsUpdatedDetail
// verifies the happy path: path param is fed to resolveTemplateIdentifierFn,
// setTemplateAliasFn is invoked on the resolved id, and on success the
// refreshed TemplateInfo is returned with RetCode=Success.
func TestSetTemplateAliasHandler_ResolvesIdentifier_And_ReturnsUpdatedDetail(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	origGetInfoFn := getTemplateInfoFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
		getTemplateInfoFn = origGetInfoFn
	})

	var resolvedIdentifier string
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		resolvedIdentifier = identifier
		return "tpl-resolved", nil
	}
	var setCalledID, setCalledAlias string
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		setCalledID = templateID
		setCalledAlias = alias
		return nil
	}
	getTemplateInfoFn = func(ctx context.Context, templateID string) (*templatecenter.TemplateInfo, error) {
		return &templatecenter.TemplateInfo{
			TemplateID:   templateID,
			InstanceType: "cubebox",
			Version:      "v2",
			Status:       "READY",
			DisplayName:  "my-alias",
		}, nil
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/stable-python/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "stable-python")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, "stable-python", resolvedIdentifier,
		"path template_id must be forwarded to resolveTemplateIdentifierFn")
	assert.Equal(t, "tpl-resolved", setCalledID,
		"SetTemplateAlias must be invoked on the resolved id")
	assert.Equal(t, "my-alias", setCalledAlias)
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, "tpl-resolved", got.TemplateID)
	assert.Equal(t, "my-alias", got.DisplayName)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

// TestSetTemplateAliasHandler_ClearPath_NoBody verifies that a PUT with no
// body is treated as a clear (alias=""), matching the shared contract
// ("omitted / null / empty alias -> clear").
func TestSetTemplateAliasHandler_ClearPath_NoBody(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	origGetInfoFn := getTemplateInfoFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
		getTemplateInfoFn = origGetInfoFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	var setCalledAlias string
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		setCalledAlias = alias
		return nil
	}
	getTemplateInfoFn = func(ctx context.Context, templateID string) (*templatecenter.TemplateInfo, error) {
		return &templatecenter.TemplateInfo{TemplateID: templateID, Status: "READY"}, nil
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/tpl-1/alias", nil)
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, "", setCalledAlias, "absent body must arrive as alias=\"\" (clear)")
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}

// TestSetTemplateAliasHandler_400_OnInvalidAlias verifies that
// ErrInvalidAlias from SetTemplateAlias maps to MasterParamsError (400).
// SetTemplateAlias wraps validateTemplateAlias failures in ErrInvalidAlias
// so the handler can distinguish validation errors from raw DB errors
// (which map to 500).
func TestSetTemplateAliasHandler_400_OnInvalidAlias(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		return fmt.Errorf("%w: alias %q is invalid", templatecenter.ErrInvalidAlias, "BadAlias")
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/tpl-1/alias",
		strings.NewReader(`{"alias":"BadAlias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "invalid")
	assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
}

// TestSetTemplateAliasHandler_500_OnUnknownDBError verifies that a raw
// (non-sentinel) DB error from SetTemplateAlias maps to 500 rather than
// being mis-classified as a 400 params error.
func TestSetTemplateAliasHandler_500_OnUnknownDBError(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		return errors.New("connection refused: dial tcp 10.0.0.1:3306: connect: connection refused")
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/tpl-1/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterInternalError), got.Ret.RetCode,
		"raw DB errors must surface as 500, not 400")
	assert.Equal(t, int64(errorcode.ErrorCode_MasterInternalError), rt.RetCode)
}

// TestSetTemplateAliasHandler_404_OnMissingTemplate verifies that
// ErrTemplateNotFound from SetTemplateAlias maps to NotFound (404).
func TestSetTemplateAliasHandler_404_OnMissingTemplate(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		return templatecenter.ErrTemplateNotFound
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/tpl-missing/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "tpl-missing")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_NotFound), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_NotFound), rt.RetCode)
}

// TestSetTemplateAliasHandler_400_OnSnapshot verifies that
// ErrAliasNotApplicableToSnapshot maps to 400 (a snapshot exists but has no
// alias slot — distinct from a genuine 404 "template not found").
func TestSetTemplateAliasHandler_400_OnSnapshot(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		return templatecenter.ErrAliasNotApplicableToSnapshot
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/snap-1/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "snap-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
}

// TestSetTemplateAliasHandler_409_OnDuplicateAlias verifies that a
// duplicate-key error from SetTemplateAlias (two clients racing to claim the
// same alias) is mapped to ErrorCode_Conflict (130409). CubeAPI's map_err
// then translates 130409 → HTTP 409 (design §3.3).
func TestSetTemplateAliasHandler_409_OnDuplicateAlias(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	// Simulate the structured MySQL duplicate-key error returned by the driver.
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		return &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'my-alias' for key 'alias_key'"}
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/tpl-1/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Conflict), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_Conflict), rt.RetCode)
}

// TestSetTemplateAliasHandler_409_OnNotReady verifies that a non-READY target
// is mapped to ErrorCode_Conflict (130409) -> CubeAPI HTTP 409, giving the
// client a clear retry signal (design §3.3, §3.5).
func TestSetTemplateAliasHandler_409_OnNotReady(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return identifier, nil
	}
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		return templatecenter.ErrTemplateNotReady
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/tpl-1/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Conflict), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_Conflict), rt.RetCode)
}

// TestSetTemplateAliasHandler_ResolvesIdentifierFailure_PropagatesNotFound
// verifies that when resolveTemplateIdentifierFn returns ErrTemplateNotFound
// (e.g. alias-as-identifier does not exist), the handler returns 404 rather
// than calling SetTemplateAlias.
func TestSetTemplateAliasHandler_ResolvesIdentifierFailure_PropagatesNotFound(t *testing.T) {
	origResolveFn := resolveTemplateIdentifierFn
	origSetFn := setTemplateAliasFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolveFn
		setTemplateAliasFn = origSetFn
	})
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		return "", templatecenter.ErrTemplateNotFound
	}
	setCalled := false
	setTemplateAliasFn = func(ctx context.Context, templateID, alias string) error {
		setCalled = true
		return nil
	}

	req := httptest.NewRequest(http.MethodPut, "/cube/template/missing-alias/alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "missing-alias")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_NotFound), got.Ret.RetCode)
	assert.False(t, setCalled, "SetTemplateAlias must not be called when resolution fails")
}

// TestSetTemplateAliasHandler_400_OnMissingTemplateID verifies the path
// param is required (empty template_id → 400 before any fn is called).
func TestSetTemplateAliasHandler_400_OnMissingTemplateID(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "/cube/template//alias",
		strings.NewReader(`{"alias":"my-alias"}`))
	rt := &CubeLog.RequestTrace{}
	resp := setTemplateAlias(req, rt, "")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Equal(t, "template_id is required", got.Ret.RetMsg)
}

// ── listTemplates: pagination + batch origin lookup ─────────────────────────

// stubListTemplatesFns swaps the listTemplates/listReplicasForTemplates
// indirection vars and records the paging options and requested template IDs.
func stubListTemplatesFns(
	t *testing.T,
	result *templatecenter.TemplateListResult,
	replicas map[string][]templatecenter.ReplicaStatus,
	replicasErr error,
) (gotOpts *templatecenter.TemplateListOptions, requestedIDs *[]string) {
	t.Helper()
	origList := listTemplatesFn
	origReplicas := listReplicasForTemplatesFn
	t.Cleanup(func() {
		listTemplatesFn = origList
		listReplicasForTemplatesFn = origReplicas
	})
	gotOpts = &templatecenter.TemplateListOptions{}
	var requested []string
	listTemplatesFn = func(ctx context.Context, opts templatecenter.TemplateListOptions) (*templatecenter.TemplateListResult, error) {
		*gotOpts = opts
		return result, nil
	}
	listReplicasForTemplatesFn = func(ctx context.Context, templateIDs []string) (map[string][]templatecenter.ReplicaStatus, error) {
		requested = append(requested, templateIDs...)
		if replicasErr != nil {
			return nil, replicasErr
		}
		return replicas, nil
	}
	return gotOpts, &requested
}

func TestListTemplatesPaginationAndBatchOrigin(t *testing.T) {
	result := &templatecenter.TemplateListResult{
		Templates: []templatecenter.TemplateInfo{
			{TemplateID: "tpl-a"},
			{TemplateID: "tpl-b", OriginNodeID: "node-9"},
		},
		Total: 5,
	}
	replicas := map[string][]templatecenter.ReplicaStatus{
		"tpl-a": {
			{NodeID: "node-1", NodeIP: "10.0.0.1", Status: "FAILED"},
			{NodeID: "node-2", NodeIP: "10.0.0.2", Status: "READY"},
		},
	}
	gotOpts, requestedIDs := stubListTemplatesFns(t, result, replicas, nil)

	req := httptest.NewRequest(http.MethodGet, "/cube/template?limit=2&offset=3", nil)
	rt := &CubeLog.RequestTrace{}
	resp := listTemplates(req, rt)

	got, ok := resp.(*templateListResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, 5, got.Total, "total must be the pre-pagination count")
	assert.Equal(t, 2, len(got.Data))
	assert.Equal(t, templatecenter.TemplateListOptions{Limit: 2, Offset: 3}, *gotOpts)
	// localcache cannot resolve node-9 in tests, so both templates fall back.
	assert.Equal(t, []string{"tpl-a", "tpl-b"}, *requestedIDs)
	if got.Data[0].OriginNodeID != "node-2" || got.Data[0].OriginNodeIP != "10.0.0.2" {
		t.Fatalf("tpl-a origin = %s/%s, want node-2/10.0.0.2", got.Data[0].OriginNodeID, got.Data[0].OriginNodeIP)
	}
	// tpl-b has no replica rows: its origin node id must be preserved as-is.
	if got.Data[1].OriginNodeID != "node-9" {
		t.Fatalf("tpl-b origin node = %s, want node-9", got.Data[1].OriginNodeID)
	}
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func TestListTemplatesWithoutPagingParamsKeepsLegacyBehaviour(t *testing.T) {
	result := &templatecenter.TemplateListResult{
		Templates: []templatecenter.TemplateInfo{{TemplateID: "tpl-a"}, {TemplateID: "tpl-b"}},
	}
	result.Total = len(result.Templates)
	gotOpts, _ := stubListTemplatesFns(t, result, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/cube/template", nil)
	rt := &CubeLog.RequestTrace{}
	resp := listTemplates(req, rt)

	got, ok := resp.(*templateListResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, templatecenter.TemplateListOptions{}, *gotOpts)
	assert.Equal(t, 2, len(got.Data))
	assert.Equal(t, 2, got.Total)
}

func TestListTemplatesLimitZeroMeansAll(t *testing.T) {
	result := &templatecenter.TemplateListResult{
		Templates: []templatecenter.TemplateInfo{{TemplateID: "tpl-a"}, {TemplateID: "tpl-b"}},
	}
	result.Total = len(result.Templates)
	gotOpts, _ := stubListTemplatesFns(t, result, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/cube/template?limit=0", nil)
	rt := &CubeLog.RequestTrace{}
	resp := listTemplates(req, rt)

	got, ok := resp.(*templateListResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	// An explicit limit=0 must be equivalent to omitting the parameter.
	assert.Equal(t, templatecenter.TemplateListOptions{}, *gotOpts)
	assert.Equal(t, 2, len(got.Data))
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func TestListTemplatesRejectsInvalidPagingParams(t *testing.T) {
	for _, rawQuery := range []string{"limit=-1", "limit=abc", "offset=-1", "offset=abc"} {
		req := httptest.NewRequest(http.MethodGet, "/cube/template?"+rawQuery, nil)
		rt := &CubeLog.RequestTrace{}
		resp := listTemplates(req, rt)

		got, ok := resp.(*templateListResponse)
		if !ok {
			t.Fatalf("[%s] unexpected response type %T", rawQuery, resp)
		}
		assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode, rawQuery)
		assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode, rawQuery)
	}
}

// TestListTemplatesBatchFallsBackWhenOriginNodeHasEmptyIP pins the producer/
// consumer agreement: a template whose origin node exists in localcache but
// carries an empty HostIP must still enter the batch lookup and show the
// replica's IP (the pre-batching per-template behaviour).
func TestListTemplatesBatchFallsBackWhenOriginNodeHasEmptyIP(t *testing.T) {
	result := &templatecenter.TemplateListResult{
		Templates: []templatecenter.TemplateInfo{
			{TemplateID: "tpl-empty-ip", OriginNodeID: "node-empty"},
			{TemplateID: "tpl-good-ip", OriginNodeID: "node-good"},
		},
	}
	result.Total = len(result.Templates)
	replicas := map[string][]templatecenter.ReplicaStatus{
		"tpl-empty-ip": {
			{NodeID: "node-1", NodeIP: "10.0.0.1", Status: "READY"},
		},
	}
	gotOpts, requestedIDs := stubListTemplatesFns(t, result, replicas, nil)
	_ = gotOpts

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
		if id == "node-good" {
			return &node.Node{InsID: id, IP: "10.0.0.9"}, true
		}
		if id == "node-empty" {
			return &node.Node{InsID: id, IP: ""}, true
		}
		return nil, false
	})

	req := httptest.NewRequest(http.MethodGet, "/cube/template", nil)
	rt := &CubeLog.RequestTrace{}
	resp := listTemplates(req, rt)

	got, ok := resp.(*templateListResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	// Only the empty-IP template needs the fallback; the good one is skipped.
	assert.Equal(t, []string{"tpl-empty-ip"}, *requestedIDs)
	if got.Data[0].OriginNodeIP != "10.0.0.1" {
		t.Fatalf("tpl-empty-ip origin ip = %q, want the replica IP 10.0.0.1", got.Data[0].OriginNodeIP)
	}
	if got.Data[1].OriginNodeIP != "10.0.0.9" || got.Data[1].OriginNodeID != "node-good" {
		t.Fatalf("tpl-good-ip origin = %s/%s, want node-good/10.0.0.9",
			got.Data[1].OriginNodeID, got.Data[1].OriginNodeIP)
	}
}

// TestBatchReadyReplicaOriginsTrimsIDs pins the batch producer's ID handling:
// template ids are trimmed before the batch query so the map lookup in the
// consumer (also trimmed) cannot miss on padded ids.
func TestBatchReadyReplicaOriginsTrimsIDs(t *testing.T) {
	origReplicas := listReplicasForTemplatesFn
	t.Cleanup(func() { listReplicasForTemplatesFn = origReplicas })
	var requested []string
	listReplicasForTemplatesFn = func(ctx context.Context, templateIDs []string) (map[string][]templatecenter.ReplicaStatus, error) {
		requested = append(requested, templateIDs...)
		return map[string][]templatecenter.ReplicaStatus{}, nil
	}

	infos := []templatecenter.TemplateInfo{
		{TemplateID: "  tpl-padded  ", OriginNodeID: ""},
		{TemplateID: "tpl-clean", OriginNodeID: ""},
	}
	if _, err := batchReadyReplicaOrigins(context.Background(), infos); err != nil {
		t.Fatalf("batchReadyReplicaOrigins: %v", err)
	}
	assert.Equal(t, []string{"tpl-padded", "tpl-clean"}, requested)
}

func TestListTemplatesDegradesWhenBatchReplicaLookupFails(t *testing.T) {
	result := &templatecenter.TemplateListResult{
		Templates: []templatecenter.TemplateInfo{{TemplateID: "tpl-a"}},
	}
	result.Total = len(result.Templates)
	stubListTemplatesFns(t, result, nil, errors.New("db down"))

	req := httptest.NewRequest(http.MethodGet, "/cube/template", nil)
	rt := &CubeLog.RequestTrace{}
	resp := listTemplates(req, rt)

	got, ok := resp.(*templateListResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode,
		"a batch lookup failure must degrade, not fail the list")
	assert.Equal(t, 1, len(got.Data))
	assert.Equal(t, "", got.Data[0].OriginNodeID)
	assert.Equal(t, "", got.Data[0].OriginNodeIP)
}

func TestFirstReadyReplicaOriginFromList(t *testing.T) {
	replicas := []templatecenter.ReplicaStatus{
		{NodeID: "node-1", Status: "READY"},
		{NodeID: "node-2", NodeIP: "10.0.0.2", Status: "FAILED"},
		{NodeID: "node-3", NodeIP: "10.0.0.3", Status: "READY"},
		{NodeID: "node-4", NodeIP: "10.0.0.4", Status: "READY"},
	}
	nodeID, nodeIP := firstReadyReplicaOriginFromList(replicas, "")
	if nodeID != "node-3" || nodeIP != "10.0.0.3" {
		t.Fatalf("got %s/%s, want node-3/10.0.0.3", nodeID, nodeIP)
	}
	// A pre-existing origin node id is preserved, only the IP is filled in.
	nodeID, nodeIP = firstReadyReplicaOriginFromList(replicas, "node-keep")
	if nodeID != "node-keep" || nodeIP != "10.0.0.3" {
		t.Fatalf("got %s/%s, want node-keep/10.0.0.3", nodeID, nodeIP)
	}
	// No replicas: the origin id passes through untouched.
	nodeID, nodeIP = firstReadyReplicaOriginFromList(nil, "node-keep")
	if nodeID != "node-keep" || nodeIP != "" {
		t.Fatalf("got %s/%s, want node-keep/empty", nodeID, nodeIP)
	}
}
