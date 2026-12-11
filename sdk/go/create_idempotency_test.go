// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestKeyedCreateDoesNotReplayOnReusedLegacyConnection(t *testing.T) {
	var creates atomic.Int32
	type request struct{ key, connection string }
	seen := make(chan request, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		number := creates.Add(1)
		seen <- request{r.Header.Get("Idempotency-Key"), r.RemoteAddr}
		if number == 2 {
			// This old server ignored the key and created the sandbox, but
			// dropped the connection before the client received a response.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		fmt.Fprint(w, `{"sandboxID":"sb-legacy"}`)
	}))
	defer server.Close()
	client := NewClient(Config{APIURL: server.URL, TemplateID: "base"})
	defer client.Close()
	if _, err := client.Create(context.Background(), CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	first := <-seen
	if _, err := client.Create(context.Background(), CreateOptions{IdempotencyKey: "operation-1"}); err == nil {
		t.Fatal("the lost response should return a transport error")
	}
	second := <-seen
	if second.key != "operation-1" || second.connection != first.connection {
		t.Fatalf("key = %q, first connection = %s, second = %s", second.key, first.connection, second.connection)
	}
	if got := creates.Load(); got != 2 {
		t.Fatalf("legacy server received %d creates, want 2 including warm-up", got)
	}
}

func TestKeyedCreateReportsStructuredErrorAndRejectsMCPBeforeHTTP(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Should-Retry", "true")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error_code":"idempotency_in_progress","message":"create in progress"}`)
	}))
	defer server.Close()
	client := NewClient(Config{APIURL: server.URL, TemplateID: "base"})
	defer client.Close()
	_, err := client.Create(context.Background(), CreateOptions{IdempotencyKey: "retry-me"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != "idempotency_in_progress" ||
		apiErr.ShouldRetry == nil || !*apiErr.ShouldRetry {
		t.Fatalf("expected structured retry guidance, got %#v", apiErr)
	}
	_, err = client.Create(context.Background(), CreateOptions{IdempotencyKey: "mcp-operation", MCP: MCPServers{}})
	if err == nil || calls.Load() != 1 {
		t.Fatalf("keyed MCP should fail before HTTP, got %v after %d calls", err, calls.Load())
	}
	_, err = client.Create(context.Background(), CreateOptions{
		IdempotencyKey: "mcp-extra", Extra: map[string]any{"mcp": map[string]any{"arxiv": map[string]any{}}},
	})
	if err == nil || calls.Load() != 1 {
		t.Fatalf("keyed MCP in Extra should fail before HTTP, got %v after %d calls", err, calls.Load())
	}
}
