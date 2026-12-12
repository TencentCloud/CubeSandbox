// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/cube"
	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

// Tests executing GinRequestMiddleware must initialize config first.
func newTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	s := &internalHttp{engine: newEngine()}
	s.registerRoutes()
	return s.engine
}

func TestCADownloadAuth(t *testing.T) {
	t.Setenv("CUBE_MASTER_CONFIG_PATH", "../../conf.yaml")
	if _, err := config.Init(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(internalauth.EnvNodeToken, "node")
	t.Setenv(internalauth.EnvControlPlaneToken, "control")
	t.Setenv(internalauth.EnvAuthMode, "enforce")
	s := newTestEngine(t)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, tc := range []struct {
			file, token string
			want        int
		}{
			{"cube-root-ca.key", "", http.StatusUnauthorized},
			{"cube-root-ca.crt", "control", http.StatusUnauthorized},
			// An unknown file reaches the handler's business error without disk access.
			{"unknown", "node", http.StatusOK},
		} {
			req := httptest.NewRequest(method, "/cube/ca/"+tc.file, nil)
			internalauth.SetBearer(req, tc.token)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			assert.Equal(t, tc.want, w.Code, "%s %s", method, tc.file)
		}
	}

	t.Setenv(internalauth.EnvNodeToken, "")
	for _, tc := range []struct {
		mode string
		want int
	}{
		{"enforce", http.StatusServiceUnavailable},
		{"warn", http.StatusOK},
	} {
		t.Setenv(internalauth.EnvAuthMode, tc.mode)
		w := httptest.NewRecorder()
		newTestEngine(t).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/cube/ca/unknown", nil))
		assert.Equal(t, tc.want, w.Code, tc.mode)
	}
}

// TestNotFoundReturnsBare404 — unmatched paths must return plain HTTP 404 like
// gorilla/mux (http.NotFoundHandler → "404 page not found"), NOT the business
// JSON-200 envelope.
func TestNotFoundReturnsBare404(t *testing.T) {
	engine := newTestEngine(t)
	req := httptest.NewRequest(http.MethodGet, "/definitely/not/a/route", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "404 page not found")
}

// TestMethodNotAllowedReturnsBare405 — a registered path hit with an
// unregistered method must return HTTP 405 (empty body), matching mux, not the
// JSON-200 MasterParamsError envelope. /cube/sandbox is POST/DELETE only.
func TestMethodNotAllowedReturnsBare405(t *testing.T) {
	engine := newTestEngine(t)
	req := httptest.NewRequest(http.MethodGet, "/cube/sandbox", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	assert.Empty(t, w.Body.String(), "405 must have an empty body")
}

// TestMethodNotAllowedSetsAllowHeader documents an intentional, beneficial
// difference from gorilla/mux: gin's 405 includes an RFC 7231 "Allow" header
// listing the methods supported at the path; mux's default 405 did not set it.
// We keep gin's behavior (standards-compliant, helps clients) — this test locks
// it in as a known/accepted parity delta. /cube/sandbox is registered POST+DELETE.
func TestMethodNotAllowedSetsAllowHeader(t *testing.T) {
	engine := newTestEngine(t)
	req := httptest.NewRequest(http.MethodGet, "/cube/sandbox", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	allow := w.Header().Get("Allow")
	assert.NotEmpty(t, allow, "gin sets an Allow header on 405 (RFC 7231; mux did not — intentional)")
	assert.Contains(t, allow, http.MethodPost)
	assert.Contains(t, allow, http.MethodDelete)
}

// TestStaticPrioritySnapshotStorageRoute — the static /cube/snapshot/storage
// route is registered separately from /cube/snapshot/:snapshot_id so gin's
// radix tree resolves the static path (not the param).
func TestStaticPrioritySnapshotStorageRoute(t *testing.T) {
	engine := newTestEngine(t)
	hasStorage, hasParam := false, false
	for _, route := range engine.Routes() {
		if route.Method == http.MethodGet {
			switch route.Path {
			case "/cube/snapshot/storage":
				hasStorage = true
			case "/cube/snapshot/:snapshot_id":
				hasParam = true
			}
		}
	}
	assert.True(t, hasStorage, "static /cube/snapshot/storage must be registered")
	assert.True(t, hasParam, "param /cube/snapshot/:snapshot_id must be registered")
}

// TestQueryAndWsAreMethodAgnostic — /internal/query and /internal/ws must remain
// registered for any method (g.Any), matching the previous mux HandleFunc
// without .Methods(...).
func TestQueryAndWsAreMethodAgnostic(t *testing.T) {
	engine := newTestEngine(t)
	want := map[string]bool{"/internal/query": false, "/internal/ws": false}
	for _, route := range engine.Routes() {
		if _, ok := want[route.Path]; ok && route.Method == http.MethodGet {
			want[route.Path] = true
		}
	}
	for p, got := range want {
		assert.True(t, got, "%s should be reachable via GET (method-agnostic Any)", p)
	}
}

// TestMiddlewareSkippedOnNotFoundAndMethodMismatch proves the routing structure:
// the request middleware (which contains checkAuth) runs on matched business
// routes but is NOT invoked for unmatched-path (404) or method-mismatch (405)
// responses — preserving mux behavior where router middleware is skipped on
// MatchErr != nil. A sentinel middleware stands in for GinRequestMiddleware.
func TestMiddlewareSkippedOnNotFoundAndMethodMismatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.HandleMethodNotAllowed = true
	r.NoRoute(func(c *gin.Context) { http.NotFound(c.Writer, c.Request) })
	r.NoMethod(func(c *gin.Context) { c.AbortWithStatus(http.StatusMethodNotAllowed) })

	root := r.Group("")
	const mwHeader = "X-Mw-Ran"
	root.Use(func(c *gin.Context) { c.Header(mwHeader, "1"); c.Next() })
	root.POST("/cube/sandbox", func(c *gin.Context) { c.Status(http.StatusOK) })

	do := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}

	// Matched route: middleware runs.
	w := do(http.MethodPost, "/cube/sandbox")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "1", w.Header().Get(mwHeader), "middleware must run on matched routes")

	// 404: middleware must NOT run.
	w = do(http.MethodGet, "/no-such-path")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Empty(t, w.Header().Get(mwHeader), "middleware must not run on unmatched paths (no auth on 404)")

	// 405: middleware must NOT run.
	w = do(http.MethodGet, "/cube/sandbox")
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	assert.Empty(t, w.Header().Get(mwHeader), "middleware must not run on method-mismatch (no auth on 405)")
}

