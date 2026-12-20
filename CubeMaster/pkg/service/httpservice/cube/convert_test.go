// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func TestConvertTemplateHTTPValidationAndMapping(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origConvert := convertTemplateFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		convertTemplateFn = origConvert
	})

	reqMissing := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(`{"backend":"cubestor"}`))
	resp := convertTemplate(reqMissing, &CubeLog.RequestTrace{}).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), resp.Ret.RetCode)

	resolveTemplateIdentifierFn = func(context.Context, string) (string, error) {
		return "tpl-resolved", nil
	}

	cases := []struct {
		err  error
		want errorcode.ErrorCode
	}{
		{templatecenter.ErrTemplateNotFound, errorcode.ErrorCode_NotFound},
		{templatecenter.ErrConvertSameBackend, errorcode.ErrorCode_MasterParamsError},
		{templatecenter.ErrConvertUnsupportedBackend, errorcode.ErrorCode_MasterParamsError},
		{templatecenter.ErrInvalidAlias, errorcode.ErrorCode_MasterParamsError},
		{templatecenter.ErrConvertSourceNotReady, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertNoCompatibleNode, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertRequestMismatch, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrTemplateAttemptInProgress, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrTemplateNotReady, errorcode.ErrorCode_Conflict},
		{errors.New("unexpected"), errorcode.ErrorCode_MasterInternalError},
	}
	for _, tc := range cases {
		convertTemplateFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
			return nil, fmt.Errorf("wrap: %w", tc.err)
		}
		req := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(`{"template_id":"alias-1","backend":"cubestor"}`))
		rt := &CubeLog.RequestTrace{}
		out := convertTemplate(req, rt).(*convertBackendResponse)
		require.Equal(t, int(tc.want), out.Ret.RetCode, "err=%v", tc.err)
		require.Equal(t, int64(tc.want), rt.RetCode)
	}

	convertTemplateFn = func(_ context.Context, sourceID, backend string) (*templatecenter.ConvertResult, error) {
		require.Equal(t, "tpl-resolved", sourceID)
		require.Equal(t, "cubestor", backend)
		return &templatecenter.ConvertResult{
			SourceID: "tpl-resolved",
			ID:       "tpl-new",
			Backend:  "cubestor",
			NodeID:   "node-1",
		}, nil
	}
	reqOK := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(`{"template_id":"alias-1","backend":"cubestor"}`))
	rtOK := &CubeLog.RequestTrace{}
	outOK := convertTemplate(reqOK, rtOK).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_Success), outOK.Ret.RetCode)
	require.Equal(t, "tpl-resolved", outOK.SourceID)
	require.Equal(t, "tpl-new", outOK.ID)
	require.Equal(t, "cubestor", outOK.Backend)
	require.Equal(t, "node-1", outOK.NodeID)
}

func TestConvertSnapshotHTTPValidationAndMapping(t *testing.T) {
	origConvert := convertSnapshotFn
	t.Cleanup(func() { convertSnapshotFn = origConvert })

	reqMissing := httptest.NewRequest(http.MethodPost, "/cube/snapshot/convert", strings.NewReader(`{"backend":"cubestor"}`))
	resp := convertSnapshot(reqMissing, &CubeLog.RequestTrace{}).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), resp.Ret.RetCode)

	cases := []struct {
		err  error
		want errorcode.ErrorCode
	}{
		{templatecenter.ErrSnapshotNotFound, errorcode.ErrorCode_NotFound},
		{templatecenter.ErrConvertAmbiguousSnapshotName, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertRemoteNotReady, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertInProgress, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertSourceNotReady, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrSnapshotExpired, errorcode.ErrorCode_Conflict},
	}
	for _, tc := range cases {
		convertSnapshotFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
			return nil, fmt.Errorf("wrap: %w", tc.err)
		}
		req := httptest.NewRequest(http.MethodPost, "/cube/snapshot/convert", strings.NewReader(`{"snapshot_id":"snap-1","backend":"cubestor"}`))
		out := convertSnapshot(req, &CubeLog.RequestTrace{}).(*convertBackendResponse)
		require.Equal(t, int(tc.want), out.Ret.RetCode, "err=%v", tc.err)
	}

	convertSnapshotFn = func(_ context.Context, sourceID, backend string) (*templatecenter.ConvertResult, error) {
		require.Equal(t, "snap-1", sourceID)
		require.Equal(t, "cubestor", backend)
		return &templatecenter.ConvertResult{
			SourceID: "snap-1",
			ID:       "snap-new",
			Backend:  "cubestor",
			NodeID:   "node-1",
		}, nil
	}
	reqOK := httptest.NewRequest(http.MethodPost, "/cube/snapshot/convert", strings.NewReader(`{"snapshot_id":"snap-1","backend":"cubestor"}`))
	outOK := convertSnapshot(reqOK, &CubeLog.RequestTrace{}).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_Success), outOK.Ret.RetCode)
	require.Equal(t, "snap-1", outOK.SourceID)
	require.Equal(t, "snap-new", outOK.ID)
	require.Equal(t, "node-1", outOK.NodeID)
}

