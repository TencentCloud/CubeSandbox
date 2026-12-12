// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package internalauth

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVerifierTokenMatchAndRotation(t *testing.T) {
	t.Setenv(EnvNodeToken, ",  , new-secret , old-secret,")
	t.Setenv(EnvAuthMode, "enforce")

	if got := TokenFromEnv(EnvNodeToken); got != "new-secret" {
		t.Fatalf("TokenFromEnv = %q, want new-secret", got)
	}

	v := FromEnv(EnvNodeToken)
	for _, hdr := range []string{"Bearer new-secret", "bearer old-secret", "BEARER  new-secret "} {
		if got := v.VerifyHeader(hdr); got != StatusOK {
			t.Fatalf("header %q: got %v, want StatusOK", hdr, got)
		}
	}
	for _, hdr := range []string{"", "Basic abc", "Bearer ", "Bearer wrong"} {
		if got := v.VerifyHeader(hdr); got != StatusUnauthorized {
			t.Fatalf("header %q: got %v, want StatusUnauthorized", hdr, got)
		}
	}
}

func TestVerifierDefaultWarnMode(t *testing.T) {
	t.Setenv(EnvAuthMode, "")
	t.Setenv(EnvNodeToken, "")

	if got := FromEnv(EnvNodeToken).VerifyHeader(""); got != StatusOK {
		t.Fatalf("default warn mode with unset token: got %v, want StatusOK", got)
	}

	t.Setenv(EnvNodeToken, "secret")
	if got := FromEnv(EnvNodeToken).VerifyHeader("Bearer wrong"); got != StatusOK {
		t.Fatalf("default warn mode with wrong token: got %v, want StatusOK", got)
	}
}

func TestWarnModeRepeatsAtMostOncePerMinute(t *testing.T) {
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)

	for _, tokens := range [][]string{nil, {"configured"}} {
		logs.Reset()
		v := NewVerifier("test", tokens, true)
		v.VerifyHeader("")
		v.VerifyHeader("")
		if strings.Count(logs.String(), "internalauth:") != 1 {
			t.Fatalf("expected one warning for consecutive requests: %s", &logs)
		}
		v.lastWarning = v.lastWarning.Add(-time.Minute)
		v.VerifyHeader("")
		if strings.Count(logs.String(), "internalauth:") != 2 {
			t.Fatalf("expected another warning after a minute: %s", &logs)
		}
	}
}

func TestWarnRequestContext(t *testing.T) {
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	req := httptest.NewRequest(http.MethodGet, "/cube/test?token=private-query", nil)
	req.RemoteAddr = "192.0.2.1:9912"
	SetBearer(req, "private-header")
	for _, tokens := range [][]string{nil, {"other"}} {
		logs.Reset()
		if got := NewVerifier("role", tokens, true).VerifyRequest(req); got != StatusOK {
			t.Fatalf("warn rejected request: %v", got)
		}
		got := logs.String()
		if !strings.Contains(got, `method="GET" path="/cube/test" peer="192.0.2.1"`) || strings.Contains(got, "private-") {
			t.Fatalf("unexpected warning: %s", got)
		}
	}
}

func TestVerifierUnsetToken(t *testing.T) {
	t.Setenv(EnvNodeToken, " , ,")

	if got := TokenFromEnv(EnvNodeToken); got != "" {
		t.Fatalf("expected no primary token, got %q", got)
	}
	for _, tc := range []struct {
		mode string
		want Status
	}{
		{"warn", StatusOK},
		{"enforce", StatusNotConfigured},
		{"unknown", StatusNotConfigured},
	} {
		t.Setenv(EnvAuthMode, tc.mode)
		v := FromEnv(EnvNodeToken)
		for _, header := range []string{"", "Bearer anything"} {
			if got := v.VerifyHeader(header); got != tc.want {
				t.Errorf("mode %q, header %q: got %v, want %v", tc.mode, header, got, tc.want)
			}
		}
	}
}

func TestHTTPMiddleware(t *testing.T) {
	v := NewVerifier("ops-agent", []string{"tok-1"}, false)
	handler := HTTPMiddleware(v, "/health")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/health", "", http.StatusNoContent},
		{"/api/v1/config/quota", "", http.StatusUnauthorized},
		{"/api/v1/config/quota", "tok-1", http.StatusNoContent},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		SetBearer(req, tc.token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

func TestFromEnvsAndStartupLog(t *testing.T) {
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)

	t.Setenv(EnvAuthMode, "enforce")
	t.Setenv(EnvNodeToken, "node-secret")
	t.Setenv(EnvControlPlaneToken, "cp-secret")

	v := FromEnvs(EnvNodeToken, EnvControlPlaneToken)
	startup := logs.String()
	if !strings.Contains(startup, "[CUBE_NODE_TOKEN|CUBE_CONTROL_PLANE_TOKEN] initialized mode=enforce configured=true") {
		t.Fatalf("unexpected startup log: %s", startup)
	}
	if strings.Contains(startup, "node-secret") || strings.Contains(startup, "cp-secret") {
		t.Fatalf("startup log leaked token value: %s", startup)
	}
	for _, hdr := range []string{"Bearer node-secret", "Bearer cp-secret"} {
		if got := v.VerifyHeader(hdr); got != StatusOK {
			t.Fatalf("header %q: got %v, want StatusOK", hdr, got)
		}
	}
	if got := v.VerifyHeader("Bearer wrong"); got != StatusUnauthorized {
		t.Fatalf("wrong token: got %v, want StatusUnauthorized", got)
	}
}
