// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestConnectRetriesOn503WithRetryAfterThenSucceeds: a resume that outlasts
// one request answers 503 + Retry-After while it keeps running on the
// server; Connect must keep calling until it settles.
func TestConnectRetriesOn503WithRetryAfterThenSucceeds(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sandboxes/"+testSandboxID+"/connect" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		calls++
		if calls < 3 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"code":503,"message":"still resuming in the background"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 600 * time.Second})
	sb, err := client.Connect(context.Background(), testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if sb.SandboxID != testSandboxID {
		t.Fatalf("sandboxID=%q", sb.SandboxID)
	}
	if calls != 3 {
		t.Fatalf("calls=%d want 3", calls)
	}
}

// TestConnect503WithoutRetryAfterIsNotRetried: a 503 that is not this
// background-resume signal (no Retry-After) must surface as an error on the
// first call, not be retried.
func TestConnect503WithoutRetryAfterIsNotRetried(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"code":503,"message":"backend unavailable"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 5 * time.Second})
	_, err := client.Connect(context.Background(), testSandboxID)
	if err == nil {
		t.Fatal("expected an error")
	}
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err=%v want *APIError 503", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d want 1 (no retry without Retry-After)", calls)
	}
}

// TestConnectStopsRetryingWhenContextDeadlineExceeded: the retry loop must
// respect the caller's own ctx deadline rather than retrying forever.
func TestConnectStopsRetryingWhenContextDeadlineExceeded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"code":503,"message":"still resuming in the background"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 1 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.Connect(ctx, testSandboxID)
	if err == nil {
		t.Fatal("expected an error once the context deadline is spent")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Connect kept retrying past the Retry-After delay instead of stopping at the ctx deadline: %s", elapsed)
	}
}

// TestResumeRetriesOn202ThenSucceeds: Resume keeps calling while CubeAPI
// answers 202 (the resume continues on the server), and returns nil once a
// later call settles.
func TestResumeRetriesOn202ThenSucceeds(t *testing.T) {
	connectCalls, resumeCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/connect":
			connectCalls++
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/resume":
			resumeCalls++
			if resumeCalls < 3 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"sandboxID":"`+testSandboxID+`","state":"resuming","message":"still resuming"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 600 * time.Second})
	sb, err := client.Connect(context.Background(), testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := sb.Resume(context.Background(), nil); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumeCalls != 3 {
		t.Fatalf("resumeCalls=%d want 3", resumeCalls)
	}
}

// TestResumeAfter202ThenConflictWithRunningSandboxReturnsNil: another caller
// may collect the background resume's result first, so this call's retry
// sees 409 "already running"; Resume must check GetInfo and treat a running
// sandbox as success instead of surfacing the conflict.
func TestResumeAfter202ThenConflictWithRunningSandboxReturnsNil(t *testing.T) {
	resumeCalls, infoCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/connect":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/resume":
			resumeCalls++
			if resumeCalls == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"sandboxID":"`+testSandboxID+`","state":"resuming","message":"still resuming"}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":409,"message":"sandbox `+testSandboxID+` is already running"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			infoCalls++
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxInfoJSON(testSandboxID, "running"))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 600 * time.Second})
	sb, err := client.Connect(context.Background(), testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := sb.Resume(context.Background(), nil); err != nil {
		t.Fatalf("Resume should swallow the post-202 conflict for a running sandbox, got: %v", err)
	}
	if resumeCalls != 2 {
		t.Fatalf("resumeCalls=%d want 2", resumeCalls)
	}
	if infoCalls != 1 {
		t.Fatalf("infoCalls=%d want 1", infoCalls)
	}
}

// TestResumeConflictWithoutPrior202IsAnError: a 409 that was never preceded
// by a 202 is an ordinary "already running" rejection, not the background-
// resume handoff signal, so it must surface as an error.
func TestResumeConflictWithoutPrior202IsAnError(t *testing.T) {
	infoCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/connect":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/resume":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":409,"message":"sandbox `+testSandboxID+` is already running"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			infoCalls++
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxInfoJSON(testSandboxID, "running"))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 5 * time.Second})
	sb, err := client.Connect(context.Background(), testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := sb.Resume(context.Background(), nil); err == nil {
		t.Fatal("a 409 never preceded by a 202 must surface as an error")
	}
	if infoCalls != 0 {
		t.Fatalf("infoCalls=%d want 0 (GetInfo is only consulted after seeing a prior 202)", infoCalls)
	}
}

// TestResumeAfter503ThenConflictIsAnError: a 503 (plain retry, not the
// background-handoff signal) followed by 409 must still surface as an
// error -- only a prior 202 makes a later 409 eligible for the
// GetInfo-running override. This is the "sawAccepted must track 202
// specifically, not any retried request" case from the review.
func TestResumeAfter503ThenConflictIsAnError(t *testing.T) {
	resumeCalls, infoCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/connect":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/resume":
			resumeCalls++
			if resumeCalls == 1 {
				w.Header().Set("Retry-After", "0.01")
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"code":503,"message":"waiting for the sandbox lock"}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":409,"message":"sandbox `+testSandboxID+` is already running"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			infoCalls++
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxInfoJSON(testSandboxID, "running"))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 5 * time.Second})
	sb, err := client.Connect(context.Background(), testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := sb.Resume(context.Background(), nil); err == nil {
		t.Fatal("a 409 preceded only by a 503 (never a 202) must surface as an error")
	}
	if resumeCalls != 2 {
		t.Fatalf("resumeCalls=%d want 2", resumeCalls)
	}
	if infoCalls != 0 {
		t.Fatalf("infoCalls=%d want 0 (sawAccepted must be false: no 202 was ever seen)", infoCalls)
	}
}