func TestInternalAndAPIAuth(t *testing.T) {
	t.Setenv(internalauth.EnvNodeToken, "nr-secret")
	t.Setenv(internalauth.EnvControlPlaneToken, "cp-secret")
	t.Setenv(internalauth.EnvAuthMode, "enforce")

	engine := newTestEngine(t)

	do := func(method, path, token string) int {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w.Code
	}

	// Node routes require CUBE_NODE_TOKEN.
	assert.Equal(t, http.StatusUnauthorized, do(http.MethodPost, "/internal/v1/sandbox-status:batch", ""))
	for _, route := range []string{"sandbox-status:batch", "sandbox-ownership/batch", "idle/policies", "idle/candidates"} {
		assert.Equal(t, http.StatusUnauthorized, do(http.MethodPost, "/internal/v1/"+route, "cp-secret"), route)
	}
	assert.Equal(t, http.StatusBadRequest, do(http.MethodPost, "/internal/v1/sandbox-status:batch", "nr-secret"))

	// Control-plane internal routes reject node token.
	for _, route := range []string{"idle/wake", "nodes/n1/evacuate", "nodes/n1/sandboxes/destroy"} {
		assert.Equal(t, http.StatusUnauthorized, do(http.MethodPost, "/internal/v1/"+route, "nr-secret"), route)
	}

	// Only signed artifact downloads bypass bearer auth.
	assert.False(t, cube.IsDownloadRoute(httptest.NewRequest(http.MethodGet, "/cube/ca/root.crt", nil)))
	assert.False(t, cube.IsDownloadRoute(httptest.NewRequest(http.MethodGet, "/cube/ca/../sandbox", nil)))
	assert.True(t, cube.IsDownloadRoute(httptest.NewRequest(http.MethodGet, "/cube/template/artifact/download?token=sig", nil)))
	assert.False(t, cube.IsDownloadRoute(httptest.NewRequest(http.MethodGet, "/cube/template/artifact/download", nil)))
	assert.False(t, cube.IsDownloadRoute(httptest.NewRequest(http.MethodGet, "/cube/template/artifact/download?token=%20", nil)))
	assert.False(t, cube.IsDownloadRoute(httptest.NewRequest(http.MethodPost, "/cube/sandbox", nil)))

	// /notify/health bypasses bearer auth, while /notify/host requires it.
	assert.True(t, isNotifyHealthRoute(httptest.NewRequest(http.MethodGet, "/notify/health", nil)))
	assert.False(t, isNotifyHealthRoute(httptest.NewRequest(http.MethodPost, "/notify/host", nil)))
}
