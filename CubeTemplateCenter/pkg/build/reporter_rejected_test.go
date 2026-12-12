// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// withShrunkBackoff temporarily shrinks the package's retry backoff so a
// test exercising the retry loop does not have to wait for it.
func withShrunkBackoff(t *testing.T) {
	t.Helper()
	origBase, origMax := reportBaseBackoff, reportMaxBackoff
	reportBaseBackoff, reportMaxBackoff = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { reportBaseBackoff, reportMaxBackoff = origBase, origMax })
}

func TestReporter409IsRejectedWithoutRetry(t *testing.T) {
	withShrunkBackoff(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte("job already failed"))
	}))
	defer srv.Close()

	r := &Reporter{masterURL: srv.URL, httpClient: srv.Client()}
	err := r.Report(context.Background(), "job-1", map[string]any{"status": "BUILT"})
	if !IsReportRejected(err) {
		t.Fatalf("Report error = %v, want a *ReportRejectedError", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("server was hit %d times, want exactly 1 (no retry on 409)", got)
	}
}

func TestReporter5xxIsRetriedThenGivesUp(t *testing.T) {
	withShrunkBackoff(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	r := &Reporter{masterURL: srv.URL, httpClient: srv.Client()}
	err := r.Report(context.Background(), "job-1", map[string]any{"status": "RUNNING"})
	if err == nil {
		t.Fatal("Report must fail once retries are exhausted")
	}
	if IsReportRejected(err) {
		t.Fatalf("a retry-exhausted 5xx must not be a *ReportRejectedError: %v", err)
	}
	if got := hits.Load(); int(got) != reportMaxAttempts {
		t.Fatalf("server was hit %d times, want %d (the non-terminal retry budget)", got, reportMaxAttempts)
	}
}

func TestReporter5xxTerminalReportRetriesHarder(t *testing.T) {
	withShrunkBackoff(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	r := &Reporter{masterURL: srv.URL, httpClient: srv.Client()}
	err := r.Report(context.Background(), "job-1", map[string]any{"status": "BUILT"})
	if err == nil {
		t.Fatal("Report must fail once retries are exhausted")
	}
	if got := hits.Load(); int(got) != terminalReportMaxAttempts {
		t.Fatalf("server was hit %d times, want %d (the terminal retry budget)", got, terminalReportMaxAttempts)
	}
}
