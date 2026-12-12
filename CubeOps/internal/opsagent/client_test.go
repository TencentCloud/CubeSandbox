// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package opsagent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

func TestPushQuotaSendsBearerToken(t *testing.T) {
	t.Setenv(internalauth.EnvNodeToken, "agent-tok-1,agent-tok-old")

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(model.OpsAgentPushResponse{Applied: true})
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)

	applied, err := New(port, 2*time.Second).PushQuota(context.Background(), host, model.OpsAgentPushRequest{})
	if err != nil {
		t.Fatalf("PushQuota error: %v", err)
	}
	if !applied {
		t.Fatal("expected applied=true")
	}
	if gotAuth != "Bearer agent-tok-1" {
		t.Fatalf("Authorization = %q, want Bearer agent-tok-1", gotAuth)
	}
}
