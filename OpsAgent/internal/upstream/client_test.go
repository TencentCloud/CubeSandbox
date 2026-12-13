// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPullSpecDecodes(t *testing.T) {
	body := `{"node_id":"n1","managed":true,"revision":3,` +
		`"spec":{"mcpu_limit":64000,"mem_limit":"64Gi","paused_resource_release_ratio":0.5},` +
		`"physical":{"cpu_total":16,"mem_mb_total":39799},"only_paused_ratio":false}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/ops-agent/n1/config/quota" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	resp, err := New(srv.URL).PullSpec(context.Background(), "n1")
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !resp.Managed || resp.Revision != 3 || resp.Spec == nil || resp.Spec.MCpuLimit != 64000 {
		t.Fatalf("spec: %+v", resp.Spec)
	}
	// Physical must decode (json tags, not the struct field names).
	if resp.Physical.CpuTotal != 16 || resp.Physical.MemMBTotal != 39799 {
		t.Fatalf("physical: %+v", resp.Physical)
	}
}

func TestPullSpecNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	_, err := New(srv.URL).PullSpec(context.Background(), "n1")
	if err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("want not-registered error, got %v", err)
	}
}

func TestPullSpecNonOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := New(srv.URL).PullSpec(context.Background(), "n1")
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("want status error, got %v", err)
	}
}

func TestPullSpecBadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{not json"))
	}))
	defer srv.Close()

	_, err := New(srv.URL).PullSpec(context.Background(), "n1")
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("want decode error, got %v", err)
	}
}

func TestPullGlobalEgressPolicy(t *testing.T) {
	body := `{"revision":4,"spec":{"enabled":true,"deny_out":["10.0.0.0/8"],"allow_out":["10.96.0.10:53:udp"],"auto_allow_default_dns":true,"auto_deny_node_local":true},"updated_by":"admin"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/cluster/network/global-egress-policy" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	pf, err := New(srv.URL).PullGlobalEgressPolicy(context.Background())
	if err != nil {
		t.Fatalf("PullGlobalEgressPolicy: %v", err)
	}
	if pf.Revision != 4 || !pf.Spec.Enabled || len(pf.Spec.DenyOut) != 1 {
		t.Fatalf("unexpected response: %+v", pf)
	}

	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "err", http.StatusInternalServerError) }))
	defer srv500.Close()
	if _, err := New(srv500.URL).PullGlobalEgressPolicy(context.Background()); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("want 500 error, got %v", err)
	}
}

func TestPullGlobalEgressPolicyRejectsIncompletePayloads(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "empty object", body: `{}`},
		{name: "zero revision", body: `{"revision":0,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`},
		{name: "negative revision", body: `{"revision":-1,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`},
		{name: "missing spec", body: `{"revision":2}`},
		{name: "missing enabled", body: `{"revision":2,"spec":{"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`},
		{name: "missing deny_out", body: `{"revision":2,"spec":{"enabled":true,"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`},
		{name: "missing allow_out", body: `{"revision":2,"spec":{"enabled":true,"deny_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`},
		{name: "missing auto_allow_default_dns", body: `{"revision":2,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_deny_node_local":true}}`},
		{name: "missing auto_deny_node_local", body: `{"revision":2,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true}}`},
		{name: "invalid cidr", body: `{"revision":2,"spec":{"enabled":true,"deny_out":["bad"],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			if pf, err := New(srv.URL).PullGlobalEgressPolicy(context.Background()); err == nil {
				t.Fatalf("expected error for %s, got pf=%+v", tc.name, pf)
			}
		})
	}
}
