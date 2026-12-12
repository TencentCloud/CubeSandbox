// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/handler"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

func TestGlobalEgressHandlerEndpointsAndSanitization(t *testing.T) {
	var capturedOp string
	fs := &fakeNodeService{
		getGlobalEgressView: func(context.Context) (*model.GlobalEgressView, error) {
			return &model.GlobalEgressView{Revision: 3, SpecHash: "h3"}, nil
		},
		replaceGlobalEgressPolicy: func(_ context.Context, _ *model.GlobalEgressReplaceRequest, op string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
			capturedOp = op
			return &model.GlobalEgressView{Revision: 4}, &model.GlobalEgressPropagation{Total: 1, Pushed: 1}, nil
		},
		patchGlobalEgressPolicy: func(_ context.Context, _ *model.GlobalEgressPatchRequest, op string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
			capturedOp = op
			return nil, nil, service.ErrGlobalEgressRevisionConflict
		},
		resetGlobalEgressPolicy: func(_ context.Context, op string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
			capturedOp = op
			return &model.GlobalEgressView{Revision: 5}, &model.GlobalEgressPropagation{}, nil
		},
		listGlobalEgressHistory: func(_ context.Context, limit int) ([]model.GlobalEgressHistoryEntry, error) {
			return []model.GlobalEgressHistoryEntry{{Type: model.OpSetGlobalEgress, Operator: "alice"}}, nil
		},
		getOpsAgentGlobalEgressSpec: func(_ context.Context, nodeID string) (*model.OpsAgentGlobalEgressSpecResponse, error) {
			return &model.OpsAgentGlobalEgressSpecResponse{Managed: true, Revision: 5, SpecHash: "h5"}, nil
		},
	}

	r := gin.New()
	handler.NewGlobalEgressHandler(fs).Register(r.Group("/internal/v1"))
	handler.NewOpsAgentHandler(fs).Register(r.Group("/internal/v1/ops-agent"))

	// GET
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/cluster/network/global-egress-policy", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"h3"`) {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}

	// PUT with control chars & >128 char ?operator= gets sanitized and truncated.
	dirtyOp := "alice\r\n" + strings.Repeat("x", 200)
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy?operator="+url.QueryEscape(dirtyOp),
		strings.NewReader(`{"deny_out":["10.0.0.0/8"],"allow_out":[]}`))
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	if strings.ContainsAny(capturedOp, "\r\n") || len([]rune(capturedOp)) != 128 {
		t.Fatalf("operator not sanitized/truncated: len=%d val=%q", len([]rune(capturedOp)), capturedOp)
	}

	// PATCH revision conflict maps to 409 Conflict.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/internal/v1/cluster/network/global-egress-policy",
		strings.NewReader(`{"add_allow_out":["10.96.0.10:53:udp"]}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH conflict = %d, want 409", rec.Code)
	}

	// Oversized body (>1 MiB) maps to 400 Bad Request.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy",
		bytes.NewReader(bytes.Repeat([]byte("a"), (1<<20)+1024))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized PUT = %d, want 400", rec.Code)
	}

	// POST reset-defaults
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/v1/cluster/network/global-egress-policy/reset-defaults?operator=bob", nil))
	if rec.Code != http.StatusOK || capturedOp != "bob" {
		t.Fatalf("POST reset = %d op=%q", rec.Code, capturedOp)
	}

	// GET history
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/cluster/network/global-egress-policy/history?limit=5", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"alice"`) {
		t.Fatalf("GET history = %d %s", rec.Code, rec.Body.String())
	}

	// OpsAgent pull endpoint
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/ops-agent/node-1/config/global-egress", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"h5"`) {
		t.Fatalf("OpsAgent pull = %d %s", rec.Code, rec.Body.String())
	}
}
