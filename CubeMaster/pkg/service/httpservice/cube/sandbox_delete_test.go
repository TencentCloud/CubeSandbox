// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// TestDeleteSandboxByIDUsesPathWhenBodyEmpty: empty body uses path id.
func TestDeleteSandboxByIDUsesPathWhenBodyEmpty(t *testing.T) {
	patches := gomonkey.ApplyFunc(sandbox.DestroySandbox, func(ctx context.Context, req *types.DeleteCubeSandboxReq) *types.DeleteCubeSandboxRes {
		assert.Equal(t, knownSandboxTestID, req.SandboxID)
		return &types.DeleteCubeSandboxRes{
			SandboxID: req.SandboxID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
		}
	})
	defer patches.Reset()

	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, nil)
	rt := &CubeLog.RequestTrace{}
	resp := deleteSandboxByID(req, rt, knownSandboxTestID)

	got, ok := resp.(*types.DeleteCubeSandboxRes)
	require.True(t, ok, "unexpected response type %T", resp)
	assert.Equal(t, knownSandboxTestID, got.SandboxID)
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

// TestDeleteSandboxByIDPathIsAuthoritative: path id wins; body sandbox_id is ignored.
func TestDeleteSandboxByIDPathIsAuthoritative(t *testing.T) {
	otherID := strings.Repeat("f", len(knownSandboxTestID))
	patches := gomonkey.ApplyFunc(sandbox.DestroySandbox, func(ctx context.Context, req *types.DeleteCubeSandboxReq) *types.DeleteCubeSandboxRes {
		assert.Equal(t, knownSandboxTestID, req.SandboxID)
		return &types.DeleteCubeSandboxRes{
			SandboxID: req.SandboxID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
		}
	})
	defer patches.Reset()

	body := `{"sandbox_id":"` + otherID + `"}`
	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, strings.NewReader(body))
	rt := &CubeLog.RequestTrace{}
	resp := deleteSandboxByID(req, rt, knownSandboxTestID)

	got, ok := resp.(*types.DeleteCubeSandboxRes)
	require.True(t, ok, "unexpected response type %T", resp)
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}

// TestDeleteSandboxByIDRejectsMalformedBody: invalid JSON body is rejected.
func TestDeleteSandboxByIDRejectsMalformedBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, strings.NewReader(`{"sandbox_id":`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteSandboxByID(req, rt, knownSandboxTestID)

	got, ok := resp.(*types.Res)
	require.True(t, ok, "unexpected response type %T", resp)
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
}

// TestDeleteSandboxByIDHonorsOptionsWithNegativeContentLength: options in the
// body (sync, kill_reason) are still parsed when ContentLength is -1, as on
// chunked / HTTP/2 requests.
func TestDeleteSandboxByIDHonorsOptionsWithNegativeContentLength(t *testing.T) {
	patches := gomonkey.ApplyFunc(sandbox.DestroySandbox, func(ctx context.Context, req *types.DeleteCubeSandboxReq) *types.DeleteCubeSandboxRes {
		assert.Equal(t, knownSandboxTestID, req.SandboxID)
		assert.True(t, req.Sync)
		assert.Equal(t, "timeout", req.KillReason)
		return &types.DeleteCubeSandboxRes{
			SandboxID: req.SandboxID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
		}
	})
	defer patches.Reset()

	body := `{"sync":true,"kill_reason":"timeout"}`
	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, strings.NewReader(body))
	req.ContentLength = -1
	rt := &CubeLog.RequestTrace{}
	resp := deleteSandboxByID(req, rt, knownSandboxTestID)

	got, ok := resp.(*types.DeleteCubeSandboxRes)
	require.True(t, ok, "unexpected response type %T", resp)
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}

// TestDeleteSandboxByIDEmptyBodyWithNegativeContentLength: a blank body does
// not error out when ContentLength is -1.
func TestDeleteSandboxByIDEmptyBodyWithNegativeContentLength(t *testing.T) {
	patches := gomonkey.ApplyFunc(sandbox.DestroySandbox, func(ctx context.Context, req *types.DeleteCubeSandboxReq) *types.DeleteCubeSandboxRes {
		assert.Equal(t, knownSandboxTestID, req.SandboxID)
		return &types.DeleteCubeSandboxRes{
			SandboxID: req.SandboxID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
		}
	})
	defer patches.Reset()

	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, strings.NewReader(""))
	req.ContentLength = -1
	rt := &CubeLog.RequestTrace{}
	resp := deleteSandboxByID(req, rt, knownSandboxTestID)

	got, ok := resp.(*types.DeleteCubeSandboxRes)
	require.True(t, ok, "unexpected response type %T", resp)
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}

// TestDeleteSandboxByIDGinHandlerWiresPathParam: the :sandbox_id route
// parameter reaches the delete through the gin handler.
func TestDeleteSandboxByIDGinHandlerWiresPathParam(t *testing.T) {
	var destroyedSandboxID string
	patches := gomonkey.ApplyFunc(sandbox.DestroySandbox, func(ctx context.Context, req *types.DeleteCubeSandboxReq) *types.DeleteCubeSandboxRes {
		destroyedSandboxID = req.SandboxID
		return &types.DeleteCubeSandboxRes{
			SandboxID: req.SandboxID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
		}
	})
	defer patches.Reset()

	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, nil)
	rt := &CubeLog.RequestTrace{}
	req = req.WithContext(CubeLog.WithRequestTrace(req.Context(), rt))

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = req
	c.Params = gin.Params{{Key: "sandbox_id", Value: knownSandboxTestID}}

	deleteSandboxByIDGinHandler(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, knownSandboxTestID, destroyedSandboxID)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

// TestDeleteSandboxByIDThroughRegisteredRoute covers the route registered by
// RegisterCubeRoutes, catching a mismatch with c.Param("sandbox_id").
func TestDeleteSandboxByIDThroughRegisteredRoute(t *testing.T) {
	var destroyedSandboxID string
	patches := gomonkey.ApplyFunc(sandbox.DestroySandbox, func(ctx context.Context, req *types.DeleteCubeSandboxReq) *types.DeleteCubeSandboxRes {
		destroyedSandboxID = req.SandboxID
		return &types.DeleteCubeSandboxRes{
			SandboxID: req.SandboxID,
			Ret:       &types.Ret{RetCode: int(errorcode.ErrorCode_Success)},
		}
	})
	defer patches.Reset()

	r := newRouteInspectEngine(t, RegisterCubeRoutes)

	rt := &CubeLog.RequestTrace{}
	req := httptest.NewRequest(http.MethodDelete, "/cube/sandbox/"+knownSandboxTestID, nil)
	req = req.WithContext(CubeLog.WithRequestTrace(req.Context(), rt))
	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, knownSandboxTestID, destroyedSandboxID)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}
