// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func withRuntimeAttachStub(t *testing.T, fn func(context.Context, runtimevolume.AttachRequest) error) {
	t.Helper()
	original := attachRuntimeVolumeFn
	t.Cleanup(func() { attachRuntimeVolumeFn = original })
	attachRuntimeVolumeFn = fn
}

func invokeRuntimeAttachHandler(t *testing.T, body string, rt *CubeLog.RequestTrace) types.Res {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterCubeRoutes(router.Group(CubeURI()))
	request := httptest.NewRequest(http.MethodPost, CubeURI()+SandboxVolumeAttachAction, strings.NewReader(body))
	request = request.WithContext(CubeLog.WithRequestTrace(request.Context(), rt))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
	var response types.Res
	require.NoError(t, common.FastestJsoniter.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Ret)
	return response
}

func TestRuntimeAttachRouteStaysOnCubeMaster(t *testing.T) {
	router := newRouteInspectEngine(t, RegisterCubeRoutes)
	handler := routeHandlerName(router, http.MethodPost, "/cube/sandbox/volume/attach")
	require.True(t, strings.HasSuffix(handler, ".handleSandboxVolumeAttachAction"), handler)
	assert.False(t, hasRoute(router, http.MethodGet, "/cube/sandbox/volume/attach"))
	assert.False(t, hasRoute(newRouteInspectEngine(t, RegisterTemplateRoutes), http.MethodPost, "/cube/sandbox/volume/attach"))
}

func TestRuntimeAttachHandlerPassesBusinessFieldsOnly(t *testing.T) {
	rt := &CubeLog.RequestTrace{}
	called := false
	withRuntimeAttachStub(t, func(ctx context.Context, req runtimevolume.AttachRequest) error {
		called = true
		assert.Same(t, rt, CubeLog.GetTraceInfo(ctx))
		assert.Equal(t, runtimevolume.AttachRequest{
			RequestID: "attach-1", SandboxID: "0123456789abcdef0123456789abcdef", VolumeID: "vol-1",
			ContainerPath: "/data", Readonly: true,
		}, req)
		return nil
	})
	response := invokeRuntimeAttachHandler(t, `{
		"requestID":"attach-1", "sandbox_id":"0123456789abcdef0123456789abcdef",
		"volume_id":"vol-1", "container_path":"/data", "readonly":true,
		"host_ip":"caller-node", "execution_id":"caller-vm", "device_id":"caller-device",
		"backend":"caller-backend", "private_data":"caller-secret"
	}`, rt)
	require.True(t, called)
	assert.Equal(t, "attach-1", response.RequestID)
	assert.Equal(t, int(errorcode.ErrorCode_Success), response.Ret.RetCode)
	assert.Equal(t, "attach-1", rt.RequestID)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", rt.InstanceID)
	assert.Equal(t, "cubebox", rt.InstanceType)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func TestRuntimeAttachHandlerRejectsMalformedBody(t *testing.T) {
	withRuntimeAttachStub(t, func(context.Context, runtimevolume.AttachRequest) error {
		t.Fatal("malformed body must not reach the service")
		return nil
	})
	for _, body := range []string{`{"requestID":`, `{"readonly":"true"}`} {
		t.Run(body, func(t *testing.T) {
			rt := &CubeLog.RequestTrace{}
			response := invokeRuntimeAttachHandler(t, body, rt)
			assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), response.Ret.RetCode)
			assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
		})
	}
}

func TestRuntimeAttachHandlerDoesNotGenerateRequestID(t *testing.T) {
	called := false
	withRuntimeAttachStub(t, func(_ context.Context, req runtimevolume.AttachRequest) error {
		called = true
		assert.Empty(t, req.RequestID)
		assert.False(t, req.Readonly)
		return sandbox.ErrRuntimeAttachInvalidRequest
	})
	response := invokeRuntimeAttachHandler(t, `{"sandbox_id":"0123456789abcdef0123456789abcdef","volume_id":"vol-1","container_path":"/data"}`, &CubeLog.RequestTrace{})
	require.True(t, called)
	assert.Empty(t, response.RequestID)
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), response.Ret.RetCode)
}

func TestRuntimeAttachHandlerMapsErrorsWithoutInternalDetails(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code errorcode.ErrorCode
	}{
		{"invalid", sandbox.ErrRuntimeAttachInvalidRequest, errorcode.ErrorCode_MasterParamsError},
		{"binding conflict", sandbox.ErrRuntimeAttachConflict, errorcode.ErrorCode_Conflict},
		{"rejected", sandbox.ErrRuntimeAttachRejected, errorcode.ErrorCode_Conflict},
		{"unresolved", sandbox.ErrRuntimeAttachUnresolved, errorcode.ErrorCode_Conflict},
		{"pending", sandboxspec.ErrRuntimeAttachPending, errorcode.ErrorCode_Conflict},
		{"paused", pausesnap.ErrBindingExists, errorcode.ErrorCode_Conflict},
		{"busy volume", admission.ErrBusy, errorcode.ErrorCode_Conflict},
		{"replaced volume", admission.ErrVolumeReplaced, errorcode.ErrorCode_Conflict},
		{"lifecycle lock", sandboxlock.ErrLockNotAcquired, errorcode.ErrorCode_Conflict},
		{"snapshot job", templatecenter.ErrTemplateAttemptInProgress, errorcode.ErrorCode_Conflict},
		{"unsupported", runtimevolume.ErrAttachUnsupported, errorcode.ErrorCode_Conflict},
		{"missing spec", sandboxspec.ErrSandboxSpecNotFound, errorcode.ErrorCode_NotFound},
		{"missing record", gorm.ErrRecordNotFound, errorcode.ErrorCode_NotFound},
		{"missing sandbox", sandboxid.ErrNotFound, errorcode.ErrorCode_NotFound},
		{"node unavailable", runtimevolume.ErrNodeUnavailable, errorcode.ErrorCode_MasterUnavailable},
		{"redis unavailable", sandboxlock.ErrRedisUnavailable, errorcode.ErrorCode_MasterUnavailable},
		{"internal", errors.New("internal failure"), errorcode.ErrorCode_MasterInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withRuntimeAttachStub(t, func(context.Context, runtimevolume.AttachRequest) error {
				return fmt.Errorf("private backend and SQL details: %w", tc.err)
			})
			rt := &CubeLog.RequestTrace{}
			response := invokeRuntimeAttachHandler(t, `{"requestID":"attach-errors"}`, rt)
			assert.Equal(t, "attach-errors", response.RequestID)
			assert.Equal(t, int(tc.code), response.Ret.RetCode)
			assert.Equal(t, int64(tc.code), rt.RetCode)
			assert.NotContains(t, response.Ret.RetMsg, "private backend")
			assert.NotContains(t, response.Ret.RetMsg, "SQL")
			if errors.Is(tc.err, sandbox.ErrRuntimeAttachUnresolved) {
				assert.Contains(t, response.Ret.RetMsg, "original requestID")
				assert.Contains(t, response.Ret.RetMsg, "recorded outcome")
			}
			if errors.Is(tc.err, sandbox.ErrRuntimeAttachRejected) {
				assert.Contains(t, response.Ret.RetMsg, "new requestID")
			}
		})
	}
}
