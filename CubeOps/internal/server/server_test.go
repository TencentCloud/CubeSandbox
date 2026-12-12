// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement"
	nmhandler "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/handler"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

// uuidV4Pattern matches the canonical UUID layout from uuid.NewString().
// Shape-only: sufficient to tell "fresh UUID" from "the rejected input".
var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// newTestEngine builds a minimal engine running only requestLogger, enough
// to exercise request-id / caller / probe-skip-stat logic without a full
// server. The handler records the middleware-derived caller into *seenCaller.
func newTestEngine(t *testing.T) (*gin.Engine, *string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(requestLogger())

	seenCaller := ""
	r.GET("/*any", func(c *gin.Context) {
		if rt := cubelog.GetTraceInfo(c.Request.Context()); rt != nil {
			seenCaller = rt.Caller
		}
	})
	return r, &seenCaller
}

// captureTrace redirects cubelog's stat writer to a buffer for the test.
// Cleanup restores nil (the pre-test default) and disables LogMetric so
// later tests do not leak trace lines to stderr.
type traceCapture struct {
	buf *bytes.Buffer
}

func captureTrace(t *testing.T) *traceCapture {
	t.Helper()
	var buf bytes.Buffer
	cubelog.SetTraceOutput(&buf)
	cubelog.EnableLogMetric()
	tc := &traceCapture{buf: &buf}
	t.Cleanup(func() {
		cubelog.SetTraceOutput(io.Discard)
		cubelog.DisableLogMetric()
		cubelog.SetTraceOutput(nil)
	})
	return tc
}

// captureOutput redirects the business log writer to a buffer for the test.
type outputCapture struct {
	buf *bytes.Buffer
}

func captureOutput(t *testing.T) *outputCapture {
	t.Helper()
	var buf bytes.Buffer
	cubelog.SetOutput(&buf)
	oc := &outputCapture{buf: &buf}
	t.Cleanup(func() { cubelog.SetOutput(nil) })
	return oc
}

// TestRequestLogger_RejectsInvalidXRequestID: a bad X-RequestID falls back
// to a fresh UUID and is echoed in the response header.
func TestRequestLogger_RejectsInvalidXRequestID(t *testing.T) {
	cases := []struct {
		name   string
		header string
	}{
		{"path traversal", "../../../etc/passwd"},
		{"contains space", "rid with space"},
		{"contains slash", "rid/abc"},
		{"too long", strings.Repeat("a", 129)},
		{"empty after trim", "   "},
		{"non-ascii", "rid-中文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newTestEngine(t)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/anything", nil)
			req.Header.Set("X-RequestID", tc.header)

			r.ServeHTTP(w, req)

			got := w.Header().Get("X-RequestID")
			if !uuidV4Pattern.MatchString(got) {
				t.Errorf("X-RequestID = %q, want a fresh UUID (header was %q)", got, tc.header)
			}
			if tc.header != "" && strings.Contains(got, tc.header) {
				t.Errorf("X-RequestID %q leaks the rejected input %q", got, tc.header)
			}
		})
	}
}