// #71 #72: the HTTP layer forwards the raw backend verbatim and maps the
// domain-layer validation errors; validation itself lives in ConvertTemplate /
// ConvertSnapshot so every caller gets the same rule.
func TestConvertHTTPForwardsBackendAndMapsValidation(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origTemplate := convertTemplateFn
	origSnapshot := convertSnapshotFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		convertTemplateFn = origTemplate
		convertSnapshotFn = origSnapshot
	})
	resolveTemplateIdentifierFn = func(context.Context, string) (string, error) { return "tpl-resolved", nil }

	var gotTemplateBackend, gotSnapshotBackend string
	convertTemplateFn = func(_ context.Context, _, backend string) (*templatecenter.ConvertResult, error) {
		gotTemplateBackend = backend
		if strings.TrimSpace(backend) == "" {
			return nil, templatecenter.ErrConvertTargetBackendRequired
		}
		return nil, templatecenter.ErrConvertTargetBackendUnsupported
	}
	convertSnapshotFn = func(_ context.Context, _, backend string) (*templatecenter.ConvertResult, error) {
		gotSnapshotBackend = backend
		if strings.TrimSpace(backend) == "" {
			return nil, templatecenter.ErrConvertTargetBackendRequired
		}
		return nil, templatecenter.ErrConvertTargetBackendUnsupported
	}

	for _, backend := range []string{"", "xfs", "jfs", "s3"} {
		body := fmt.Sprintf(`{"template_id":"alias-1","backend":%q}`, backend)
		req := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(body))
		out := convertTemplate(req, &CubeLog.RequestTrace{}).(*convertBackendResponse)
		require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), out.Ret.RetCode, "backend=%q", backend)
		require.Equal(t, backend, gotTemplateBackend, "the raw backend must reach the domain layer")

		snapBody := fmt.Sprintf(`{"snapshot_id":"snap-1","backend":%q}`, backend)
		snapReq := httptest.NewRequest(http.MethodPost, "/cube/snapshot/convert", strings.NewReader(snapBody))
		snapOut := convertSnapshot(snapReq, &CubeLog.RequestTrace{}).(*convertBackendResponse)
		require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), snapOut.Ret.RetCode, "backend=%q", backend)
		require.Equal(t, backend, gotSnapshotBackend)
	}
}

