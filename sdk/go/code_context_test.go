// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodeContextLifecycle(t *testing.T) {
	// Use the Jupyter routes implemented by examples/run-code-env-inheritance.
	type exchange struct {
		method, path, body string
		status             int
		reply              string
	}
	const kernel = `{"id":"k1","language":"python","cwd":"/workspace/a"}`
	steps := []exchange{
		{"POST", "/contexts", `{"cwd":"/workspace/a","language":"python"}`, 200, kernel},
		{"GET", "/contexts", "", 200, "[" + kernel + "]"},
		{"POST", "/execute", `{"code":"x + 1","context_id":"k1","env_vars":{"A":"1"}}`, 200,
			`{"type":"stdout","text":"ready"}
{"type":"result","text":"42","is_main_result":true}
{"type":"end_of_execution"}`},
		{"POST", "/contexts/k1/restart", "", 200, "null"},
		{"DELETE", "/contexts/k1", "", 204, ""},
		{"POST", "/execute", `{"code":"1","language":null,"env_vars":null}`, 200, `{"type":"result","text":"1","is_main_result":true}`},
	}
	var seen atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "49999-sb.cube.test" || r.Header.Get("e2b-traffic-access-token") != "traffic" ||
			r.Header.Get("cube-traffic-access-token") != "traffic" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Access-Token") != "" {
			t.Errorf("incorrect interpreter routing or headers for %s", r.URL)
		}
		i := int(seen.Add(1)) - 1
		if i >= len(steps) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(500)
			return
		}
		step := steps[i]
		if r.Method != step.method || r.URL.RequestURI() != step.path {
			t.Errorf("got %s %s, want %s %s", r.Method, r.URL, step.method, step.path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if step.body == "" {
			if len(raw) > 0 {
				t.Errorf("unexpected body: %s", raw)
			}
		} else {
			var got, want map[string]any
			if r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(raw, &got) != nil ||
				json.Unmarshal([]byte(step.body), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("body=%s, want %s", raw, step.body)
			}
		}
		w.WriteHeader(step.status)
		fmt.Fprint(w, step.reply)
	}))
	defer server.Close()
	host, port := serverHostPort(t, server.URL)
	c := NewClient(Config{APIKey: "control", ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer c.Close()
	sb := &Sandbox{client: c, SandboxID: "sb", TrafficAccessToken: "traffic", EnvdAccessToken: "envd"}
	ctx := context.Background()
	k, err := sb.CreateCodeContext(ctx, CreateCodeContextOptions{Language: "python", Cwd: "/workspace/a"})
	if err != nil || k.ID != "k1" || k.Cwd != "/workspace/a" || k.Language != "python" {
		t.Fatalf("create: %+v, %v", k, err)
	}
	all, err := sb.ListCodeContexts(ctx)
	if err != nil || len(all) != 1 || all[0] != *k {
		t.Fatalf("list: %+v, %v", all, err)
	}
	var out, result string
	ex, err := sb.RunCodeInContext(ctx, k.ID, "x + 1", RunCodeOptions{
		Envs:     map[string]string{"A": "1"},
		OnStdout: func(m OutputMessage) { out += m.Text },
		OnResult: func(r Result) { result += r.Text },
	})
	if err != nil || ex.Text != "42" || result != "42" || out != "ready" {
		t.Fatalf("run: %+v, %q, %q, %v", ex, out, result, err)
	}
	if err := sb.RestartCodeContext(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if err := sb.RemoveCodeContext(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	ex, err = sb.RunCode(ctx, "1", RunCodeOptions{})
	if err != nil || ex.Text != "1" {
		t.Fatalf("default execution: %+v, %v", ex, err)
	}
}

func TestCodeContextInvalidArgumentsDoNotRun(t *testing.T) {
	c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected HTTP request")
		return nil, nil
	})}))
	defer c.Close()
	sb := &Sandbox{client: c, SandboxID: "sb"}
	ctx := context.Background()
	for _, id := range []string{"", "   ", ".", "..", "a/b"} {
		if _, err := sb.RunCodeInContext(ctx, id, "1", RunCodeOptions{}); err == nil {
			t.Errorf("run accepted %q", id)
		}
		if err := sb.RemoveCodeContext(ctx, id); err == nil {
			t.Errorf("remove accepted %q", id)
		}
		if err := sb.RestartCodeContext(ctx, id); err == nil {
			t.Errorf("restart accepted %q", id)
		}
	}
	if _, err := sb.RunCodeInContext(ctx, "k1", "1", RunCodeOptions{Language: "python"}); err == nil {
		t.Error("context and language were both accepted")
	}
	if _, err := (&Sandbox{}).ListCodeContexts(ctx); err == nil {
		t.Error("detached sandbox")
	}
}