// TestRequestLogger_EchoesValidXRequestID: a valid X-RequestID is preserved
// verbatim and echoed in the response header.
func TestRequestLogger_EchoesValidXRequestID(t *testing.T) {
	const rid = "rid-abc.123_DEF"
	r, _ := newTestEngine(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("X-RequestID", rid)

	r.ServeHTTP(w, req)

	if got := w.Header().Get("X-RequestID"); got != rid {
		t.Errorf("X-RequestID = %q, want %q", got, rid)
	}
}

// TestRequestLogger_AcceptsAlternateHeaderName: X-Request-ID (hyphenated)
// is also honoured.
func TestRequestLogger_AcceptsAlternateHeaderName(t *testing.T) {
	const rid = "rid-from-alt-header"
	r, _ := newTestEngine(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("X-Request-ID", rid)

	r.ServeHTTP(w, req)

	if got := w.Header().Get("X-RequestID"); got != rid {
		t.Errorf("X-RequestID = %q, want %q", got, rid)
	}
}

// TestRequestLogger_HealthProbeSkipsStat: /health must not emit a Trace()
// line, otherwise liveness probes flood the stat log.
func TestRequestLogger_HealthProbeSkipsStat(t *testing.T) {
	tc := captureTrace(t)

	r, seenCaller := newTestEngine(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)

	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if *seenCaller != "probe" {
		t.Errorf("caller = %q, want \"probe\"", *seenCaller)
	}
	if tc.buf.Len() != 0 {
		t.Errorf("stat writer captured %d bytes for /health; probe must skip Trace():\n%s",
			tc.buf.Len(), tc.buf.String())
	}
}

// TestRequestLogger_NonProbeEmitsStat: non-probe requests must emit
// Trace(), otherwise the probe-skip branch could silently widen.
func TestRequestLogger_NonProbeEmitsStat(t *testing.T) {
	tc := captureTrace(t)

	r, seenCaller := newTestEngine(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/anything", nil)
	req.Header.Set("X-Caller", "webui")

	r.ServeHTTP(w, req)

	if *seenCaller != "webui" {
		t.Errorf("caller = %q, want \"webui\"", *seenCaller)
	}
	if tc.buf.Len() == 0 {
		t.Errorf("stat writer captured 0 bytes; non-probe must emit Trace()")
	}
}

// TestRequestLogger_RejectsInvalidCaller: a bad X-Caller falls back to the
// "cubeops-client" sentinel.
func TestRequestLogger_RejectsInvalidCaller(t *testing.T) {
	cases := []string{
		"caller with space",
		"caller/with/slash",
		strings.Repeat("c", 129),
		"caller-中文",
	}
	for _, bad := range cases {
		t.Run(bad, func(t *testing.T) {
			r, seenCaller := newTestEngine(t)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/anything", nil)
			req.Header.Set("X-Caller", bad)

			r.ServeHTTP(w, req)

			if *seenCaller != "cubeops-client" {
				t.Errorf("caller = %q, want \"cubeops-client\" (input was %q)", *seenCaller, bad)
			}
		})
	}
}

// TestRequestLogger_MissingCallerFallsBackToDefault: absent X-Caller uses
// the sentinel, not the empty string.
func TestRequestLogger_MissingCallerFallsBackToDefault(t *testing.T) {
	r, seenCaller := newTestEngine(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)

	r.ServeHTTP(w, req)

	if *seenCaller != "cubeops-client" {
		t.Errorf("caller = %q, want \"cubeops-client\"", *seenCaller)
	}
}

// TestCubeopsRecovery_PanicBecomes500: a handler panic is caught, returns
// 500, and the recovery log line lands in cubelog with the inbound
// RequestID attached.
func TestCubeopsRecovery_PanicBecomes500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(requestLogger())
	r.Use(cubeopsRecovery())
	r.GET("/boom", func(c *gin.Context) { panic("simulated handler panic") })

	oc := captureOutput(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	req.Header.Set("X-RequestID", "rid-recovery-1")

	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
	if !strings.Contains(oc.buf.String(), "panic recovered") {
		t.Errorf("expected cubelog to record \"panic recovered\"; got:\n%s", oc.buf.String())
	}
	if !strings.Contains(oc.buf.String(), "rid-recovery-1") {
		t.Errorf("panic log missing the inbound RequestID; got:\n%s", oc.buf.String())
	}
}

// TestCubeopsRecovery_NoDoubleWriteWhenHandlerAlreadyWrote: if the handler
// already wrote part of the body, recovery must not overwrite the status.
func TestCubeopsRecovery_NoDoubleWriteWhenHandlerAlreadyWrote(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(requestLogger())
	r.Use(cubeopsRecovery())
	r.GET("/partial", func(c *gin.Context) {
		c.Status(http.StatusOK)
		_, _ = c.Writer.Write([]byte("partial body"))
		panic("panic after partial write")
	})

	oc := captureOutput(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/partial", nil)

	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (handler already wrote)", w.Code)
	}
	if !strings.Contains(oc.buf.String(), "panic recovered") {
		t.Errorf("expected cubelog to record \"panic recovered\"; got:\n%s", oc.buf.String())
	}
}

// TestDispositionRoutesRegistered: the node failure workflow exposes four
// actions on both the internal and authenticated API.
func TestDispositionRoutesRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}

	nodeSvc, err := nodemanagement.New(context.Background(), nil, nodemanagement.DefaultDeclaredVersionInfo())
	if err != nil {
		t.Fatalf("node service: %v", err)
	}
	s := &Server{cfg: cfg, store: &store.Store{}, nodeSvc: nodeSvc}

	routes := make(map[string]bool)
	for _, route := range s.buildRouter().Routes() {
		routes[route.Method+" "+route.Path] = true
	}
	for _, prefix := range []string{"/internal/v1", "/api/v1"} {
		for _, suffix := range []string{"down", "recovery", "sandboxes/destroy", "evacuations"} {
			want := "POST " + prefix + "/nodes/:nodeID/" + suffix
			if !routes[want] {
				t.Fatalf("route %q not registered; got %v", want, routes)
			}
		}
	}
}

type registrationService struct{ nmhandler.NodeService }

func (registrationService) GetNode(_ context.Context, nodeID string) (*model.NodeSnapshot, error) {
	return &model.NodeSnapshot{NodeID: nodeID, HostIP: "10.0.0.10"}, nil
}

func TestNodeDetailAcceptsBothRoles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"warn", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(internalauth.EnvAuthMode, mode)
			t.Setenv(internalauth.EnvNodeToken, "new,old")
			t.Setenv(internalauth.EnvControlPlaneToken, "cp")
			r := gin.New()
			auth := internalAuthMiddleware(internalauth.FromEnvs(internalauth.EnvNodeToken, internalauth.EnvControlPlaneToken))
			nmhandler.NewInternalHandler(registrationService{}).RegisterNodeReadable(r.Group("/internal/v1", auth))
			for _, query := range []string{"", "?score_only=true"} {
				get := func(token string) string {
					t.Helper()
					req := httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/n1"+query, nil)
					internalauth.SetBearer(req, token)
					w := httptest.NewRecorder()
					r.ServeHTTP(w, req)
					if w.Code != http.StatusOK {
						t.Fatalf("status = %d, body = %s", w.Code, w.Body)
					}
					return w.Body.String()
				}
				want := get("cp")
				if !strings.Contains(want, `"InstanceID":"n1"`) || strings.Contains(want, `"IP":"10.0.0.10"`) != (query == "") {
					t.Fatalf("unexpected node view for %q: %s", query, want)
				}
				for _, token := range []string{"new", "old"} {
					if got := get(token); got != want {
						t.Fatalf("node report view for %q = %s, want %s", query, got, want)
					}
				}
			}
		})
	}
}

