// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// Drives handleSandboxLogsAction with stubs; returns response and captured request.
func invokeLogsHandler(t *testing.T, body string, hostIP string, fromPause bool,
	rsp *cubebox.GetSandboxEventsResponse, rpcErr error) (SandboxLogsRes, *cubebox.GetSandboxEventsRequest) {
	t.Helper()

	var gotReq *cubebox.GetSandboxEventsRequest
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(sandbox.ResolveSandboxID, func(_ context.Context, sandboxID string) (string, error) {
		return sandboxID, nil
	})
	patches.ApplyFunc(sandbox.ResolveEventHostIP, func(context.Context, string) (string, bool) {
		return hostIP, fromPause
	})
	patches.ApplyFunc(cubelet.GetSandboxEvents, func(_ context.Context, _ string, req *cubebox.GetSandboxEventsRequest) (*cubebox.GetSandboxEventsResponse, error) {
		gotReq = req
		return rsp, rpcErr
	})

	req := httptest.NewRequest("POST", "/cube/sandbox/logs", strings.NewReader(body))
	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req.WithContext(ctx)
	handleSandboxLogsAction(c)

	var got SandboxLogsRes
	require.NoError(t, common.FastestJsoniter.Unmarshal(w.Body.Bytes(), &got))
	return got, gotReq
}

func TestHandleSandboxLogsActionForwardsCursorTailAndLimit(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		Events: []*cubebox.SandboxEvent{{
			Timestamp: "2026-07-22T10:00:00Z",
			Message:   "hello",
			Level:     "info",
			Module:    "Shim",
		}},
		NextCursor: 1784695200000,
		HasMore:    true,
	}

	got, gotReq := invokeLogsHandler(t,
		`{"sandboxID":"sb-1","cursor":1000,"limit":9999}`, "10.0.0.1", false, rsp, nil)

	assert.Equal(t, 0, got.Ret.RetCode)
	// limit is capped at maxLogLimit; cursor and tail flow through.
	assert.Equal(t, int32(maxLogLimit), gotReq.GetLimit())
	assert.Equal(t, int64(1000), gotReq.GetCursor())
	assert.False(t, gotReq.GetTail())
	// Response carries entries plus pagination fields and module.
	require.Len(t, got.Logs, 1)
	assert.Equal(t, "Shim", got.Logs[0].Module)
	assert.Equal(t, int64(1784695200000), got.NextCursor)
	assert.True(t, got.HasMore)
}

func TestHandleSandboxLogsActionRejectsTailWithCursor(t *testing.T) {
	got, gotReq := invokeLogsHandler(t,
		`{"sandboxID":"sb-1","tail":true,"cursor":1000}`, "10.0.0.1", false, nil, nil)

	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "mutually exclusive")
	assert.Nil(t, gotReq)
}

func TestHandleSandboxLogsActionForwardsCursorSeqIncludingZero(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret:    &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		Events: []*cubebox.SandboxEvent{},
	}

	got, gotReq := invokeLogsHandler(t,
		`{"sandboxID":"sb-1","cursor":1000,"cursorSeq":0}`, "10.0.0.1", false, rsp, nil)

	assert.Equal(t, 0, got.Ret.RetCode)
	require.NotNil(t, gotReq)
	require.NotNil(t, gotReq.CursorSeq, "cursorSeq 0 must be forwarded, not treated as unset")
	assert.Equal(t, int64(0), gotReq.GetCursorSeq())
}

func TestHandleSandboxLogsActionOmittedCursorSeqStaysUnset(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret:    &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		Events: []*cubebox.SandboxEvent{},
	}

	_, gotReq := invokeLogsHandler(t, `{"sandboxID":"sb-1","cursor":1000}`, "10.0.0.1", false, rsp, nil)

	require.NotNil(t, gotReq)
	assert.Nil(t, gotReq.CursorSeq, "legacy cursor-only requests must stay on the ms-only path")
}

