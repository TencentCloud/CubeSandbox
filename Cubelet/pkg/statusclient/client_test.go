// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package statusclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func TestReportSendsBody(t *testing.T) {
	var got batchRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != reportPath {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.Header.Get("X-Cube-Sandbox-Status-Token"); got != "" {
			t.Errorf("unexpected token header %q", got)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := &Client{base: srv.URL, http: srv.Client()}
	when := time.Date(2026, 9, 24, 1, 2, 3, 0, time.UTC)
	err := c.Report(context.Background(), "host-a", []Item{{
		SandboxID: "sb-1", HostID: "host-a", RestartState: "BackOff",
		RestartCount: 2, StatusSeq: 4, NextRestartAt: &when,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got.HostID != "host-a" || len(got.Items) != 1 || got.Items[0].StatusSeq != 4 {
		t.Fatalf("body %+v", got)
	}
	if got.Items[0].NextRestartAt == nil || !got.Items[0].NextRestartAt.Equal(when) {
		t.Fatalf("next restart %+v", got.Items[0].NextRestartAt)
	}
}

func TestIdlePostRefusesRedirect(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if r.URL.Path != "/internal/v1/idle/candidates" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected redirected request or authorization header")
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, http: srv.Client()}
	if _, err := c.ReportIdle(context.Background(), IdleCandidate{}); err == nil {
		t.Fatal("unexpected acceptance of redirect")
	}
	if n != 1 {
		t.Fatalf("got %d HTTP requests", n)
	}
}

func TestReportEmptyIsNoop(t *testing.T) {
	c := &Client{base: "http://127.0.0.1:1", http: &http.Client{Timeout: time.Second}}
	if err := c.Report(context.Background(), "host", nil); err != nil {
		t.Fatal(err)
	}
}

func TestIdleTracePropagation(t *testing.T) {
	old := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer otel.SetTextMapPropagator(old)
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(context.Background(), parent)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if r.URL.Path == "/internal/v1/idle/candidates" {
			want = "00-" + parent.TraceID().String() + "-" + parent.SpanID().String() + "-01"
		}
		if got := r.Header.Get("traceparent"); got != want {
			t.Errorf("%s traceparent=%q, want %q", r.URL.Path, got, want)
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, http: srv.Client()}
	if _, err := c.ReportIdle(ctx, IdleCandidate{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.IdlePolicies(ctx, "node", nil); err != nil {
		t.Fatal(err)
	}
}

func TestIdleReportTruncated503(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("short"))
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, http: srv.Client()}
	res, err := c.ReportIdle(context.Background(), IdleCandidate{})
	if res.StatusCode != http.StatusServiceUnavailable || !errors.Is(err, ErrIdleResponseRead) {
		t.Fatalf("expected 503 and read error, got %d, %v", res.StatusCode, err)
	}
}
