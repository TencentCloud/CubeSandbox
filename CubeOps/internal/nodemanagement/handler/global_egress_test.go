// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/handler"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func TestGlobalEgressHandlerRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var gotReq *model.GlobalEgressReplaceRequest
	var gotOp string
	fs := &fakeNodeService{
		getGlobalEgressPolicy: func(ctx context.Context) (*model.GlobalEgressPolicy, error) {
			return &model.GlobalEgressPolicy{
				Revision: 3,
				Spec:     globalegress.DefaultSpec(),
			}, nil
		},
		replaceGlobalEgressPolicy: func(ctx context.Context, req *model.GlobalEgressReplaceRequest, operator string) (*model.GlobalEgressPolicy, error) {
			gotReq = req
			gotOp = operator
			if req.Revision != nil && *req.Revision == 1 {
				return nil, service.ErrGlobalEgressRevisionConflict
			}
			return &model.GlobalEgressPolicy{
				Revision: 4,
				Spec:     globalegress.DefaultSpec(),
			}, nil
		},
	}

	r := gin.New()
	handler.NewGlobalEgressHandler(fs).Register(r.Group("/internal/v1"))

	// GET returns policy directly without node list.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/cluster/network/global-egress-policy", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var policy model.GlobalEgressPolicy
	if err := json.Unmarshal(w.Body.Bytes(), &policy); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if policy.Revision != 3 || policy.Spec.Enabled {
		t.Fatalf("unexpected GET policy: %+v", policy)
	}

	// PUT succeeds and returns GlobalEgressPolicy directly.
	fullBody := `{"revision":3,"enabled":false,"deny_out":["10.0.0.0/8"],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy?operator=alice",
		bytes.NewBufferString(fullBody))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if gotOp != "alice" || gotReq == nil || gotReq.Enabled == nil || *gotReq.Enabled {
		t.Fatalf("unexpected PUT capture: op=%q req=%+v", gotOp, gotReq)
	}
	var putPolicy model.GlobalEgressPolicy
	if err := json.Unmarshal(w.Body.Bytes(), &putPolicy); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if putPolicy.Revision != 4 {
		t.Fatalf("PUT policy revision = %d, want 4", putPolicy.Revision)
	}

	// Unknown JSON fields are rejected with 400.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy",
		bytes.NewBufferString(`{"revision":3,"enabled":true,"unknown_field":1}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field PUT status = %d, want 400: %s", w.Code, w.Body.String())
	}

	// PUT with stale revision returns 409 Conflict.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy",
		bytes.NewBufferString(`{"revision":1,"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale PUT status = %d, want 409: %s", w.Code, w.Body.String())
	}

	// Removed routes return 404/405.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPatch, "/internal/v1/cluster/network/global-egress-policy"},
		{http.MethodPost, "/internal/v1/cluster/network/global-egress-policy/reset-defaults"},
		{http.MethodGet, "/internal/v1/cluster/network/global-egress-policy/history"},
	} {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(tc.method, tc.path, nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s status = %d, want 404/405", tc.method, tc.path, w.Code)
		}
	}
}
