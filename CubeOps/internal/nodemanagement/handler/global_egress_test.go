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
)

func TestGlobalEgressHandlerRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var gotReq *model.GlobalEgressReplaceRequest
	var gotOp string
	fs := &fakeNodeService{
		getGlobalEgressView: func(ctx context.Context) (*model.GlobalEgressView, error) {
			return &model.GlobalEgressView{
				Revision: 3,
				Source:   model.GlobalEgressSourceRuntime,
				Spec:     model.DefaultGlobalEgressSpec(),
			}, nil
		},
		replaceGlobalEgressPolicy: func(ctx context.Context, req *model.GlobalEgressReplaceRequest, operator string) (*model.GlobalEgressView, error) {
			gotReq = req
			gotOp = operator
			if req.Revision != nil && *req.Revision == 1 {
				return nil, service.ErrGlobalEgressRevisionConflict
			}
			return &model.GlobalEgressView{
				Revision: 4,
				Source:   model.GlobalEgressSourceRuntime,
				Spec:     model.DefaultGlobalEgressSpec(),
			}, nil
		},
	}

	r := gin.New()
	handler.NewGlobalEgressHandler(fs).Register(r.Group("/internal/v1"))

	// GET returns view directly.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/cluster/network/global-egress-policy", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var view model.GlobalEgressView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if view.Revision != 3 || !view.Spec.Enabled {
		t.Fatalf("unexpected GET view: %+v", view)
	}

	// PUT succeeds and returns GlobalEgressView directly.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy?operator=alice",
		bytes.NewBufferString(`{"revision":3,"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if gotOp != "alice" || gotReq == nil || gotReq.Enabled == nil || *gotReq.Enabled {
		t.Fatalf("unexpected PUT capture: op=%q req=%+v", gotOp, gotReq)
	}
	var putView model.GlobalEgressView
	if err := json.Unmarshal(w.Body.Bytes(), &putView); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if putView.Revision != 4 {
		t.Fatalf("PUT view revision = %d, want 4", putView.Revision)
	}

	// PUT with stale revision returns 409 Conflict.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/internal/v1/cluster/network/global-egress-policy",
		bytes.NewBufferString(`{"revision":1,"enabled":true}`))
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