func TestCodeContextErrors(t *testing.T) {
	ctx := context.Background()
	response := func(status int, body string) *Sandbox {
		c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{Request: r, StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}))
		t.Cleanup(func() { c.Close() })
		return &Sandbox{client: c, SandboxID: "sb"}
	}
	for _, body := range []string{"null", "{}", `{"id":" "}`, "<html>not an interpreter</html>"} {
		if _, err := response(200, body).CreateCodeContext(ctx, CreateCodeContextOptions{}); err == nil {
			t.Errorf("create accepted %q", body)
		}
	}
	for _, body := range []string{"null", "[{}]", "not json"} {
		if _, err := response(200, body).ListCodeContexts(ctx); err == nil {
			t.Errorf("list accepted %q", body)
		}
	}
	sb := response(404, `{"detail":"context removed not found"}`)
	_, runErr := sb.RunCodeInContext(ctx, "removed", "1", RunCodeOptions{})
	for _, err := range []error{runErr, sb.RemoveCodeContext(ctx, "removed"), sb.RestartCodeContext(ctx, "removed")} {
		var api *APIError
		if !errors.As(err, &api) || api.StatusCode != 404 || api.Message != "context removed not found" || errors.Is(err, ErrSandboxNotFound) {
			t.Errorf("context 404: %v", err)
		}
	}
	if err := response(403, "denied").RemoveCodeContext(ctx, "k"); !errors.Is(err, ErrAuthentication) {
		t.Errorf("auth: %v", err)
	}
}

func TestCodeContextRejectsHTML(t *testing.T) {
	// A portal page must not pass for an interpreter reply whatever its
	// Content-Type says: parseStream would skip every line and report an empty
	// execution as a success.
	const page = "\n  <!DOCTYPE html><html><body>portal</body></html>"
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
	}{
		{"labeled html", "text/html; charset=utf-8", "<html>portal</html>", 200},
		{"labeled text/plain", "text/plain", page, 200},
		{"no content type", "", page, 200},
		{"html 404", "text/plain", page + strings.Repeat("x", 8<<10), 404},
		{"html 502", "text/html", "<html>portal: upstream not found</html>", 502},
		{"unlabeled html 502", "", page, 502},
		{"html 403", "text/html", "<html>portal</html>", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				h := http.Header{}
				if tc.contentType != "" {
					h.Set("Content-Type", tc.contentType)
				}
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}))
			defer c.Close()
			ctx := context.Background()
			sb := &Sandbox{client: c, SandboxID: "sb"}
			_, runErr := sb.RunCodeInContext(ctx, "k", "1", RunCodeOptions{})
			for _, err := range []error{runErr, sb.RemoveCodeContext(ctx, "k")} {
				var api *APIError
				if !errors.As(err, &api) || !strings.Contains(api.Message, "received HTML instead of a code interpreter response") || strings.Contains(api.Message, "portal") {
					t.Errorf("want a routing diagnostic, got %v", err)
				}
				if got, want := errors.Is(err, ErrAuthentication), tc.status == 403; got != want {
					t.Errorf("ErrAuthentication = %v, want %v: %v", got, want, err)
				}
			}
		})
	}
}

func TestCodeContextRejectsStalledHTML(t *testing.T) {
	// A text/html reply is rejected from its header. Execution has no request
	// timeout, so reading a body the server never sends would hang here.
	pr, pw := io.Pipe()
	defer pw.Close()
	c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html"}}, Body: pr}, nil
	})}))
	defer c.Close()
	sb := &Sandbox{client: c, SandboxID: "sb"}
	done := make(chan error, 1)
	go func() {
		_, err := sb.RunCodeInContext(context.Background(), "k", "1", RunCodeOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		var api *APIError
		if !errors.As(err, &api) || !strings.Contains(api.Message, "received HTML instead of a code interpreter response") {
			t.Errorf("want a routing diagnostic, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waited for the body of a text/html reply")
	}
}

func TestCodeContextKeepsLongJSONErrorBehindHTMLLabel(t *testing.T) {
	// A JSON error longer than the peek limit, mislabeled text/html, is still
	// the server's error and not a routing page.
	body := `{"detail":"context k not found","trace":"` + strings.Repeat("x", 8<<10) + `"}`
	c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}))
	defer c.Close()
	ctx := context.Background()
	sb := &Sandbox{client: c, SandboxID: "sb"}
	_, runErr := sb.RunCodeInContext(ctx, "k", "1", RunCodeOptions{})
	for _, err := range []error{runErr, sb.RemoveCodeContext(ctx, "k")} {
		var api *APIError
		if !errors.As(err, &api) || api.StatusCode != 404 || api.Message != "context k not found" {
			t.Errorf("want the server's 404 message, got %v", err)
		}
	}
}

func TestCodeContextStreamsBeforeBodyEnds(t *testing.T) {
	// Looking for HTML must not hold back a streamed execution. With no
	// Content-Type the body is peeked, so that case covers the peek.
	for _, contentType := range []string{"application/x-ndjson", ""} {
		t.Run("content type "+contentType, func(t *testing.T) {
			testStreamsBeforeBodyEnds(t, contentType)
		})
	}
}