func TestDualReadWarnLogAttribution(t *testing.T) {
	gin.SetMode(gin.TestMode)
	captureOutput(t)
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })

	t.Setenv(internalauth.EnvAuthMode, "warn")
	t.Setenv(internalauth.EnvNodeToken, "nr-tok")
	t.Setenv(internalauth.EnvControlPlaneToken, "cp-tok")

	nodeSvc, err := nodemanagement.New(context.Background(), nil, nodemanagement.DefaultDeclaredVersionInfo())
	if err != nil {
		t.Fatalf("node service: %v", err)
	}
	r := (&Server{cfg: &config.Config{}, store: &store.Store{}, nodeSvc: nodeSvc}).buildRouter()
	logs.Reset()

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/n1", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	got := logs.String()
	if !strings.Contains(got, "[CUBE_NODE_TOKEN|CUBE_CONTROL_PLANE_TOKEN]") {
		t.Fatalf("warn log should attribute both roles, got: %s", got)
	}
}

func TestInternalRoutesAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	captureOutput(t)
	t.Setenv(internalauth.EnvControlPlaneToken, "cp-tok")
	t.Setenv(internalauth.EnvNodeToken, "nr-tok")
	t.Setenv(internalauth.EnvAuthMode, "enforce")

	nodeSvc, err := nodemanagement.New(context.Background(), nil, nodemanagement.DefaultDeclaredVersionInfo())
	if err != nil {
		t.Fatalf("node service: %v", err)
	}
	r := (&Server{cfg: &config.Config{}, store: &store.Store{}, nodeSvc: nodeSvc}).buildRouter()

	cases := []struct {
		name   string
		method string
		path   string
		token  string
		status int
	}{
		{"cp route missing token", http.MethodGet, "/internal/v1/nodes", "", http.StatusUnauthorized},
		{"cp route wrong role token", http.MethodGet, "/internal/v1/nodes", "nr-tok", http.StatusUnauthorized},
		{"node detail missing token", http.MethodGet, "/internal/v1/nodes/n1", "", http.StatusUnauthorized},
		{"node detail wrong token", http.MethodGet, "/internal/v1/nodes/n1", "wrong", http.StatusUnauthorized},
		{"node report cannot delete", http.MethodDelete, "/internal/v1/nodes/n1", "nr-tok", http.StatusUnauthorized},
		{"node report cannot read management quota", http.MethodGet, "/internal/v1/nodes/n1/config/quota", "nr-tok", http.StatusUnauthorized},
		{"global egress get missing token", http.MethodGet, "/internal/v1/cluster/network/global-egress-policy", "", http.StatusUnauthorized},
		{"global egress get node token reaches handler", http.MethodGet, "/internal/v1/cluster/network/global-egress-policy", "nr-tok", http.StatusInternalServerError},
		{"global egress put node token rejected", http.MethodPut, "/internal/v1/cluster/network/global-egress-policy", "nr-tok", http.StatusUnauthorized},
		{"global egress put cp token reaches handler", http.MethodPut, "/internal/v1/cluster/network/global-egress-policy", "cp-tok", http.StatusBadRequest},
		{"cp route valid token reaches handler", http.MethodPut, "/internal/v1/nodes/n1/labels", "cp-tok", http.StatusBadRequest},
		{"node-agent wrong role token", http.MethodGet, "/internal/v1/node-agent/readyz", "cp-tok", http.StatusUnauthorized},
		{"node-agent valid token", http.MethodGet, "/internal/v1/node-agent/readyz", "nr-tok", http.StatusOK},
		{"warehouse blob unauthorized", http.MethodGet, "/internal/warehouse/blob", "", http.StatusUnauthorized},
		{"warehouse object bypasses bearer", http.MethodGet, "/internal/warehouse/object", "", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("%s %s: got %d, want %d (body=%s)", tc.method, tc.path, w.Code, tc.status, w.Body.String())
			}
		})
	}
}