func TestHandleSandboxLogsActionReturnsNextCursorSeqZero(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret:           &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		Events:        []*cubebox.SandboxEvent{{Timestamp: "2026-07-22T10:00:00Z", Message: "x"}},
		NextCursor:    1784695200000,
		NextCursorSeq: 0,
		HasMore:       true,
	}

	req := httptest.NewRequest("POST", "/cube/sandbox/logs", strings.NewReader(`{"sandboxID":"sb-1"}`))
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(sandbox.ResolveSandboxID, func(_ context.Context, id string) (string, error) { return id, nil })
	patches.ApplyFunc(sandbox.ResolveEventHostIP, func(context.Context, string) (string, bool) { return "10.0.0.1", false })
	patches.ApplyFunc(cubelet.GetSandboxEvents, func(context.Context, string, *cubebox.GetSandboxEventsRequest) (*cubebox.GetSandboxEventsResponse, error) {
		return rsp, nil
	})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req.WithContext(CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{}))
	handleSandboxLogsAction(c)

	// The raw body must carry nextCursorSeq even when it is 0.
	assert.Contains(t, w.Body.String(), `"nextCursorSeq":0`)
}

func TestHandleSandboxLogsActionRejectsInvalidCursorSeq(t *testing.T) {
	for name, body := range map[string]string{
		"negative":           `{"sandboxID":"sb-1","cursor":1000,"cursorSeq":-1}`,
		"without cursor":     `{"sandboxID":"sb-1","cursorSeq":0}`,
		"tail with seq":      `{"sandboxID":"sb-1","tail":true,"cursorSeq":0}`,
		"zero cursor w/ seq": `{"sandboxID":"sb-1","cursor":0,"cursorSeq":3}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, gotReq := invokeLogsHandler(t, body, "10.0.0.1", false, nil, nil)
			assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
			assert.Nil(t, gotReq)
		})
	}
}

func TestHandleSandboxLogsActionRejectsUnparsableQueryCursorSeq(t *testing.T) {
	for _, seq := range []string{"bad", "1.5", "99999999999999999999"} {
		t.Run(seq, func(t *testing.T) {
			var gotReq *cubebox.GetSandboxEventsRequest
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(cubelet.GetSandboxEvents, func(_ context.Context, _ string, req *cubebox.GetSandboxEventsRequest) (*cubebox.GetSandboxEventsResponse, error) {
				gotReq = req
				return nil, nil
			})

			// Non-JSON body selects the query-param path.
			req := httptest.NewRequest("POST", "/cube/sandbox/logs?sandbox_id=sb-1&cursor=1000&cursorSeq="+seq, strings.NewReader(""))
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req.WithContext(CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{}))
			handleSandboxLogsAction(c)

			var got SandboxLogsRes
			require.NoError(t, common.FastestJsoniter.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
			assert.Nil(t, gotReq, "no Cubelet RPC for a rejected cursorSeq")
		})
	}
}

func TestHandleSandboxLogsActionAcceptsQueryCursorSeqZero(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret:    &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		Events: []*cubebox.SandboxEvent{},
	}
	var gotReq *cubebox.GetSandboxEventsRequest
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(sandbox.ResolveSandboxID, func(_ context.Context, id string) (string, error) { return id, nil })
	patches.ApplyFunc(sandbox.ResolveEventHostIP, func(context.Context, string) (string, bool) { return "10.0.0.1", false })
	patches.ApplyFunc(cubelet.GetSandboxEvents, func(_ context.Context, _ string, req *cubebox.GetSandboxEventsRequest) (*cubebox.GetSandboxEventsResponse, error) {
		gotReq = req
		return rsp, nil
	})

	req := httptest.NewRequest("POST", "/cube/sandbox/logs?sandbox_id=sb-1&cursor=1000&cursorSeq=0", strings.NewReader(""))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req.WithContext(CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{}))
	handleSandboxLogsAction(c)

	require.NotNil(t, gotReq)
	require.NotNil(t, gotReq.CursorSeq, "a valid query cursorSeq of 0 must be forwarded")
	assert.Equal(t, int64(0), gotReq.GetCursorSeq())
}

func TestHandleSandboxLogsActionUnresolvableHostIsRetryable(t *testing.T) {
	got, gotReq := invokeLogsHandler(t, `{"sandboxID":"sb-1"}`, "", false, nil, nil)

	assert.Equal(t, int(errorcode.ErrorCode_ConnHostFailed), got.Ret.RetCode)
	assert.Nil(t, gotReq)
}

func TestHandleSandboxLogsActionPausesnapRoutingStillServes(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret:    &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
		Events: []*cubebox.SandboxEvent{},
	}

	got, gotReq := invokeLogsHandler(t, `{"sandboxID":"sb-1","tail":true}`, "10.0.0.2", true, rsp, nil)

	assert.Equal(t, 0, got.Ret.RetCode)
	assert.NotNil(t, gotReq)
	assert.True(t, gotReq.GetTail())
}

func TestClassifyCubeletEventError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode errorcode.ErrorCode
		wantMsg  string
	}{
		{
			name:     "wrapped ret error keeps its code",
			err:      ret.Err(errorcode.ErrorCode_ConnHostFailed, "dial tcp 10.0.0.1:7559: refused"),
			wantCode: errorcode.ErrorCode_ConnHostFailed,
			wantMsg:  "failed to fetch sandbox events from cubelet",
		},
		{
			name:     "unimplemented reports upgrade order",
			err:      status.Error(codes.Unimplemented, "unknown method"),
			wantCode: errorcode.ErrorCode_MasterInternalError,
			wantMsg:  "cubelet does not support GetSandboxEvents; upgrade cubelet on the owning node first",
		},
		{
			name:     "unavailable stays retryable",
			err:      status.Error(codes.Unavailable, "transport closing"),
			wantCode: errorcode.ErrorCode_ConnHostFailed,
			wantMsg:  "cubelet unreachable",
		},
		{
			name:     "deadline stays retryable",
			err:      status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
			wantCode: errorcode.ErrorCode_ConnHostFailed,
			wantMsg:  "cubelet unreachable",
		},
		{
			name:     "other grpc errors are internal",
			err:      status.Error(codes.Internal, "boom"),
			wantCode: errorcode.ErrorCode_MasterInternalError,
			wantMsg:  "failed to fetch sandbox events from cubelet",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, msg := classifyCubeletEventError(tc.err)
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, tc.wantMsg, msg)
			assert.NotContains(t, msg, "10.0.0.1")
		})
	}
}

// marshalRes serialises the response the way handleSandboxLogsAction does and
// reports whether the body carries an explicit null logs field.
func marshalRes(t *testing.T, res *SandboxLogsRes) string {
	t.Helper()
	body, err := fastJSON.Marshal(res)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	return string(body)
}

// A nil slice handed to the constructor must still encode as []; CubeAPI decodes
// logs as Vec<T> and rejects an explicit null with a 500.
func TestNewSandboxLogsResNeverEncodesNull(t *testing.T) {
	body := marshalRes(t, newSandboxLogsRes(&types.Ret{RetCode: 0}, nil))
	if strings.Contains(body, `"logs":null`) || !strings.Contains(body, `"logs":[]`) {
		t.Fatalf("nil logs must be normalised to []: %s", body)
	}
}

// Proxied path keeps the same invariant: [] not null.
func TestHandleSandboxLogsActionEmptyEventsEncodeEmptyArray(t *testing.T) {
	rsp := &cubebox.GetSandboxEventsResponse{
		Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
	}
	got, _ := invokeLogsHandler(t, `{"sandboxID":"sb-1"}`, "10.0.0.1", false, rsp, nil)

	assert.NotNil(t, got.Logs)
	assert.Empty(t, got.Logs)
	body := marshalRes(t, &got)
	if strings.Contains(body, `"logs":null`) || !strings.Contains(body, `"logs":[]`) {
		t.Fatalf("an empty event page must encode as []: %s", body)
	}
}
