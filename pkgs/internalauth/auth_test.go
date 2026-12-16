// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package internalauth

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestFileHotReloadModeAndTokens(t *testing.T) {
	origInterval := reloadInterval
	reloadInterval = 0
	t.Cleanup(func() { reloadInterval = origInterval })

	dir := t.TempDir()
	modeFile := dir + "/mode"
	tokenFile := dir + "/token"
	if err := os.WriteFile(modeFile, []byte("warn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("old-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAuthMode+"_FILE", modeFile)
	t.Setenv(EnvNodeToken+"_FILE", tokenFile)

	v := FromEnv(EnvNodeToken)
	if got := TokenFromEnv(EnvNodeToken); got != "old-tok" {
		t.Fatalf("initial TokenFromEnv = %q, want old-tok", got)
	}
	if got := v.VerifyHeader("Bearer wrong"); got != StatusOK {
		t.Fatalf("warn mode should allow wrong token, got %v", got)
	}

	// Hot-switch mode to enforce and rotate token without recreating Verifier.
	if err := os.WriteFile(modeFile, []byte("enforce\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("new-tok,old-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TokenFromEnv(EnvNodeToken); got != "new-tok" {
		t.Fatalf("reloaded TokenFromEnv = %q, want new-tok", got)
	}
	if got := v.VerifyHeader("Bearer wrong"); got != StatusUnauthorized {
		t.Fatalf("enforce mode should reject wrong token, got %v", got)
	}
	for _, hdr := range []string{"Bearer new-tok", "Bearer old-tok"} {
		if got := v.VerifyHeader(hdr); got != StatusOK {
			t.Fatalf("rotated header %q: got %v, want StatusOK", hdr, got)
		}
	}

	// DynamicBearerCredentials reflects rotated file token per RPC.
	creds := DynamicBearerCredentials(EnvNodeToken)
	md, err := creds.GetRequestMetadata(context.Background())
	if err != nil || md["authorization"] != "Bearer new-tok" {
		t.Fatalf("DynamicBearerCredentials = %v, %v, want Bearer new-tok", md, err)
	}

	// Removing the file keeps last-known enforce config (no fail-open flap).
	if err := os.Remove(modeFile); err != nil {
		t.Fatal(err)
	}
	if got := v.VerifyHeader("Bearer wrong"); got != StatusUnauthorized {
		t.Fatalf("missing mode file after read should stay enforce, got %v", got)
	}

	// Missing file is negative-cached and falls back to env until reloadInterval elapses.
	reloadInterval = time.Minute
	missing := dir + "/absent"
	t.Setenv(EnvControlPlaneToken+"_FILE", missing)
	t.Setenv(EnvControlPlaneToken, "env-fallback")
	if got := TokenFromEnv(EnvControlPlaneToken); got != "env-fallback" {
		t.Fatalf("missing file fallback = %q, want env-fallback", got)
	}
	if err := os.WriteFile(missing, []byte("created-later\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TokenFromEnv(EnvControlPlaneToken); got != "env-fallback" {
		t.Fatalf("negative cache should hold within interval, got %q", got)
	}
	reloadInterval = 0
	if got := TokenFromEnv(EnvControlPlaneToken); got != "created-later" {
		t.Fatalf("expired negative cache should load new file, got %q", got)
	}
}
