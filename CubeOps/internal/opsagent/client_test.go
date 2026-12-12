// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package opsagent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

func TestPushQuotaAppliesResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"applied":true}`))
	}))
	defer srv.Close()

	// Reuse the server's port so the fixed hostIP:port URL hits it.
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	c := New(0, time.Second)
	c.port, _ = strconv.Atoi(portStr)

	req := model.OpsAgentPushRequest{Spec: &model.QuotaSpec{MCpuLimit: 1}}
	applied, err := c.PushQuota(context.Background(), "127.0.0.1", req)
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !applied {
		t.Fatal("applied = false, want true")
	}
}

func TestPushGlobalEgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/config/global-egress" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"applied":true}`))
	}))
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	c := New(0, time.Second)
	c.port, _ = strconv.Atoi(portStr)

	applied, err := c.PushGlobalEgress(context.Background(), "127.0.0.1", model.OpsAgentGlobalEgressPushRequest{
		RequestID: "req-1",
		Revision:  2,
		Spec:      &model.GlobalEgressSpec{DenyOut: []string{"10.0.0.0/8"}},
	})
	if err != nil || !applied {
		t.Fatalf("PushGlobalEgress = (%v, %v), want (true, nil)", applied, err)
	}
}