func testStreamsBeforeBodyEnds(t *testing.T, contentType string) {
	pr, pw := io.Pipe()
	c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		if contentType != "" {
			h.Set("Content-Type", contentType)
		}
		return &http.Response{StatusCode: 200, Header: h, Body: pr}, nil
	})}))
	defer c.Close()
	sb := &Sandbox{client: c, SandboxID: "sb"}
	got := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := sb.RunCodeInContext(context.Background(), "k", "1", RunCodeOptions{OnStdout: func(m OutputMessage) { got <- m.Text }})
		done <- err
	}()
	if _, err := io.WriteString(pw, `{"type":"stdout","text":"early"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-got:
		if line != "early" {
			t.Errorf("stdout = %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first line was held back until the body ended")
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestCodeContextDeadlines(t *testing.T) {
	// Management calls are bounded by Config.RequestTimeout, execution only by the caller's
	// context and RunCodeOptions.Timeout. Each half sets the other bound far too long to fire.
	replyAfter := func(delay time.Duration) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(delay):
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"type":"result","text":"1","is_main_result":true}`))}, nil
			}
		})}
	}

	// A short RequestTimeout stops a management call but not an execution that outlasts it.
	short := NewClient(Config{RequestTimeout: 20 * time.Millisecond}, WithHTTPClient(replyAfter(500*time.Millisecond)))
	defer short.Close()
	sb := &Sandbox{client: short, SandboxID: "sb"}
	if _, err := sb.ListCodeContexts(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("list with short RequestTimeout: %v", err)
	}
	if res, err := sb.RunCodeInContext(context.Background(), "k", "1", RunCodeOptions{}); err != nil || res.Text != "1" {
		t.Errorf("run is bounded by RequestTimeout: %+v, %v", res, err)
	}

	// With a long RequestTimeout, RunCodeOptions.Timeout alone stops the execution.
	long := NewClient(Config{RequestTimeout: time.Minute}, WithHTTPClient(replyAfter(time.Minute)))
	defer long.Close()
	sb = &Sandbox{client: long, SandboxID: "sb"}
	runCtx, cancelRun := context.WithTimeout(context.Background(), 10*time.Second) // keeps a regression from hanging
	defer cancelRun()
	start := time.Now()
	_, err := sb.RunCodeInContext(runCtx, "k", "1", RunCodeOptions{Timeout: 20 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("run with RunCodeOptions.Timeout: %v after %v", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sb.RestartCodeContext(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled restart: %v", err)
	}
}

func TestCodeContextText404RoutingHint(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body, want string
		hint                          bool
	}{
		{"text", "text/plain; charset=utf-8", "404 page not found\n", "404 page not found", true},
		{"json", "application/json", `{"detail":"context k not found"}`, "context k not found", false},
		{"json labeled text", "text/plain", `{"detail":"context k not found"}`, "context k not found", false},
		{"empty text", "text/plain", "", "code context or interpreter endpoint not found", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 404, Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}))
			defer c.Close()
			ctx := context.Background()
			sb := &Sandbox{client: c, SandboxID: "sb"}
			_, runErr := sb.RunCodeInContext(ctx, "k", "1", RunCodeOptions{})
			for _, err := range []error{runErr, sb.RemoveCodeContext(ctx, "k")} {
				var api *APIError
				if !errors.As(err, &api) || api.StatusCode != 404 || api.Kind != apiErrorKindAPI {
					t.Fatalf("want a plain API 404, got %v", err)
				}
				if tc.hint {
					if !strings.HasPrefix(api.Message, tc.want+"; ") || !strings.Contains(api.Message, "CUBE_PROXY_NODE_IP") {
						t.Errorf("message = %q, want %q and a routing hint", api.Message, tc.want)
					}
				} else if api.Message != tc.want {
					t.Errorf("message = %q, want %q", api.Message, tc.want)
				}
			}
		})
	}
}

// emptyReadsBody returns (0, nil) for the first empty reads, or forever if
// empty is negative, and then the data.
type emptyReadsBody struct {
	empty int
	data  io.Reader
}

func (b *emptyReadsBody) Read(p []byte) (int, error) {
	if b.empty != 0 {
		b.empty--
		return 0, nil
	}
	return b.data.Read(p)
}

func (*emptyReadsBody) Close() error { return nil }

func TestCodeContextEmptyReads(t *testing.T) {
	run := func(empty int) error {
		c := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			body := &emptyReadsBody{empty: empty, data: strings.NewReader(`{"type":"stdout","text":"ok"}` + "\n")}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}, nil
		})}))
		defer c.Close()
		sb := &Sandbox{client: c, SandboxID: "sb"}
		done := make(chan error, 1)
		go func() {
			_, err := sb.RunCodeInContext(context.Background(), "k", "1", RunCodeOptions{})
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			return errors.New("RunCodeInContext did not return")
		}
	}
	if err := run(-1); !errors.Is(err, io.ErrNoProgress) {
		t.Errorf("endless empty reads: got %v, want io.ErrNoProgress", err)
	}
	if err := run(3); err != nil {
		t.Errorf("a few empty reads: %v", err)
	}
}