// #73: the new target-backend errors map to a parameter error, and an
// in-progress target maps to a conflict.
func TestConvertHTTPNewErrorMapping(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origTemplate := convertTemplateFn
	origSnapshot := convertSnapshotFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		convertTemplateFn = origTemplate
		convertSnapshotFn = origSnapshot
	})
	resolveTemplateIdentifierFn = func(context.Context, string) (string, error) { return "tpl-resolved", nil }

	cases := []struct {
		err  error
		want errorcode.ErrorCode
	}{
		{templatecenter.ErrConvertTargetBackendRequired, errorcode.ErrorCode_MasterParamsError},
		{templatecenter.ErrConvertTargetBackendUnsupported, errorcode.ErrorCode_MasterParamsError},
		{templatecenter.ErrTemplateAttemptInProgress, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertAmbiguousSnapshotName, errorcode.ErrorCode_Conflict},
		{templatecenter.ErrConvertRemoteNotReady, errorcode.ErrorCode_Conflict},
	}
	for _, tc := range cases {
		convertTemplateFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
			return nil, fmt.Errorf("wrap: %w", tc.err)
		}
		convertSnapshotFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
			return nil, fmt.Errorf("wrap: %w", tc.err)
		}
		req := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(`{"template_id":"a","backend":"cubestor"}`))
		out := convertTemplate(req, &CubeLog.RequestTrace{}).(*convertBackendResponse)
		require.Equal(t, int(tc.want), out.Ret.RetCode, "err=%v", tc.err)

		snapReq := httptest.NewRequest(http.MethodPost, "/cube/snapshot/convert", strings.NewReader(`{"snapshot_id":"s","backend":"cubestor"}`))
		snapOut := convertSnapshot(snapReq, &CubeLog.RequestTrace{}).(*convertBackendResponse)
		require.Equal(t, int(tc.want), snapOut.Ret.RetCode, "err=%v", tc.err)
	}
}

// #74: a failed conversion still reports the created target so an operator can
// clean it up by ID.
func TestConvertHTTPFailureReturnsPartialResult(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origTemplate := convertTemplateFn
	origSnapshot := convertSnapshotFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		convertTemplateFn = origTemplate
		convertSnapshotFn = origSnapshot
	})
	resolveTemplateIdentifierFn = func(context.Context, string) (string, error) { return "tpl-resolved", nil }

	partial := &templatecenter.ConvertResult{
		SourceID: "tpl-resolved",
		ID:       "tpl-new",
		Backend:  "cubestor",
		NodeID:   "node-1",
	}
	convertTemplateFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
		return partial, errors.New("cubelet copy failed")
	}
	convertSnapshotFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
		return &templatecenter.ConvertResult{SourceID: "snap-1", ID: "snap-new", Backend: "cubestor", NodeID: "node-1"}, errors.New("copy failed")
	}

	req := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(`{"template_id":"a","backend":"cubestor"}`))
	out := convertTemplate(req, &CubeLog.RequestTrace{}).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_MasterInternalError), out.Ret.RetCode)
	require.Equal(t, "tpl-resolved", out.SourceID)
	require.Equal(t, "tpl-new", out.ID, "the created target ID must be reported so it can be deleted")
	require.Equal(t, "node-1", out.NodeID)

	snapReq := httptest.NewRequest(http.MethodPost, "/cube/snapshot/convert", strings.NewReader(`{"snapshot_id":"s","backend":"cubestor"}`))
	snapOut := convertSnapshot(snapReq, &CubeLog.RequestTrace{}).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_MasterInternalError), snapOut.Ret.RetCode)
	require.Equal(t, "snap-new", snapOut.ID)
	require.Equal(t, "node-1", snapOut.NodeID)
}

// #75: a successful response carries the converted object identity.
func TestConvertHTTPSuccessResponseFields(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origTemplate := convertTemplateFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		convertTemplateFn = origTemplate
	})
	resolveTemplateIdentifierFn = func(context.Context, string) (string, error) { return "tpl-resolved", nil }
	convertTemplateFn = func(context.Context, string, string) (*templatecenter.ConvertResult, error) {
		return &templatecenter.ConvertResult{
			SourceID: "tpl-resolved",
			ID:       "tpl-new",
			Backend:  "cubestor",
			NodeID:   "node-1",
		}, nil
	}

	rt := &CubeLog.RequestTrace{}
	req := httptest.NewRequest(http.MethodPost, "/cube/template/convert", strings.NewReader(`{"template_id":"a","backend":"cubestor"}`))
	out := convertTemplate(req, rt).(*convertBackendResponse)
	require.Equal(t, int(errorcode.ErrorCode_Success), out.Ret.RetCode)
	require.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
	require.Equal(t, "tpl-resolved", out.SourceID)
	require.Equal(t, "tpl-new", out.ID)
	require.Equal(t, "cubestor", out.Backend)
	require.Equal(t, "node-1", out.NodeID)
}