// TestResumeAfter202ThenConflictWithPausedSandboxIsAnError: the mirror of
// the "running" success case -- a 202 followed by 409 whose GetInfo shows
// the sandbox still paused (not running) must surface as an error, not be
// swallowed.
func TestResumeAfter202ThenConflictWithPausedSandboxIsAnError(t *testing.T) {
	resumeCalls, infoCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/connect":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/resume":
			resumeCalls++
			if resumeCalls == 1 {
				w.Header().Set("Retry-After", "0.01")
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"sandboxID":"`+testSandboxID+`","state":"resuming","message":"still resuming"}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":409,"message":"sandbox `+testSandboxID+` is already running"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			infoCalls++
			w.WriteHeader(http.StatusOK)
			// A 202 does not guarantee the resume ever started (it may have
			// been waiting on the lock); GET showing paused must not be
			// mistaken for success.
			fmt.Fprint(w, sandboxInfoJSON(testSandboxID, "paused"))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 5 * time.Second})
	sb, err := client.Connect(context.Background(), testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := sb.Resume(context.Background(), nil); err == nil {
		t.Fatal("a 409 after a 202, with GetInfo showing paused, must surface as an error")
	}
	if resumeCalls != 2 {
		t.Fatalf("resumeCalls=%d want 2", resumeCalls)
	}
	if infoCalls != 1 {
		t.Fatalf("infoCalls=%d want 1", infoCalls)
	}
}

// TestParseRetryAfter covers the Retry-After parsing table: seconds
// (including fractions), HTTP dates (future and past), negative, huge, NaN
// and invalid values.
func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"missing", "", defaultRetryAfter},
		{"invalid token", "soon", defaultRetryAfter},
		{"zero", "0", defaultRetryAfter},
		{"negative", "-5", defaultRetryAfter},
		{"NaN", "NaN", defaultRetryAfter},
		{"fractional seconds", "0.5", 500 * time.Millisecond},
		{"plain seconds", "3", 3 * time.Second},
		{"huge value capped", "1e9", maxRetryAfter},
		{"at the cap", "60", maxRetryAfter},
		{"just under the cap", "59", 59 * time.Second},
		{"http date in the future", now.Add(10 * time.Second).UTC().Format(http.TimeFormat), 10 * time.Second},
		{"http date in the past", now.Add(-10 * time.Second).UTC().Format(http.TimeFormat), defaultRetryAfter},
		{"http date far in the future capped", now.Add(time.Hour).UTC().Format(http.TimeFormat), maxRetryAfter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseRetryAfter(tc.value, now)
			if got != tc.want {
				t.Fatalf("parseRetryAfter(%q)=%v want %v", tc.value, got, tc.want)
			}
		})
	}
}

// TestPostUntilSettledReturnsLastResponseWhenWaitExceedsRemainingTime: when
// the requested delay would not fit in ctx's remaining time, postUntilSettled
// must return the last (503) response as an *APIError immediately, without
// sleeping.
func TestPostUntilSettledReturnsLastResponseWhenWaitExceedsRemainingTime(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"code":503,"message":"still resuming in the background"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 1 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.Connect(ctx, testSandboxID)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error")
	}
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err=%v want *APIError 503 (the last response, not a ctx-deadline wrapper)", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d want 1: a 30s wait does not fit in a 100ms ctx, so it must return immediately, not sleep", calls)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("elapsed=%v, want well under the 30s Retry-After (no sleep should have happened)", elapsed)
	}
}

// TestPostUntilSettledRaisesSingleRequestTimeoutTo130s verifies that
// postUntilSettled raises the per-request HTTP client timeout to at least
// lifecycleRequestTimeout (130s) when the configured RequestTimeout is
// shorter, instead of waiting out a real 130s+ request (which would make
// this test itself take minutes): the mock server delays longer than the
// configured RequestTimeout but well under 130s, so the request only
// succeeds if postUntilSettled actually raised the client's timeout.
func TestPostUntilSettledRaisesSingleRequestTimeoutTo130s(t *testing.T) {
	const configuredTimeout = 50 * time.Millisecond
	const serverDelay = 500 * time.Millisecond

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(serverDelay)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", RequestTimeout: configuredTimeout})
	if client.controlHTTP.Timeout != configuredTimeout {
		t.Fatalf("test setup: controlHTTP.Timeout=%v want %v", client.controlHTTP.Timeout, configuredTimeout)
	}

	// A plain request outside the lifecycle retry path must still honor the
	// short configured timeout, proving the raise is scoped to resume/connect.
	if err := client.doJSON(context.Background(), http.MethodGet, "/sandboxes/"+testSandboxID, nil, nil, http.StatusOK); err == nil {
		t.Fatal("a plain request should still fail against the short configured RequestTimeout")
	}

	if _, err := client.Connect(context.Background(), testSandboxID); err != nil {
		t.Fatalf("Connect should succeed: the %v server delay fits under the raised ~130s per-request timeout even though RequestTimeout is only %v, got: %v", serverDelay, configuredTimeout, err)
	}
}
