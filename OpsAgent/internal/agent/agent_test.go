// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tencentcloud/CubeSandbox/OpsAgent/internal/config"
	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

type stubDomain struct{}

func (stubDomain) Name() string              { return "stub" }
func (stubDomain) Reconcile(context.Context) {}
func (stubDomain) Routes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"POST /api/v1/config/quota": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		},
	}
}

func TestHandlerAuth(t *testing.T) {
	a := New(&config.Config{}, stubDomain{})

	hUnset := a.handler(internalauth.NewVerifier("ops-agent", nil, false))
	rec := httptest.NewRecorder()
	hUnset.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/quota", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unset: got %d, want 503", rec.Code)
	}

	h := a.handler(internalauth.NewVerifier("ops-agent", []string{"ops-tok"}, false))

	recHealth := httptest.NewRecorder()
	h.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("/health: got %d, want 200", recHealth.Code)
	}

	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodPost, "/api/v1/config/quota", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth: got %d, want 401", recUnauth.Code)
	}

	reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/config/quota", nil)
	reqOK.Header.Set("Authorization", "Bearer ops-tok")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("authed: got %d, want 200", recOK.Code)
	}
}
