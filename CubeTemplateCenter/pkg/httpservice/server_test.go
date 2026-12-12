// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package httpservice

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

const minimalTestConfig = `common:
  http_port: 8090
  default_headless_service_nodes_num: 1

log:
  module: "templatecenter-test"
  path: "/tmp"
  file_size: 10
  file_num: 2
  level: "error"

scheduler:
  priority_select_num: 1
`

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	if os.Getenv("CUBE_MASTER_CONFIG_PATH") == "" {
		f, err := os.CreateTemp("", "tc-httpservice-test-*.yaml")
		if err != nil {
			panic(fmt.Sprintf("create test config: %v", err))
		}
		defer os.Remove(f.Name())
		if _, err := f.WriteString(minimalTestConfig); err != nil {
			_ = f.Close()
			panic(fmt.Sprintf("write test config: %v", err))
		}
		if err := f.Close(); err != nil {
			panic(fmt.Sprintf("close test config: %v", err))
		}
		if err := os.Setenv("CUBE_MASTER_CONFIG_PATH", f.Name()); err != nil {
			panic(fmt.Sprintf("set config path: %v", err))
		}
	}
	if _, err := config.Init(); err != nil {
		panic(fmt.Sprintf("init test config: %v", err))
	}
	return m.Run()
}

func TestCubeRoutesControlPlaneAuth(t *testing.T) {
	t.Setenv(internalauth.EnvControlPlaneToken, "cp-secret")
	t.Setenv(internalauth.EnvNodeToken, "node-secret")
	t.Setenv(internalauth.EnvAuthMode, "enforce")

	s := &internalHttp{engine: newEngine()}
	s.registerRoutes()

	do := func(method, target, token string) int {
		req := httptest.NewRequest(method, target, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		return w.Code
	}

	// Protected /cube/* endpoints reject missing or wrong bearer tokens.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/cube/template/compat"},
		{http.MethodPost, "/cube/template/compat"},
		{http.MethodGet, "/cube/rootfs-artifact?artifact_id=rfs-1"},
		{http.MethodGet, "/cube/template/artifact/download"},
		{http.MethodGet, "/cube/template/artifact/download?token=%20"},
	} {
		if got := do(tc.method, tc.path, ""); got != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: got %d, want 401", tc.method, tc.path, got)
		}
		if got := do(tc.method, tc.path, "wrong"); got != http.StatusUnauthorized {
			t.Fatalf("%s %s with wrong token: got %d, want 401", tc.method, tc.path, got)
		}
	}

	// Valid control-plane bearer token passes auth middleware into handler.
	if got := do(http.MethodPost, "/cube/template/compat", "cp-secret"); got == http.StatusUnauthorized {
		t.Fatalf("POST /cube/template/compat with valid token unexpectedly returned 401")
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, token := range []string{"", "cp-secret"} {
			if got := do(method, "/cube/ca/cube-root-ca.key", token); got != http.StatusUnauthorized {
				t.Fatalf("%s CA without node token: got %d, want 401", method, got)
			}
		}
		if got := do(method, "/cube/ca/unknown", "node-secret"); got != http.StatusOK {
			t.Fatalf("%s CA with node token: got %d, want handler response", method, got)
		}
	}

	// Health, metrics and signed artifact downloads bypass bearer auth.
	for _, path := range []string{
		"/health",
		"/metrics",
		"/cube/template/artifact/download?artifact_id=rfs-1&token=sig",
	} {
		if got := do(http.MethodGet, path, ""); got == http.StatusUnauthorized {
			t.Fatalf("GET %s should bypass bearer auth, got 401", path)
		}
	}
}
