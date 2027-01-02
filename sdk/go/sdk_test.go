// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testSandboxID = "sb-test-001"

func TestNewConfigFromEnv(t *testing.T) {
	clearEnv(t)

	cfg := NewConfigFromEnv()
	if cfg.APIURL != defaultAPIURL {
		t.Fatalf("APIURL=%q, want %q", cfg.APIURL, defaultAPIURL)
	}
	if cfg.ProxyPortHTTP != 80 {
		t.Fatalf("ProxyPortHTTP=%d, want 80", cfg.ProxyPortHTTP)
	}
	if cfg.ProxyScheme != "http" {
		t.Fatalf("ProxyScheme=%q, want http", cfg.ProxyScheme)
	}
	if cfg.SandboxDomain != "cube.app" {
		t.Fatalf("SandboxDomain=%q, want cube.app", cfg.SandboxDomain)
	}
	if cfg.TemplateID != "" || cfg.ProxyNodeIP != "" {
		t.Fatalf("unexpected default template/proxy: %#v", cfg)
	}

	t.Setenv("E2B_API_URL", "http://e2b.local:3000/")
	t.Setenv("E2B_API_KEY", "e2b-key")
	t.Setenv("CUBE_API_URL", "http://cube.local:3000/")
	t.Setenv("CUBE_API_KEY", "cube-key")
	t.Setenv("CUBE_TEMPLATE_ID", "tpl-env")
	t.Setenv("CUBE_PROXY_NODE_IP", "10.0.0.8")
	t.Setenv("CUBE_PROXY_PORT_HTTP", "9090")
	t.Setenv("CUBE_PROXY_SCHEME", "https")
	t.Setenv("CUBE_SANDBOX_DOMAIN", "sandbox.internal")
	t.Setenv("CUBE_TIMEOUT", "600")
	t.Setenv("CUBE_REQUEST_TIMEOUT", "2s")

	cfg = NewConfigFromEnv()
	if cfg.APIURL != "http://cube.local:3000" {
		t.Fatalf("APIURL=%q", cfg.APIURL)
	}
	if cfg.APIKey != "cube-key" || cfg.TemplateID != "tpl-env" {
		t.Fatalf("APIKey/TemplateID mismatch: %#v", cfg)
	}
	if cfg.ProxyNodeIP != "10.0.0.8" || cfg.ProxyPortHTTP != 9090 {
		t.Fatalf("proxy mismatch: %#v", cfg)
	}
	if cfg.ProxyScheme != "https" {
		t.Fatalf("ProxyScheme=%q", cfg.ProxyScheme)
	}
	if cfg.SandboxDomain != "sandbox.internal" {
		t.Fatalf("SandboxDomain=%q", cfg.SandboxDomain)
	}
	if cfg.Timeout != 600*time.Second || cfg.RequestTimeout != 2*time.Second {
		t.Fatalf("timeouts mismatch: %#v", cfg)
	}
}

func TestCreateSendsPythonCompatiblePayload(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sandboxes" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer test-key" {
			t.Fatalf("Authorization=%q", auth)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	disallowInternet := false
	client := NewClient(Config{
		APIURL:         server.URL + "/",
		APIKey:         "test-key",
		TemplateID:     "tpl-env",
		Timeout:        300 * time.Second,
		RequestTimeout: time.Second,
		SandboxDomain:  "cube.app",
	})

	sb, err := client.Create(context.Background(), CreateOptions{
		Timeout:             DurationPtr(600 * time.Second),
		EnvVars:             map[string]string{"FOO": "bar"},
		Metadata:            map[string]string{"network-policy": "custom"},
		AllowInternetAccess: &disallowInternet,
		Network: NetworkOptions{
			AllowOut: []string{"8.8.8.8/32"},
			DenyOut:  []string{"0.0.0.0/0"},
		},
		Extra: map[string]any{"mcp": map[string]any{"enabled": true}},
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	if sb.SandboxID != testSandboxID || sb.Domain != "cube.app" {
		t.Fatalf("sandbox mismatch: %#v", sb)
	}

	assertString(t, got, "templateID", "tpl-env")
	assertNumber(t, got, "timeout", 600)
	assertMapString(t, got["envVars"], "FOO", "bar")
	assertMapString(t, got["metadata"], "network-policy", "custom")
	if got["allow_internet_access"] != false {
		t.Fatalf("allow_internet_access=%#v, want false", got["allow_internet_access"])
	}
	if _, ok := got["allowInternetAccess"]; ok {
		t.Fatalf("the create body must not carry camelCase allowInternetAccess, the server ignores it: %#v", got)
	}
	network, ok := got["network"].(map[string]any)
	if !ok {
		t.Fatalf("network=%#v", got["network"])
	}
	assertStringSlice(t, network["allowOut"], []string{"8.8.8.8/32"})
	assertStringSlice(t, network["denyOut"], []string{"0.0.0.0/0"})
	if _, ok := got["mcp"].(map[string]any); !ok {
		t.Fatalf("extra field not preserved: %#v", got["mcp"])
	}
}

func TestCreateOmitsOptionalFieldsAndRequiresTemplate(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-explicit"))
	}))
	defer server.Close()

	allowInternet := true
	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	if _, err := client.Create(context.Background(), CreateOptions{}); err == nil {
		t.Fatal("Create without template returned nil error")
	}

	_, err := client.Create(context.Background(), CreateOptions{
		TemplateID:          "tpl-explicit",
		AllowInternetAccess: &allowInternet,
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	for _, key := range []string{"allow_internet_access", "allowInternetAccess", "cpu", "memory", "rootfsSize"} {
		if _, ok := got[key]; ok {
			t.Fatalf("%s should be omitted when unset: %#v", key, got)
		}
	}
	if _, ok := got["network"]; ok {
		t.Fatalf("network should be omitted when empty: %#v", got)
	}
}

func TestCreateForwardsCPUAndMemory(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-resize"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	_, err := client.Create(context.Background(), CreateOptions{
		TemplateID: "tpl-resize",
		CPU:        Uint32Ptr(4000),
		Memory:     Uint32Ptr(2048),
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	assertNumber(t, got, "cpu", 4000)
	assertNumber(t, got, "memory", 2048)
}

func TestCreateForwardsRootfsSizeAndRejectsBlank(t *testing.T) {
	var got map[string]any
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		got = nil
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-resize"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	_, err := client.Create(context.Background(), CreateOptions{
		TemplateID: "tpl-resize",
		RootfsSize: " 20Gi ",
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	if got["rootfsSize"] != "20Gi" {
		t.Fatalf("rootfsSize = %#v, want %q", got["rootfsSize"], "20Gi")
	}

	_, err = client.Create(context.Background(), CreateOptions{
		TemplateID: "tpl-resize",
		RootfsSize: "   ",
	})
	if err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("whitespace rootfsSize err = %v, want error containing 'must not be empty'", err)
	}
	if requests != 1 {
		t.Fatalf("blank rootfsSize should fail before sending request, got %d requests", requests)
	}
}

func TestCreateTimeoutWireValues(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-t"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-t"})
	ctx := context.Background()

	// Omitted → field absent (server decides).
	if _, err := client.Create(ctx, CreateOptions{}); err != nil {
		t.Fatalf("Create(omit): %v", err)
	}
	if _, ok := got["timeout"]; ok {
		t.Fatalf("timeout must be omitted when unset: %#v", got)
	}

	// Explicit zero is sent as 0.
	if _, err := client.Create(ctx, CreateOptions{Timeout: DurationPtr(0)}); err != nil {
		t.Fatalf("Create(0): %v", err)
	}
	assertNumber(t, got, "timeout", 0)

	// NeverTimeout is sent as -1.
	if _, err := client.Create(ctx, CreateOptions{Timeout: DurationPtr(NeverTimeout)}); err != nil {
		t.Fatalf("Create(never): %v", err)
	}
	assertNumber(t, got, "timeout", -1)
}

func TestLifecycleEndpoints(t *testing.T) {
	var calls []string
	var connectTimeout, resumeTimeout int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/connect":
			var body map[string]int
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode connect: %v", err)
			}
			connectTimeout = body["timeout"]
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
			fmt.Fprint(w, "["+sandboxInfoJSON(testSandboxID, "running")+"]")
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
			fmt.Fprint(w, "["+sandboxInfoJSON(testSandboxID, "paused")+"]")
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			fmt.Fprint(w, `{"status":"ok"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			fmt.Fprint(w, sandboxInfoJSON(testSandboxID, "paused"))
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/pause":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/resume":
			var body map[string]int
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode resume: %v", err)
			}
			resumeTimeout = body["timeout"]
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/"+testSandboxID:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test", Timeout: 600 * time.Second})
	ctx := context.Background()

	sb, err := client.Connect(ctx, testSandboxID)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// Connect no longer fabricates a timeout: the field is omitted so the
	// server keeps its own timeout policy (decoded default int is 0).
	if connectTimeout != 0 {
		t.Fatalf("connect must omit timeout, got=%d", connectTimeout)
	}

	list, err := client.List(ctx)
	if err != nil || len(list) != 1 || list[0].State != "running" {
		t.Fatalf("List=%#v err=%v", list, err)
	}
	list, err = client.ListV2(ctx)
	if err != nil || len(list) != 1 || list[0].State != "paused" {
		t.Fatalf("ListV2=%#v err=%v", list, err)
	}
	health, err := client.Health(ctx)
	if err != nil || health["status"] != "ok" {
		t.Fatalf("Health=%#v err=%v", health, err)
	}
	info, err := sb.GetInfo(ctx)
	if err != nil || info.State != "paused" {
		t.Fatalf("GetInfo=%#v err=%v", info, err)
	}
	wait := false
	if err := sb.Pause(ctx, PauseOptions{Wait: &wait}); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := sb.Resume(ctx, DurationPtr(120*time.Second)); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumeTimeout != 120 {
		t.Fatalf("resume timeout=%d", resumeTimeout)
	}
	if err := sb.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	want := []string{
		"POST /sandboxes/" + testSandboxID + "/connect",
		"GET /sandboxes",
		"GET /v2/sandboxes",
		"GET /health",
		"GET /sandboxes/" + testSandboxID,
		"POST /sandboxes/" + testSandboxID + "/pause",
		"POST /sandboxes/" + testSandboxID + "/resume",
		"DELETE /sandboxes/" + testSandboxID,
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestAPIErrorMapping(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		target     error
		call       func(*Client) error
	}{
		{
			name:       "authentication",
			statusCode: http.StatusUnauthorized,
			body:       `{"message":"bad key"}`,
			target:     ErrAuthentication,
			call: func(c *Client) error {
				_, err := c.Health(context.Background())
				return err
			},
		},
		{
			name:       "template not found",
			statusCode: http.StatusNotFound,
			body:       `{"message":"template not found"}`,
			target:     ErrTemplateNotFound,
			call: func(c *Client) error {
				_, err := c.Create(context.Background(), CreateOptions{})
				return err
			},
		},
		{
			name:       "template not found in backend 500",
			statusCode: http.StatusInternalServerError,
			body:       `{"message":"CubeMaster returned error code 130404: failed to get template param from store: template not found"}`,
			target:     ErrTemplateNotFound,
			call: func(c *Client) error {
				_, err := c.Create(context.Background(), CreateOptions{})
				return err
			},
		},
		{
			name:       "sandbox not found",
			statusCode: http.StatusNotFound,
			body:       `{"message":"sandbox not found"}`,
			target:     ErrSandboxNotFound,
			call: func(c *Client) error {
				_, err := c.Connect(context.Background(), testSandboxID)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.statusCode)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()

			client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test"})
			err := tt.call(client)
			if !errors.Is(err, tt.target) {
				t.Fatalf("errors.Is(%v, %v)=false", err, tt.target)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tt.statusCode {
				t.Fatalf("APIError mismatch: %#v", err)
			}
		})
	}
}

func TestParseLine(t *testing.T) {
	execution := &Execution{}
	var stdoutCalls, stderrCalls, resultCalls, errorCalls int
	opts := RunCodeOptions{
		OnStdout: func(message OutputMessage) {
			stdoutCalls++
			if message.Text != "hello\n" {
				t.Fatalf("stdout callback text=%q", message.Text)
			}
		},
		OnStderr: func(message OutputMessage) {
			stderrCalls++
			if !message.IsStderr {
				t.Fatal("stderr callback IsStderr=false")
			}
		},
		OnResult: func(result Result) {
			resultCalls++
			if result.Text != "42" {
				t.Fatalf("result callback text=%q", result.Text)
			}
		},
		OnError: func(execErr ExecutionError) {
			errorCalls++
			if execErr.Name != "ValueError" {
				t.Fatalf("error callback name=%q", execErr.Name)
			}
		},
	}

	parseLine(execution, []byte(`{"type":"stdout","text":"hello\n","timestamp":"t1"}`), opts)
	parseLine(execution, []byte(`{"type":"stderr","text":"warn\n","timestamp":"t2"}`), opts)
	parseLine(execution, []byte(`{"type":"result","text":"42","is_main_result":true}`), opts)
	parseLine(execution, []byte(`{"type":"error","name":"ValueError","value":"bad","traceback":["l1"]}`), opts)
	parseLine(execution, []byte(`{"type":"number_of_executions","execution_count":5}`), opts)
	parseLine(execution, []byte(`not json`), opts)
	parseLine(execution, []byte(`{"type":"unknown","text":"ignored"}`), opts)

	if execution.Text != "42" || execution.Logs.Stdout[0] != "hello\n" || execution.Logs.Stderr[0] != "warn\n" {
		t.Fatalf("execution mismatch: %#v", execution)
	}
	if execution.Error == nil || execution.Error.Value != "bad" {
		t.Fatalf("error mismatch: %#v", execution.Error)
	}
	if execution.ExecutionCount == nil || *execution.ExecutionCount != 5 {
		t.Fatalf("execution count mismatch: %#v", execution.ExecutionCount)
	}
	if stdoutCalls != 1 || stderrCalls != 1 || resultCalls != 1 || errorCalls != 1 {
		t.Fatalf("callback counts=%d/%d/%d/%d", stdoutCalls, stderrCalls, resultCalls, errorCalls)
	}
}

func TestParseLineOutputTimestamps(t *testing.T) {
	execution := &Execution{}
	var stdout, stderr []OutputMessage
	opts := RunCodeOptions{
		OnStdout: func(msg OutputMessage) { stdout = append(stdout, msg) },
		OnStderr: func(msg OutputMessage) { stderr = append(stderr, msg) },
	}
	parseLine(execution, []byte(`{"type":"stdout","text":"hello\n","timestamp":123}`), opts)
	parseLine(execution, []byte(`{"type":"stderr","text":"warn\n","timestamp":1735123456789123456}`), opts)
	parseLine(execution, []byte(`{"type":"stdout","text":"control","timestamp":"t1"}`), opts)
	parseLine(execution, []byte(`{"type":"stdout","text":"null timestamp","timestamp":null}`), opts)
	parseLine(execution, []byte(`{"type":"stdout","text":"missing timestamp"}`), opts)
	parseLine(execution, []byte(`{"type":"stdout","text":"boolean timestamp","timestamp":true}`), opts)
	parseLine(execution, []byte(`{"type":"stderr","text":"object timestamp","timestamp":{}}`), opts)
	parseLine(execution, []byte(`{"type":"stderr","text":"array timestamp","timestamp":[]}`), opts)

	require.Equal(t, []string{"hello\n", "control", "null timestamp", "missing timestamp", "boolean timestamp"}, execution.Logs.Stdout)
	require.Equal(t, []string{"warn\n", "object timestamp", "array timestamp"}, execution.Logs.Stderr)
	require.Equal(t, []OutputMessage{
		{Text: "hello\n", Timestamp: "123"},
		{Text: "control", Timestamp: "t1"},
		{Text: "null timestamp", Timestamp: ""},
		{Text: "missing timestamp", Timestamp: ""},
		{Text: "boolean timestamp", Timestamp: ""},
	}, stdout)
	require.Equal(t, []OutputMessage{
		{Text: "warn\n", Timestamp: "1735123456789123456", IsStderr: true},
		{Text: "object timestamp", Timestamp: "", IsStderr: true},
		{Text: "array timestamp", Timestamp: "", IsStderr: true},
	}, stderr)
}

func TestParseLineAcceptsStringTraceback(t *testing.T) {
	execution := &Execution{}
	parseLine(execution, []byte(`{"type":"error","name":"ValueError","value":"bad","traceback":"trace text"}`), RunCodeOptions{})

	if execution.Error == nil {
		t.Fatal("error event was not parsed")
	}
	if len(execution.Error.Traceback) != 1 || execution.Error.Traceback[0] != "trace text" {
		t.Fatalf("traceback=%#v", execution.Error.Traceback)
	}
}

func TestParseLineReadsResultJSON(t *testing.T) {
	cases := []struct {
		name string
		line string
		want any // JSONData["a"]
	}{
		// The code interpreter sends application/json output under "json".
		{"json", `{"type":"result","json":{"a":1},"is_main_result":true}`, float64(1)},
		{"legacy json_data", `{"type":"result","json_data":{"a":1}}`, float64(1)},
		{"json wins over json_data", `{"type":"result","json":{"a":1},"json_data":{"a":2}}`, float64(1)},
		{"null json falls back", `{"type":"result","json":null,"json_data":{"a":2}}`, float64(2)},
		// display(JSON([1, 2])) sends an array; keep the rest of the result.
		{"non-object json", `{"type":"result","json":[1,2],"text":"[1, 2]"}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fromCallback Result
			execution := &Execution{}
			parseLine(execution, []byte(tc.line), RunCodeOptions{
				OnResult: func(result Result) { fromCallback = result },
			})

			if len(execution.Results) != 1 {
				t.Fatalf("results=%#v", execution.Results)
			}
			if got := execution.Results[0].JSONData["a"]; got != tc.want {
				t.Fatalf("Results[0].JSONData=%#v, want a=%v", execution.Results[0].JSONData, tc.want)
			}
			if got := fromCallback.JSONData["a"]; got != tc.want {
				t.Fatalf("OnResult JSONData=%#v, want a=%v", fromCallback.JSONData, tc.want)
			}
		})
	}
}

func TestParseStreamResultDataAndChart(t *testing.T) {
	const stream = `{"type":"result","text":"ok","is_main_result":true,"json":{"a":1},"json_data":{"a":0},"data":{"b":2},"chart":{"type":"bar"}}
{"type":"result","png":"cG5n","data":null,"chart":{}}
{"type":"result","json":[1,2],"json_data":{"a":2},"data":[9007199254740993],"chart":"custom"}
{"type":"result","data":"custom","chart":null}
{"type":"result","text":"plain"}`

	var execution Execution
	var callbacks []Result
	err := parseStream(strings.NewReader(stream), &execution, RunCodeOptions{
		OnResult: func(r Result) { callbacks = append(callbacks, r) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if execution.Text != "ok" {
		t.Fatalf("main result text=%q, want ok", execution.Text)
	}

	want := []Result{
		{
			Text: "ok", IsMainResult: true, JSONData: map[string]any{"a": float64(1)},
			Data: json.RawMessage(`{"b":2}`), Chart: json.RawMessage(`{"type":"bar"}`),
		},
		{PNG: "cG5n", Data: json.RawMessage(`null`), Chart: json.RawMessage(`{}`)},
		{
			JSONData: map[string]any{"a": float64(2)},
			Data:     json.RawMessage(`[9007199254740993]`), Chart: json.RawMessage(`"custom"`),
		},
		{Data: json.RawMessage(`"custom"`), Chart: json.RawMessage(`null`)},
		{Text: "plain"},
	}
	for name, got := range map[string][]Result{"Results": execution.Results, "OnResult": callbacks} {
		if len(got) != len(want) {
			t.Fatalf("%s count=%d, want %d", name, len(got), len(want))
		}
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("%s[%d]=%#v, want %#v", name, i, got[i], want[i])
			}
		}
	}
}

func TestResultDataAndChartRoundTrip(t *testing.T) {
	for _, input := range []string{
		`{"text":"plain"}`, `{"data":null}`, `{"chart":null}`,
		`{"data":false}`, `{"chart":0}`, `{"data":[]}`, `{"chart":{}}`,
		`{"chart":{"value":9007199254740993}}`,
	} {
		var result Result
		if err := json.Unmarshal([]byte(input), &result); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != input {
			t.Errorf("round trip of %s gave %s", input, got)
		}
	}
}

func TestRunCodeUsesProxyNodeIPAndPreservesHost(t *testing.T) {
	var gotHost string
	var gotE2BToken string
	var gotCubeToken string
	var gotPayload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/execute" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		gotHost = r.Host
		gotE2BToken = r.Header.Get("e2b-traffic-access-token")
		gotCubeToken = r.Header.Get("cube-traffic-access-token")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		fmt.Fprintln(w, `{"type":"stdout","text":"out\n","timestamp":"t1"}`)
		fmt.Fprintln(w, `{"type":"stderr","text":"err\n","timestamp":"t2"}`)
		fmt.Fprintln(w, `{"type":"result","text":"ok","is_main_result":true}`)
		fmt.Fprintln(w, `{"type":"number_of_executions","execution_count":7}`)
		fmt.Fprintln(w, `not json`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
		Timeout:        300 * time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proxy", TemplateID: "tpl-test", TrafficAccessToken: "traffic-token"}

	var stdout []string
	execution, err := sb.RunCode(context.Background(), "1 + 1", RunCodeOptions{
		Language: "python",
		Envs:     map[string]string{"A": "B"},
		OnStdout: func(message OutputMessage) {
			stdout = append(stdout, message.Text)
		},
	})
	if err != nil {
		t.Fatalf("RunCode: %v", err)
	}

	if gotHost != "49999-sb-proxy.cube.test" {
		t.Fatalf("Host=%q", gotHost)
	}
	if gotE2BToken != "traffic-token" || gotCubeToken != "traffic-token" {
		t.Fatalf("traffic tokens=%q/%q, want traffic-token", gotE2BToken, gotCubeToken)
	}
	assertString(t, gotPayload, "code", "1 + 1")
	assertString(t, gotPayload, "language", "python")
	assertMapString(t, gotPayload["env_vars"], "A", "B")
	if execution.Text != "ok" || execution.Logs.Stderr[0] != "err\n" || *execution.ExecutionCount != 7 {
		t.Fatalf("execution=%#v", execution)
	}
	if strings.Join(stdout, "") != "out\n" {
		t.Fatalf("stdout callback=%#v", stdout)
	}
}

func TestRunCodeUsesConfiguredProxyScheme(t *testing.T) {
	var gotScheme string
	client := NewClient(Config{
		ProxyScheme: "https",
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotScheme = req.URL.Scheme
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})}))
	sb := &Sandbox{client: client, SandboxID: "sb-scheme", Domain: "cube.test"}

	if _, err := sb.RunCode(context.Background(), "1", RunCodeOptions{}); err != nil {
		t.Fatalf("RunCode: %v", err)
	}
	if gotScheme != "https" {
		t.Fatalf("scheme=%q", gotScheme)
	}
}

// isRunningHandler routes control-plane GET /sandboxes/:id to a state JSON and
// data-plane GET /health to a fixed status. Returns the data-plane host seen.
func isRunningHandler(t *testing.T, state string, healthStatus int) (roundTripFunc, *string, *int) {
	t.Helper()
	var dataHost string
	var dataHits int
	f := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/health" {
			dataHost = req.URL.Host
			dataHits++
			return &http.Response{
				StatusCode: healthStatus,
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		body := fmt.Sprintf(`{"sandboxID":"%s","templateID":"tpl-test","state":%q}`, req.URL.Path, state)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	return f, &dataHost, &dataHits
}

func TestIsRunningTrueWhenRunningAndHealthy(t *testing.T) {
	handler, dataHost, dataHits := isRunningHandler(t, "running", http.StatusNoContent)
	client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: handler}))
	sb := &Sandbox{client: client, SandboxID: "sb-run", Domain: "cube.test"}

	ok, err := sb.IsRunning(context.Background())
	if err != nil {
		t.Fatalf("IsRunning: %v", err)
	}
	if !ok {
		t.Fatalf("IsRunning() = false, want true")
	}
	if *dataHits != 1 {
		t.Fatalf("data-plane hits = %d, want 1", *dataHits)
	}
	if *dataHost != "49983-sb-run.cube.test" {
		t.Fatalf("data host = %q, want 49983-sb-run.cube.test", *dataHost)
	}
}

func TestIsRunningPausedSkipsDataPlane(t *testing.T) {
	for _, state := range []string{"paused", "pausing"} {
		t.Run(state, func(t *testing.T) {
			handler, _, dataHits := isRunningHandler(t, state, http.StatusInternalServerError)
			client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: handler}))
			sb := &Sandbox{client: client, SandboxID: "sb-paused", Domain: "cube.test"}

			ok, err := sb.IsRunning(context.Background())
			if err != nil {
				t.Fatalf("IsRunning: %v", err)
			}
			if ok {
				t.Fatalf("IsRunning() = true, want false for %s", state)
			}
			if *dataHits != 0 {
				t.Fatalf("data-plane hits = %d, want 0 for %s", *dataHits, state)
			}
		})
	}
}

func TestIsRunningReturnsFalseOnUnavailableStatuses(t *testing.T) {
	for _, status := range []int{
		http.StatusNotFound,           // 404 deleted
		http.StatusBadGateway,         // 502 envd down
		http.StatusServiceUnavailable, // 503 pausing/paused
		http.StatusGone,               // 410 killing/killed
	} {
		status := status
		t.Run(http.StatusText(status), func(t *testing.T) {
			handler, _, _ := isRunningHandler(t, "running", status)
			client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: handler}))
			sb := &Sandbox{client: client, SandboxID: "sb-unavail", Domain: "cube.test"}

			ok, err := sb.IsRunning(context.Background())
			if err != nil {
				t.Fatalf("IsRunning: %v", err)
			}
			if ok {
				t.Fatalf("IsRunning() = true, want false on %d", status)
			}
		})
	}
}

func TestIsRunningRaisesOnServerError(t *testing.T) {
	handler, _, _ := isRunningHandler(t, "running", http.StatusInternalServerError)
	client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: handler}))
	sb := &Sandbox{client: client, SandboxID: "sb-err", Domain: "cube.test"}

	if _, err := sb.IsRunning(context.Background()); err == nil {
		t.Fatalf("IsRunning() = nil error, want error on 500")
	}
}

func TestIsRunningRaisesOnForbidden(t *testing.T) {
	handler, _, _ := isRunningHandler(t, "running", http.StatusForbidden)
	client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: handler}))
	sb := &Sandbox{client: client, SandboxID: "sb-403", Domain: "cube.test"}

	if _, err := sb.IsRunning(context.Background()); err == nil {
		t.Fatalf("IsRunning() = nil error, want error on 403")
	}
}

func TestIsRunningTransportErrorReturnsFalse(t *testing.T) {
	handler := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/health" {
			body := fmt.Sprintf(`{"sandboxID":"%s","templateID":"tpl-test","state":"running"}`, req.URL.Path)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		}
		return nil, errors.New("connection refused")
	})
	client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: handler}))
	sb := &Sandbox{client: client, SandboxID: "sb-conn", Domain: "cube.test"}

	ok, err := sb.IsRunning(context.Background())
	if err != nil {
		t.Fatalf("IsRunning() error = %v, want nil (transport error maps to false)", err)
	}
	if ok {
		t.Fatalf("IsRunning() = true, want false on transport error")
	}
}

func TestCommandsRun(t *testing.T) {
	starter := &fakeProcessStarter{
		result: &processStartResult{
			Stdout:   "hello\nworld\n",
			Stderr:   "warn\n",
			ExitCode: 0,
		},
	}
	commands := &Commands{starter: starter}

	result, err := commands.Run(context.Background(), "echo hello", CommandOptions{
		Timeout: 5 * time.Second,
		Envs:    map[string]string{"A": "B"},
		Cwd:     "/work",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if starter.payload.Process.Cmd != "/bin/bash" {
		t.Fatalf("process cmd=%q", starter.payload.Process.Cmd)
	}
	if got := strings.Join(starter.payload.Process.Args, "\x00"); got != "-l\x00-c\x00echo hello" {
		t.Fatalf("process args=%#v", starter.payload.Process.Args)
	}
	if starter.payload.Process.Envs["A"] != "B" || starter.payload.Process.Cwd != "/work" {
		t.Fatalf("process env/cwd mismatch: %#v", starter.payload.Process)
	}
	if starter.payload.Stdin == nil || *starter.payload.Stdin {
		t.Fatalf("stdin=%v, want false", starter.payload.Stdin)
	}
	if starter.opts.Timeout != 5*time.Second {
		t.Fatalf("timeout=%s", starter.opts.Timeout)
	}
	if result.Stdout != "hello\nworld\n" || result.Stderr != "warn\n" || result.ExitCode != 0 {
		t.Fatalf("result=%#v", result)
	}

	starter = &fakeProcessStarter{
		result: &processStartResult{ExitCode: 1},
	}
	result, err = (&Commands{starter: starter}).Run(context.Background(), "false", CommandOptions{})
	if err != nil {
		t.Fatalf("Run false: %v", err)
	}
	if result.ExitCode != 1 {
		t.Fatalf("exit code=%d", result.ExitCode)
	}

	starter = &fakeProcessStarter{
		result: &processStartResult{Stdout: "42\n"},
	}
	result, err = (&Commands{starter: starter}).Run(context.Background(), "echo 42", CommandOptions{})
	if err != nil {
		t.Fatalf("Run numeric stdout: %v", err)
	}
	if result.Stdout != "42\n" || result.ExitCode != 0 {
		t.Fatalf("numeric stdout result=%#v", result)
	}
}

func TestFilesRead(t *testing.T) {
	reader := &fakeFileReader{content: "file content"}
	content, err := (&Files{reader: reader}).Read(context.Background(), "/tmp/foo.txt")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if content != "file content" {
		t.Fatalf("content=%q", content)
	}
	if reader.path != "/tmp/foo.txt" {
		t.Fatalf("path=%q", reader.path)
	}

	reader = &fakeFileReader{}
	content, err = (&Files{reader: reader}).Read(context.Background(), "/tmp/empty.txt")
	if err != nil || content != "" {
		t.Fatalf("empty content=%q err=%v", content, err)
	}

	reader = &fakeFileReader{err: fmt.Errorf("failed to read /tmp/missing.txt: No such file")}
	_, err = (&Files{reader: reader}).Read(context.Background(), "/tmp/missing.txt")
	if err == nil || !strings.Contains(err.Error(), "failed to read /tmp/missing.txt: No such file") {
		t.Fatalf("expected read error, got %v", err)
	}
}

func TestCommandsRunUsesEnvdProcessStart(t *testing.T) {
	var gotHost string
	var gotPayload map[string]any
	var gotHeaders http.Header

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/process.Process/Start" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		gotHost = r.Host
		gotHeaders = r.Header.Clone()
		body, _ := io.ReadAll(r.Body)
		if len(body) < 5 {
			t.Fatalf("request body too short for a Connect envelope: %d bytes", len(body))
		}
		if body[0] != 0 {
			t.Fatalf("Connect envelope flags=%d, want 0", body[0])
		}
		if n := binary.BigEndian.Uint32(body[1:5]); int(n) != len(body)-5 {
			t.Fatalf("Connect envelope length=%d, want %d", n, len(body)-5)
		}
		if err := json.Unmarshal(body[5:], &gotPayload); err != nil {
			t.Fatalf("decode enveloped payload: %v", err)
		}
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":123}}}`))
		w.Write(connectEnvelope(0, fmt.Sprintf(`{"event":{"data":{"stdout":%q}}}`, base64.StdEncoding.EncodeToString([]byte("cmd-out\n")))))
		w.Write(connectEnvelope(0, fmt.Sprintf(`{"event":{"data":{"stderr":%q}}}`, base64.StdEncoding.EncodeToString([]byte("cmd-err\n")))))
		w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":7,"exited":true,"status":"exited"}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{
		client:             client,
		SandboxID:          "sb-proc",
		TemplateID:         "tpl-test",
		EnvdAccessToken:    "envd-token",
		TrafficAccessToken: "traffic-token",
	}

	result, err := sb.Commands().Run(context.Background(), "echo hello", CommandOptions{
		Timeout: 1500 * time.Millisecond,
		Envs:    map[string]string{"A": "B"},
		Cwd:     "/work",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if gotHost != "49983-sb-proc.cube.test" {
		t.Fatalf("Host=%q", gotHost)
	}
	if gotHeaders.Get("Content-Type") != connectContentType || gotHeaders.Get("Connect-Protocol-Version") != connectProtocolVersion {
		t.Fatalf("connect headers=%#v", gotHeaders)
	}
	if gotHeaders.Get("Connect-Content-Encoding") != "identity" {
		t.Fatalf("Connect-Content-Encoding=%q, want identity", gotHeaders.Get("Connect-Content-Encoding"))
	}
	if gotHeaders.Get("Connect-Timeout-Ms") != "1500" || gotHeaders.Get("X-Access-Token") != "envd-token" {
		t.Fatalf("headers=%#v", gotHeaders)
	}
	if gotHeaders.Get("e2b-traffic-access-token") != "traffic-token" || gotHeaders.Get("cube-traffic-access-token") != "traffic-token" {
		t.Fatalf("traffic headers=%#v", gotHeaders)
	}

	processPayload, ok := gotPayload["process"].(map[string]any)
	if !ok {
		t.Fatalf("process payload=%#v", gotPayload["process"])
	}
	assertString(t, processPayload, "cmd", "/bin/bash")
	assertString(t, processPayload, "cwd", "/work")
	args, ok := processPayload["args"].([]any)
	if !ok || len(args) != 3 || args[0] != "-l" || args[1] != "-c" || args[2] != "echo hello" {
		t.Fatalf("args=%#v", processPayload["args"])
	}
	assertMapString(t, processPayload["envs"], "A", "B")
	if gotPayload["stdin"] != false {
		t.Fatalf("stdin=%#v", gotPayload["stdin"])
	}
	if result.Stdout != "cmd-out\n" || result.Stderr != "cmd-err\n" || result.ExitCode != 7 {
		t.Fatalf("result=%#v", result)
	}
}

func TestProcessEndEventExitCode(t *testing.T) {
	i := func(v int) *int { return &v }
	cases := []struct {
		name string
		end  processEndEvent
		code int
		ok   bool
	}{
		{"explicit camelCase", processEndEvent{ExitCode: i(3), Exited: true, Status: "exit status 3"}, 3, true},
		{"explicit snake_case", processEndEvent{ExitCodeSnake: i(9), Exited: true}, 9, true},
		{"explicit zero present", processEndEvent{ExitCode: i(0), Exited: true, Status: "exit status 0"}, 0, true},
		// proto3 JSON omits a zero-valued exitCode: exit-0 arrives as status only.
		{"exit-0 status only", processEndEvent{Exited: true, Status: "exit status 0"}, 0, true},
		{"nonzero status only", processEndEvent{Exited: true, Status: "exit status 5"}, 5, true},
		{"exited flag only", processEndEvent{Exited: true}, 0, true},
		{"unparsable status but exited", processEndEvent{Exited: true, Status: "signal: killed"}, 0, true},
		{"nothing", processEndEvent{}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.end.exitCode()
			if ok != tc.ok || got != tc.code {
				t.Fatalf("exitCode()=(%d,%v), want (%d,%v)", got, ok, tc.code, tc.ok)
			}
		})
	}
}

func TestCommandsRunExitZeroStatusOnly(t *testing.T) {
	// Reproduces envd's real exit-0 end event: proto3 JSON drops the zero-valued
	// exitCode, leaving only status/exited. Commands.Run must still succeed.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/process.Process/Start" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":7}}}`))
		w.Write(connectEnvelope(0, fmt.Sprintf(`{"event":{"data":{"stdout":%q}}}`, base64.StdEncoding.EncodeToString([]byte("ok\n")))))
		w.Write(connectEnvelope(0, `{"event":{"end":{"exited":true,"status":"exit status 0"}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	result, err := sb.Commands().Run(context.Background(), "true", CommandOptions{Timeout: time.Second})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ExitCode != 0 || result.Stdout != "ok\n" {
		t.Fatalf("result=%#v", result)
	}
}

func TestFilesReadUsesEnvdHTTPFileAPI(t *testing.T) {
	var gotHost string
	var gotPath string
	var gotToken string
	var gotE2BToken string
	var gotCubeToken string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/files" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		gotHost = r.Host
		gotPath = r.URL.Query().Get("path")
		gotToken = r.Header.Get("X-Access-Token")
		gotE2BToken = r.Header.Get("e2b-traffic-access-token")
		gotCubeToken = r.Header.Get("cube-traffic-access-token")
		fmt.Fprint(w, "file content")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{
		client:             client,
		SandboxID:          "sb-files",
		TemplateID:         "tpl-test",
		EnvdAccessToken:    "envd-token",
		TrafficAccessToken: "traffic-token",
	}

	content, err := sb.Files().Read(context.Background(), "/tmp/foo bar.txt")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if content != "file content" {
		t.Fatalf("content=%q", content)
	}
	if gotHost != "49983-sb-files.cube.test" || gotPath != "/tmp/foo bar.txt" || gotToken != "envd-token" {
		t.Fatalf("host/path/token=%q/%q/%q", gotHost, gotPath, gotToken)
	}
	if gotE2BToken != "traffic-token" || gotCubeToken != "traffic-token" {
		t.Fatalf("traffic tokens=%q/%q, want traffic-token", gotE2BToken, gotCubeToken)
	}
}

func TestFilesReadBytesPreservesBinary(t *testing.T) {
	png := []byte{0x89, 0x50, 0x4e, 0x47}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/files" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		w.Write(png)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-bin", TemplateID: "tpl-test"}

	got, err := sb.Files().ReadBytes(context.Background(), "/tmp/x.png")
	if err != nil {
		t.Fatalf("ReadBytes: %v", err)
	}
	if !bytes.Equal(got, png) {
		t.Fatalf("got=%x want=%x", got, png)
	}

	stream, err := sb.Files().ReadStream(context.Background(), "/tmp/x.png")
	if err != nil {
		t.Fatalf("ReadStream: %v", err)
	}
	defer stream.Close()
	streamed, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(streamed, png) {
		t.Fatalf("streamed=%x want=%x", streamed, png)
	}

	// Go strings hold arbitrary bytes (unlike JS/Python UTF-8 text paths), so
	// Read still round-trips binary. ReadBytes is the e2b format=bytes surface
	// for callers that want an explicit []byte API.
	textContent, err := sb.Files().Read(context.Background(), "/tmp/x.png")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal([]byte(textContent), png) {
		t.Fatalf("Read round-trip=%x want=%x", []byte(textContent), png)
	}
}

func TestFilesReadReturnsEnvdFileError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"file not found"}`, http.StatusNotFound)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-files", TemplateID: "tpl-test"}

	_, err := sb.Files().Read(context.Background(), "/tmp/missing.txt")
	if err == nil || !strings.Contains(err.Error(), "failed to read /tmp/missing.txt") || !strings.Contains(err.Error(), "file not found") {
		t.Fatalf("error=%v", err)
	}
	if errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("file read 404 should not be classified as sandbox not found: %v", err)
	}
}

type fakeRunner struct {
	code            string
	opts            RunCodeOptions
	stdoutCallbacks []string
	execution       *Execution
	err             error
}

func (r *fakeRunner) RunCode(_ context.Context, code string, opts RunCodeOptions) (*Execution, error) {
	r.code = code
	r.opts = opts
	for _, text := range r.stdoutCallbacks {
		if opts.OnStdout != nil {
			opts.OnStdout(OutputMessage{Text: text})
		}
	}
	if r.execution == nil {
		r.execution = &Execution{}
	}
	return r.execution, r.err
}

type fakeProcessStarter struct {
	payload processStartRequest
	opts    CommandOptions
	result  *processStartResult
	err     error
}

func (s *fakeProcessStarter) startProcess(_ context.Context, payload processStartRequest, opts CommandOptions) (*processStartResult, error) {
	s.payload = payload
	s.opts = opts
	if s.result == nil {
		s.result = &processStartResult{}
	}
	return s.result, s.err
}

type fakeFileReader struct {
	path    string
	user    string
	content string
	raw     []byte
	err     error
}

func (r *fakeFileReader) readFile(ctx context.Context, path string, options ...fileRequestOption) (string, error) {
	raw, err := r.readFileBytes(ctx, path, options...)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (r *fakeFileReader) readFileBytes(_ context.Context, path string, options ...fileRequestOption) ([]byte, error) {
	r.path = path
	opts := resolveFileRequestOptions(options...)
	r.user = opts.user
	if r.err != nil {
		return nil, r.err
	}
	if r.raw != nil {
		return append([]byte(nil), r.raw...), nil
	}
	return []byte(r.content), nil
}

func (r *fakeFileReader) openFileStream(ctx context.Context, path string, options ...fileRequestOption) (io.ReadCloser, error) {
	raw, err := r.readFileBytes(ctx, path, options...)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func connectEnvelope(flags byte, payload string) []byte {
	frame := make([]byte, 5+len(payload))
	frame[0] = flags
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	return frame
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"CUBE_API_URL",
		"CUBE_API_KEY",
		"CUBE_TEMPLATE_ID",
		"CUBE_PROXY_NODE_IP",
		"CUBE_PROXY_PORT_HTTP",
		"CUBE_PROXY_SCHEME",
		"CUBE_SANDBOX_DOMAIN",
		"CUBE_TIMEOUT",
		"CUBE_REQUEST_TIMEOUT",
		"E2B_API_URL",
		"E2B_API_KEY",
	} {
		t.Setenv(key, "")
	}
}

func sandboxJSON(sandboxID, templateID string) string {
	return fmt.Sprintf(`{"sandboxID":%q,"templateID":%q,"clientID":"client-1","envdVersion":"0.0.1","domain":"cube.app"}`, sandboxID, templateID)
}

// sandboxField renders the `"sandbox":{...}` fragment inside one element of a
// server-side fork response array.
func sandboxField(sandboxID string) string {
	return `"sandbox":` + sandboxJSON(sandboxID, "tpl-test")
}

func sandboxInfoJSON(sandboxID, state string) string {
	return fmt.Sprintf(`{"sandboxID":%q,"templateID":"tpl-test","clientID":"client-1","startedAt":"2026-05-14T00:00:00Z","endAt":"2026-05-14T01:00:00Z","envdVersion":"0.0.1","domain":"cube.app","cpuCount":2,"memoryMB":512,"state":%q}`, sandboxID, state)
}

func TestSandboxInfoEndAtOmitted(t *testing.T) {
	const payload = `{"sandboxID":"sb-1","templateID":"tpl-1","clientID":"c-1","startedAt":"2026-05-14T00:00:00Z","envdVersion":"0.0.1","cpuCount":2,"memoryMB":512,"state":"running"}`

	var info SandboxInfo
	if err := json.Unmarshal([]byte(payload), &info); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if info.EndAt != nil {
		t.Fatalf("EndAt=%#v, want nil when API omits endAt", info.EndAt)
	}
}

func TestSandboxInfoEndAtPresent(t *testing.T) {
	const payload = `{"sandboxID":"sb-1","templateID":"tpl-1","clientID":"c-1","startedAt":"2026-05-14T00:00:00Z","endAt":"2026-05-14T01:00:00Z","envdVersion":"0.0.1","cpuCount":2,"memoryMB":512,"state":"running"}`

	var info SandboxInfo
	if err := json.Unmarshal([]byte(payload), &info); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if info.EndAt == nil {
		t.Fatal("EndAt=nil, want non-nil when API includes endAt")
	}
	want := time.Date(2026, 5, 14, 1, 0, 0, 0, time.UTC)
	if !info.EndAt.Equal(want) {
		t.Fatalf("EndAt=%v want %v", info.EndAt, want)
	}
}

func TestGetInfoDecodesVolumeMounts(t *testing.T) {
	const sandboxID = "sb-mount-1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/sandboxes/"+sandboxID {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"sandboxID":"sb-mount-1","templateID":"tpl-test","clientID":"client-1","startedAt":"2026-05-14T00:00:00Z","endAt":"2026-05-14T01:00:00Z","envdVersion":"0.0.1","domain":"cube.app","cpuCount":2,"memoryMB":512,"state":"running","volumeMounts":[{"name":"hostdir-0","path":"/mnt/data","readOnly":true}]}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test"})
	sb := &Sandbox{client: client, SandboxID: sandboxID}
	info, err := sb.GetInfo(context.Background())
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if len(info.VolumeMounts) != 1 {
		t.Fatalf("VolumeMounts=%#v want len 1", info.VolumeMounts)
	}
	mount := info.VolumeMounts[0]
	if mount.Name != "hostdir-0" || mount.Path != "/mnt/data" {
		t.Fatalf("mount=%#v", mount)
	}
	if !mount.ReadOnly {
		t.Fatalf("ReadOnly=%v want true", mount.ReadOnly)
	}
}

func TestGetInfoDecodesCPUMilli(t *testing.T) {
	const sandboxID = "sb-subcore"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sandboxID":"sb-subcore","templateID":"tpl-test","clientID":"c-1","startedAt":"2026-05-14T00:00:00Z","envdVersion":"0.0.1","cpuCount":0,"cpuMilli":500,"memoryMB":512,"state":"running"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test"})
	sb := &Sandbox{client: client, SandboxID: sandboxID}
	info, err := sb.GetInfo(context.Background())
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.CPUCount != 0 {
		t.Errorf("CPUCount = %d, want 0 (sub-core truncates)", info.CPUCount)
	}
	if info.CPUMilli == nil {
		t.Fatalf("CPUMilli is nil, want pointer to 500")
	}
	if *info.CPUMilli != 500 {
		t.Errorf("CPUMilli = %d, want 500", *info.CPUMilli)
	}
}

func TestListDecodesVolumeMounts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/sandboxes" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `[{"sandboxID":"sb-mount-1","templateID":"tpl-test","clientID":"client-1","startedAt":"2026-05-14T00:00:00Z","endAt":"2026-05-14T01:00:00Z","envdVersion":"0.0.1","domain":"cube.app","cpuCount":2,"memoryMB":512,"state":"running","volumeMounts":[{"name":"hostdir-0","path":"/mnt/data","readOnly":true}]}]`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test"})
	list, err := client.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || len(list[0].VolumeMounts) != 1 {
		t.Fatalf("List=%#v", list)
	}
	if list[0].VolumeMounts[0].Path != "/mnt/data" {
		t.Fatalf("mount=%#v", list[0].VolumeMounts[0])
	}
}

func serverHostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	host, portString, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	var port int
	if _, err := fmt.Sscanf(portString, "%d", &port); err != nil {
		t.Fatalf("parse port: %v", err)
	}
	return host, port
}

func assertString(t *testing.T, values map[string]any, key, want string) {
	t.Helper()
	if values[key] != want {
		t.Fatalf("%s=%#v, want %q", key, values[key], want)
	}
}

func assertNumber(t *testing.T, values map[string]any, key string, want float64) {
	t.Helper()
	if values[key] != want {
		t.Fatalf("%s=%#v, want %v", key, values[key], want)
	}
}

func assertMapString(t *testing.T, value any, key, want string) {
	t.Helper()
	values, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value=%#v, want map", value)
	}
	if values[key] != want {
		t.Fatalf("%s=%#v, want %q", key, values[key], want)
	}
}

func assertStringSlice(t *testing.T, value any, want []string) {
	t.Helper()
	raw, ok := value.([]any)
	if !ok {
		t.Fatalf("value=%#v, want slice", value)
	}
	got := make([]string, 0, len(raw))
	for _, item := range raw {
		got = append(got, item.(string))
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("slice=%#v, want %#v", got, want)
	}
}

func TestFilesListUsesEnvdFilesystemRPC(t *testing.T) {
	var gotHost, gotPath, gotCT string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/filesystem.Filesystem/ListDir" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		gotHost = r.Host
		gotPath = r.URL.Path
		gotCT = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"entries":[{"name":"a.txt","type":"FILE_TYPE_FILE","path":"/tmp/a.txt","size":"10","mode":420,"permissions":"-rw-r--r--","owner":"root","group":"root","modifiedTime":"2026-06-30T00:00:00Z"}]}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs", EnvdAccessToken: "tok"}

	entries, err := sb.Files().List(context.Background(), "/tmp")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "a.txt" || entries[0].Size != 10 || entries[0].IsDir() {
		t.Fatalf("entries=%#v", entries)
	}
	if gotHost != "49983-sb-fs.cube.test" || gotPath != "/filesystem.Filesystem/ListDir" || gotCT != "application/json" {
		t.Fatalf("host/path/ct=%q/%q/%q", gotHost, gotPath, gotCT)
	}
}

func TestFilesListReturnsEmptySliceForEmptyDir(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	entries, err := sb.Files().List(context.Background(), "/empty")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if entries == nil || len(entries) != 0 {
		t.Fatalf("entries=%#v, want empty non-nil slice", entries)
	}
}

func TestFilesMisrouted200HTMLReturnsRoutingDiagnostic(t *testing.T) {
	for _, contentType := range []string{"text/html; charset=utf-8", "text/plain"} {
		t.Run(contentType, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				fmt.Fprint(w, "<!DOCTYPE html><html><body>Portal</body></html>")
			}))
			defer server.Close()

			host, port := serverHostPort(t, server.URL)
			client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
			sb := &Sandbox{client: client, SandboxID: "sb-fs"}

			removeErr := sb.Files().Remove(context.Background(), "/x")
			_, listErr := sb.Files().List(context.Background(), "/x")
			for method, err := range map[string]error{"Remove": removeErr, "ListDir": listErr} {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != 0 {
					t.Fatalf("%s: err=%v, want *APIError without an HTTP error status", method, err)
				}
				if !strings.Contains(err.Error(), method) || !strings.Contains(err.Error(), "CUBE_PROXY_NODE_IP") {
					t.Fatalf("%s: err=%v, want method and routing hint", method, err)
				}
			}
		})
	}
}

func TestFilesListMisrouted404HTMLReturnsRoutingDiagnostic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<html><body>404 page not found</body></html>")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	_, err := sb.Files().List(context.Background(), "/x")
	if err == nil {
		t.Fatal("List with misrouted 404 HTML returned nil error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err=%v, want *APIError", err)
	}
	var nfe *NotFoundError
	if errors.As(err, &nfe) {
		t.Fatalf("err=%v, should not be NotFoundError", err)
	}
	if !strings.Contains(err.Error(), "CUBE_PROXY_NODE_IP") {
		t.Fatalf("err=%v, want routing hint", err)
	}
	if !strings.Contains(err.Error(), "ListDir") {
		t.Fatalf("err=%v, want method attribution", err)
	}
}

func TestFilesExistsMisrouted404HTMLReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<html><body>404 page not found</body></html>")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	exists, err := sb.Files().Exists(context.Background(), "/x")
	if err == nil {
		t.Fatal("Exists with misrouted 404 HTML returned nil error (silent false)")
	}
	if exists {
		t.Fatal("Exists=true on misrouted page")
	}
}

func TestFilesExistsGenuineJSON404StillNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"code":"not_found","message":"no such file"}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	exists, err := sb.Files().Exists(context.Background(), "/x")
	if err != nil {
		t.Fatalf("Exists with genuine JSON 404 returned error: %v", err)
	}
	if exists {
		t.Fatal("Exists=true for missing file")
	}
}

func TestFilesStatReturnsFileEntry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/filesystem.Filesystem/Stat" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["path"] != "/tmp/f.txt" {
			t.Fatalf("path=%q", body["path"])
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"entry":{"name":"f.txt","type":"FILE_TYPE_FILE","path":"/tmp/f.txt","size":"42","mode":420,"permissions":"-rw-r--r--","owner":"user","group":"user","modifiedTime":"2026-06-30T00:00:00Z"}}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	entry, err := sb.Files().Stat(context.Background(), "/tmp/f.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if entry.Name != "f.txt" || entry.Size != 42 || entry.Owner != "user" || entry.IsDir() {
		t.Fatalf("entry=%#v", entry)
	}
}

func TestFilesExistsReturnsTrueForExistingFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"entry":{"name":"x","type":"FILE_TYPE_FILE","path":"/x","size":"1","mode":420}}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	exists, err := sb.Files().Exists(context.Background(), "/x")
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
}

func TestFilesExistsReturnsFalseOn404(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"code":"not_found","message":"file not found: no such file or directory"}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	exists, err := sb.Files().Exists(context.Background(), "/missing")
	if err != nil || exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
}

func TestFilesRemoveCallsEnvdRemove(t *testing.T) {
	var gotBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/filesystem.Filesystem/Remove" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	if err := sb.Files().Remove(context.Background(), "/tmp/gone.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if gotBody["path"] != "/tmp/gone.txt" {
		t.Fatalf("path=%q", gotBody["path"])
	}
}

func TestFilesRenameCallsEnvdMove(t *testing.T) {
	var gotBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/filesystem.Filesystem/Move" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"entry":{"name":"b.txt","type":"FILE_TYPE_FILE","path":"/tmp/b.txt","size":"5","mode":420}}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	entry, err := sb.Files().Rename(context.Background(), "/tmp/a.txt", "/tmp/b.txt")
	if err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if entry.Name != "b.txt" || entry.Path != "/tmp/b.txt" {
		t.Fatalf("entry=%#v", entry)
	}
	if gotBody["source"] != "/tmp/a.txt" || gotBody["destination"] != "/tmp/b.txt" {
		t.Fatalf("body=%#v", gotBody)
	}
}

func TestFilesMakeDirCallsEnvdMakeDir(t *testing.T) {
	var gotBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/filesystem.Filesystem/MakeDir" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"entry":{"name":"newdir","type":"FILE_TYPE_DIRECTORY","path":"/tmp/newdir","size":"4096","mode":493,"permissions":"drwxr-xr-x"}}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	entry, err := sb.Files().MakeDir(context.Background(), "/tmp/newdir")
	if err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if entry.Name != "newdir" || !entry.IsDir() || entry.Size != 4096 {
		t.Fatalf("entry=%#v", entry)
	}
	if gotBody["path"] != "/tmp/newdir" {
		t.Fatalf("path=%q", gotBody["path"])
	}
}

func TestFilesWriteFilesUploadsMultiple(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Query().Get("path"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	n, err := sb.Files().WriteFiles(context.Background(), []WriteEntry{
		{Path: "/tmp/a.txt", Data: []byte("aaa")},
		{Path: "/tmp/b.txt", Data: []byte("bbb")},
		{Path: "/tmp/c.txt", Data: []byte("ccc")},
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	if n != 3 {
		t.Fatalf("wrote %d, want 3", n)
	}
	if len(paths) != 3 || paths[0] != "/tmp/a.txt" || paths[1] != "/tmp/b.txt" || paths[2] != "/tmp/c.txt" {
		t.Fatalf("paths=%v", paths)
	}
}

func TestFilesWriteFilesStopsOnError(t *testing.T) {
	var fileCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		if path == "/tmp/b.txt" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"disk full"}`)
			return
		}
		fileCount++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	n, err := sb.Files().WriteFiles(context.Background(), []WriteEntry{
		{Path: "/tmp/a.txt", Data: []byte("ok")},
		{Path: "/tmp/b.txt", Data: []byte("fail")},
		{Path: "/tmp/c.txt", Data: []byte("skip")},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if n != 1 {
		t.Fatalf("wrote %d, want 1", n)
	}
	if fileCount != 1 {
		t.Fatalf("successful uploads=%d, want 1", fileCount)
	}
}

func connectFrame(flags byte, payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	buf[0] = flags
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)
	return buf
}

func TestFilesWatchDirReceivesEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/filesystem.Filesystem/WatchDir" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		if r.Header.Get("Content-Type") != connectContentType {
			t.Fatalf("content-type=%s", r.Header.Get("Content-Type"))
		}

		w.Header().Set("Content-Type", connectContentType)
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("ResponseWriter is not a Flusher")
		}

		frames := [][]byte{
			connectFrame(0, []byte(`{"start":{}}`)),
			connectFrame(0, []byte(`{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_CREATE"}}`)),
			connectFrame(0, []byte(`{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_WRITE"}}`)),
			connectFrame(0, []byte(`{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_REMOVE"}}`)),
		}
		for _, f := range frames {
			w.Write(f)
			flusher.Flush()
		}
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: 5 * time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	watcher, err := sb.Files().WatchDir(context.Background(), "/tmp/test")
	if err != nil {
		t.Fatalf("WatchDir: %v", err)
	}
	defer watcher.Close()

	var events []WatchEvent
	for evt := range watcher.Events {
		events = append(events, evt)
	}

	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}
	if events[0].Name != "a.txt" || events[0].Type != "EVENT_TYPE_CREATE" {
		t.Fatalf("event[0]=%+v", events[0])
	}
	if events[1].Type != "EVENT_TYPE_WRITE" {
		t.Fatalf("event[1]=%+v", events[1])
	}
	if events[2].Type != "EVENT_TYPE_REMOVE" {
		t.Fatalf("event[2]=%+v", events[2])
	}
}

func TestFilesWatchDirErrorFromServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", connectContentType)
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		w.Write(connectFrame(0, []byte(`{"error":{"code":"not_found","message":"path not found"}}`)))
		flusher.Flush()
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: 5 * time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}

	watcher, err := sb.Files().WatchDir(context.Background(), "/nonexistent")
	if err != nil {
		t.Fatalf("WatchDir: %v", err)
	}
	defer watcher.Close()

	for range watcher.Events {
		t.Fatal("should not receive events")
	}

	select {
	case err := <-watcher.Errors:
		if err == nil || !strings.Contains(err.Error(), "path not found") {
			t.Fatalf("expected not_found error, got: %v", err)
		}
	default:
		t.Fatal("expected error on Errors channel")
	}
}

type trackingReadCloser struct {
	io.Reader
	closeCount int32
}

func (t *trackingReadCloser) Close() error {
	atomic.AddInt32(&t.closeCount, 1)
	return nil
}

func TestWatcherClosesBodyExactlyOnce(t *testing.T) {
	body := &trackingReadCloser{
		Reader: bytes.NewReader(connectEnvelope(connectEndStreamFlag, `{}`)),
	}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan WatchEvent, 64)
	errs := make(chan error, 1)
	w := &Watcher{
		Events: events,
		Errors: errs,
		events: events,
		errs:   errs,
		ctx:    ctx,
		cancel: cancel,
		body:   body,
	}

	w.readLoop()

	// After readLoop exits on natural stream end, Close() should be a no-op
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if count := atomic.LoadInt32(&body.closeCount); count != 1 {
		t.Fatalf("expected body to be closed exactly once, got %d", count)
	}
}

func TestWatcherConcurrentClose(t *testing.T) {
	pr, pw := io.Pipe()
	body := &trackingReadCloser{
		Reader: pr,
	}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan WatchEvent, 64)
	errs := make(chan error, 1)
	w := &Watcher{
		Events: events,
		Errors: errs,
		events: events,
		errs:   errs,
		ctx:    ctx,
		cancel: cancel,
		body:   body,
	}

	go w.readLoop()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.Close()
		}()
	}

	_ = pw.Close()
	wg.Wait()

	if count := atomic.LoadInt32(&body.closeCount); count != 1 {
		t.Fatalf("expected body to be closed exactly once under concurrent Close(), got %d", count)
	}
}

type errCloser struct {
	io.Reader
	err error
}

func (e *errCloser) Close() error {
	return e.err
}

func TestWatcherCloseErrorPreserved(t *testing.T) {
	expectedErr := errors.New("underlying close failed")
	body := &errCloser{
		Reader: bytes.NewReader(connectEnvelope(connectEndStreamFlag, `{}`)),
		err:    expectedErr,
	}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan WatchEvent, 64)
	errs := make(chan error, 1)
	w := &Watcher{
		Events: events,
		Errors: errs,
		events: events,
		errs:   errs,
		ctx:    ctx,
		cancel: cancel,
		body:   body,
	}

	w.readLoop()

	// Both first Close() and subsequent Close() calls should reliably return the captured closeErr
	if err := w.Close(); !errors.Is(err, expectedErr) {
		t.Fatalf("expected %v, got %v", expectedErr, err)
	}
	if err := w.Close(); !errors.Is(err, expectedErr) {
		t.Fatalf("expected subsequent Close() to preserve %v, got %v", expectedErr, err)
	}
}

func TestFilesWatchDirConcurrentCloseLiveServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", connectContentType)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		w.Write(connectFrame(0, []byte(`{"start":{}}`)))
		flusher.Flush()

		// Stream events until client disconnects
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = w.Write(connectFrame(0, []byte(`{"filesystem":{"name":"x.txt","type":"EVENT_TYPE_CREATE"}}`)))
				flusher.Flush()
			}
		}
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: 5 * time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-fs-concurrent"}

	watcher, err := sb.Files().WatchDir(context.Background(), "/tmp")
	if err != nil {
		t.Fatalf("WatchDir: %v", err)
	}

	// Consume at least 1 event to ensure stream is active
	<-watcher.Events

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = watcher.Close()
		}()
	}

	wg.Wait()

	// Drain remaining events safely
	for range watcher.Events {
	}
}

func TestBuildTemplateForwardsCreateFromImageOptions(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/templates" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"jobID":"job-1","templateID":"tpl-1","status":"accepted","phase":"","progress":0}`)
	}))
	defer server.Close()

	probePort := uint16(8080)
	cpu := uint32(2000)
	memory := uint32(2048)
	maxCPU := uint32(8000)
	maxMemory := uint32(4096)
	allowInternet := true
	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	_, err := client.BuildTemplate(context.Background(), BuildTemplateOptions{
		Image:               "registry.example.com/app:latest",
		WritableLayerSize:   "20Gi",
		ExposedPorts:        []uint16{8080},
		ProbePort:           &probePort,
		ProbePath:           "/health",
		CPU:                 &cpu,
		Memory:              &memory,
		MaxCPU:              &maxCPU,
		MaxMemory:           &maxMemory,
		Env:                 map[string]string{"A": "1"},
		AllowInternetAccess: &allowInternet,
		NetworkType:         "tap",
		Nodes:               []string{"node-a", "10.0.0.12"},
		RegistryUsername:    "pull-user",
		RegistryPassword:    "pull-pass",
		Command:             []string{"/bin/sh", "-c"},
		Args:                []string{"sleep infinity"},
		DNS:                 []string{"8.8.8.8", "1.1.1.1"},
		Hosts: []TemplateHost{{
			IP:        "10.0.0.8",
			Hostnames: []string{"registry.internal"},
		}},
		AllowOut: []string{"172.67.0.0/16"},
		DenyOut:  []string{"10.0.0.0/8"},
		Backend:  "jfs",
		User:     "1000:1000",
	})
	if err != nil {
		t.Fatalf("BuildTemplate returned error: %v", err)
	}

	assertString(t, got, "image", "registry.example.com/app:latest")
	assertString(t, got, "writableLayerSize", "20Gi")
	assertString(t, got, "networkType", "tap")
	assertString(t, got, "backend", "jfs")
	assertString(t, got, "user", "1000:1000")
	assertString(t, got, "registryUsername", "pull-user")
	assertString(t, got, "registryPassword", "pull-pass")
	assertString(t, got, "probePath", "/health")
	assertNumber(t, got, "probePort", 8080)
	assertNumber(t, got, "cpu", 2000)
	assertNumber(t, got, "memory", 2048)
	assertNumber(t, got, "maxCpu", 8000)
	assertNumber(t, got, "maxMemory", 4096)
	assertStringSlice(t, got["nodes"], []string{"node-a", "10.0.0.12"})
	assertStringSlice(t, got["command"], []string{"/bin/sh", "-c"})
	assertStringSlice(t, got["args"], []string{"sleep infinity"})
	assertStringSlice(t, got["dns"], []string{"8.8.8.8", "1.1.1.1"})
	hosts, ok := got["hosts"].([]any)
	if !ok || len(hosts) != 1 {
		t.Fatalf("hosts=%#v", got["hosts"])
	}
	host, ok := hosts[0].(map[string]any)
	if !ok {
		t.Fatalf("hosts[0]=%#v", hosts[0])
	}
	if host["ip"] != "10.0.0.8" {
		t.Fatalf("hosts[0].ip=%#v", host["ip"])
	}
	assertStringSlice(t, host["hostnames"], []string{"registry.internal"})
	assertStringSlice(t, got["allowOut"], []string{"172.67.0.0/16"})
	assertStringSlice(t, got["denyOut"], []string{"10.0.0.0/8"})
	assertStringSlice(t, got["env"], []string{"A=1"})
	if got["allowInternetAccess"] != true {
		t.Fatalf("allowInternetAccess=%#v, want true", got["allowInternetAccess"])
	}
}

func TestBuildTemplateRequiresImage(t *testing.T) {
	client := NewClient(Config{APIURL: "http://example.com", Timeout: 300 * time.Second})
	if _, err := client.BuildTemplate(context.Background(), BuildTemplateOptions{}); err == nil {
		t.Fatal("BuildTemplate without image returned nil error")
	}
}

func TestBuildTemplateOmitsBackendWhenBlank(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"jobID":"job-1","templateID":"tpl-1","status":"accepted"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	if _, err := client.BuildTemplate(context.Background(), BuildTemplateOptions{
		Image:   "python:3.11-slim",
		Backend: "   ",
	}); err != nil {
		t.Fatalf("BuildTemplate returned error: %v", err)
	}
	if _, ok := got["backend"]; ok {
		t.Fatalf("blank backend must be omitted, got %#v", got["backend"])
	}
	if _, ok := got["user"]; ok {
		t.Fatalf("empty user must be omitted, got %#v", got["user"])
	}
}

func TestGetTemplateParsesOptionalEnvdVersion(t *testing.T) {
	for _, version := range []string{"0.5.11", ""} {
		t.Run("version="+version, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				response := map[string]string{"templateID": "tpl-envd", "status": "READY"}
				if version != "" {
					response["envdVersion"] = version
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(response)
			}))
			defer server.Close()
			client := NewClient(Config{APIURL: server.URL})
			info, err := client.GetTemplate(context.Background(), "tpl-envd")
			if err != nil {
				t.Fatal(err)
			}
			if info.EnvdVersion != version {
				t.Fatalf("EnvdVersion=%q, want %q", info.EnvdVersion, version)
			}
		})
	}
}

func TestGetTemplateParsesNetworkFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/templates/tpl-network" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"templateID":"tpl-network",
			"status":"READY",
			"networkType":"tap",
			"allowInternetAccess":false,
			"createRequest":{
				"network_type":"tap",
				"cubevs_context":{"allowOut":["172.67.0.0/16"],"denyOut":["10.0.0.0/8"]}
			}
		}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	info, err := client.GetTemplate(context.Background(), "tpl-network")
	if err != nil {
		t.Fatalf("GetTemplate returned error: %v", err)
	}
	if info.TemplateID != "tpl-network" {
		t.Fatalf("TemplateID=%q, want tpl-network", info.TemplateID)
	}
	if info.NetworkType != "tap" {
		t.Fatalf("NetworkType=%q, want tap", info.NetworkType)
	}
	if info.AllowInternetAccess == nil || *info.AllowInternetAccess {
		t.Fatalf("AllowInternetAccess=%#v, want false", info.AllowInternetAccess)
	}
}

func TestBuildTemplateForwardsName(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/templates" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"jobID":"job-name","templateID":"tpl-name","status":"accepted"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	if _, err := client.BuildTemplate(context.Background(), BuildTemplateOptions{
		Image: "python:3.11-slim",
		Name:  "my-alias",
	}); err != nil {
		t.Fatalf("BuildTemplate returned error: %v", err)
	}
	assertString(t, got, "name", "my-alias")
	assertString(t, got, "image", "python:3.11-slim")
}

func TestBuildTemplateOmitsNameWhenBlank(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"jobID":"j","templateID":"t","status":"accepted"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	if _, err := client.BuildTemplate(context.Background(), BuildTemplateOptions{
		Image: "python:3.11-slim",
		Name:  "   ",
	}); err != nil {
		t.Fatalf("BuildTemplate returned error: %v", err)
	}
	if _, ok := got["name"]; ok {
		t.Fatalf("name should be omitted when blank: %#v", got)
	}
}

func TestGetTemplateDerivesNameFromAliases(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/templates/tpl-alias" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"templateID":"tpl-alias",
			"aliases":["my-alias"],
			"status":"READY"
		}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	info, err := client.GetTemplate(context.Background(), "tpl-alias")
	if err != nil {
		t.Fatalf("GetTemplate returned error: %v", err)
	}
	if info.Name != "my-alias" {
		t.Fatalf("Name=%q, want my-alias", info.Name)
	}
}

func TestGetTemplateFallsBackToFirstAliasForName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"templateID":"tpl-fb","aliases":["fallback-alias"],"status":"READY"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	info, err := client.GetTemplate(context.Background(), "tpl-fb")
	if err != nil {
		t.Fatalf("GetTemplate returned error: %v", err)
	}
	if info.Name != "fallback-alias" {
		t.Fatalf("Name=%q, want fallback-alias (from aliases[0])", info.Name)
	}
}

func TestSetTemplateAliasForwardsPutAndParsesResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/templates/tpl-1/alias" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["alias"] != "my-alias" {
			t.Fatalf("alias=%v, want my-alias", body["alias"])
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"templateID":"tpl-1","aliases":["my-alias"],"status":"READY"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	info, err := client.SetTemplateAlias(context.Background(), "tpl-1", "my-alias")
	if err != nil {
		t.Fatalf("SetTemplateAlias returned error: %v", err)
	}
	if info.TemplateID != "tpl-1" {
		t.Fatalf("TemplateID=%q, want tpl-1", info.TemplateID)
	}
	if info.Name != "my-alias" {
		t.Fatalf("Name=%q, want my-alias", info.Name)
	}
}

func TestSetTemplateAliasClearSendsEmptyAlias(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Fatalf("method=%s, want PUT", r.Method)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["alias"] != "" {
			t.Fatalf("alias=%v, want empty", body["alias"])
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"templateID":"tpl-1","aliases":[],"status":"READY"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	info, err := client.SetTemplateAlias(context.Background(), "tpl-1", "")
	if err != nil {
		t.Fatalf("SetTemplateAlias returned error: %v", err)
	}
	if info.Name != "" {
		t.Fatalf("Name=%q, want empty", info.Name)
	}
}

// ── SetTimeout ─────────────────────────────────────────────────────────────

func TestSetTimeoutWireValues(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    int
	}{
		{"positive", 120 * time.Second, 120},
		{"zero", 0, 0},
		{"never_timeout", NeverTimeout, -1},
		{"sub_second_rounds_up", 500 * time.Millisecond, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("method=%s, want POST", r.Method)
				}
				expectedPath := "/sandboxes/" + testSandboxID + "/timeout"
				if r.URL.Path != expectedPath {
					t.Errorf("path=%s, want %s", r.URL.Path, expectedPath)
				}
				json.NewDecoder(r.Body).Decode(&got)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()

			client := NewClient(Config{APIURL: server.URL})
			sb := &Sandbox{client: client, SandboxID: testSandboxID}
			ctx := context.Background()

			if err := sb.SetTimeout(ctx, tt.timeout); err != nil {
				t.Fatalf("SetTimeout: %v", err)
			}
			assertNumber(t, got, "timeout", float64(tt.want))
		})
	}
}

func TestAttachVolumeWire(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method=%s, want POST", r.Method)
		}
		expectedPath := "/sandboxes/" + testSandboxID + "/volumes"
		if r.URL.Path != expectedPath {
			t.Errorf("path=%s, want %s", r.URL.Path, expectedPath)
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	if err := sb.AttachVolume(context.Background(), "vol-1", "/data/vol", true); err != nil {
		t.Fatalf("AttachVolume: %v", err)
	}
	if got["volumeID"] != "vol-1" || got["path"] != "/data/vol" || got["readOnly"] != true {
		t.Fatalf("body=%v", got)
	}
}

func TestAttachVolumeRejectsBadVolumeID(t *testing.T) {
	sb := &Sandbox{client: NewClient(Config{APIURL: "http://127.0.0.1"}), SandboxID: testSandboxID}
	if err := sb.AttachVolume(context.Background(), "..", "/data/vol", false); err == nil {
		t.Fatal("AttachVolume(..) should return an error")
	}
}

func TestAttachVolumeRejectsRoot(t *testing.T) {
	sb := &Sandbox{client: NewClient(Config{APIURL: "http://127.0.0.1"}), SandboxID: testSandboxID}
	if err := sb.AttachVolume(context.Background(), "vol-1", "/", false); err == nil {
		t.Fatal("AttachVolume(/) should return an error")
	}
}

func TestSetTimeoutRejectsInvalidNegative(t *testing.T) {
	client := NewClient(Config{APIURL: "http://unreachable"})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}

	err := sb.SetTimeout(context.Background(), -5*time.Second)
	if err == nil {
		t.Fatal("SetTimeout(-5s) should return an error")
	}
	if !strings.Contains(err.Error(), "NeverTimeout") && !strings.Contains(err.Error(), "-1") {
		t.Fatalf("error should mention NeverTimeout/-1, got: %v", err)
	}
}

func TestSetTimeoutContextCancelled(t *testing.T) {
	client := NewClient(Config{APIURL: "http://unreachable"})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := sb.SetTimeout(ctx, 60*time.Second)
	if err == nil {
		t.Fatal("SetTimeout with cancelled context returned nil error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
}

func TestSetTimeoutNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"sandbox not found"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL})
	sb := &Sandbox{client: client, SandboxID: "sb-nonexistent"}
	ctx := context.Background()

	err := sb.SetTimeout(ctx, 60*time.Second)
	if err == nil {
		t.Fatal("SetTimeout for missing sandbox returned nil error")
	}
	if !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("err=%v, want ErrSandboxNotFound", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err=%v, want *APIError", err)
	}
}

func TestSetTimeoutServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message":"internal error"}`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}

	err := sb.SetTimeout(context.Background(), 60*time.Second)
	if err == nil {
		t.Fatal("SetTimeout for 500 returned nil error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err=%v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("StatusCode=%d, want 500", apiErr.StatusCode)
	}
}

func TestCommandsRunHTMLResponseDiagnostic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "<!DOCTYPE html><html><body>Welcome to Web UI</body></html>")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	_, err := sb.Commands().Run(context.Background(), "echo hello", CommandOptions{Timeout: time.Second})
	if err == nil {
		t.Fatal("Commands.Run with HTML response returned nil error")
	}
	if !strings.Contains(err.Error(), "received HTML") {
		t.Fatalf("err=%v, want HTML diagnostic message", err)
	}
	if !strings.Contains(err.Error(), "CUBE_PROXY_NODE_IP") {
		t.Fatalf("err=%v, want CUBE_PROXY_NODE_IP hint", err)
	}
}

func TestCommandsRunNon200Status(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, `{"message":"bad gateway"}`)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	_, err := sb.Commands().Run(context.Background(), "echo hello", CommandOptions{Timeout: time.Second})
	if err == nil {
		t.Fatal("Commands.Run with 502 returned nil error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err=%v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("StatusCode=%d, want 502", apiErr.StatusCode)
	}
}

func TestWatchDirHTMLResponseDiagnostic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "<!DOCTYPE html><html><body>Proxy Error</body></html>")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	_, err := sb.Files().WatchDir(context.Background(), "/tmp")
	if err == nil {
		t.Fatal("WatchDir with HTML response returned nil error")
	}
	if !strings.Contains(err.Error(), "received HTML") {
		t.Fatalf("err=%v, want HTML diagnostic message", err)
	}
	if !strings.Contains(err.Error(), "CUBE_PROXY_NODE_IP") {
		t.Fatalf("err=%v, want CUBE_PROXY_NODE_IP hint", err)
	}
}

func TestPtyCreateHTMLResponseDiagnostic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "<!DOCTYPE html><html><body>Welcome</body></html>")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	_, err := sb.Pty().Create(context.Background(), PtySize{Rows: 24, Cols: 80}, PtyCreateOptions{})
	if err == nil {
		t.Fatal("Pty.Create with HTML response returned nil error")
	}
	if !strings.Contains(err.Error(), "received HTML") {
		t.Fatalf("err=%v, want HTML diagnostic message", err)
	}
	if !strings.Contains(err.Error(), "CUBE_PROXY_NODE_IP") {
		t.Fatalf("err=%v, want CUBE_PROXY_NODE_IP hint", err)
	}
}

func TestCommandsRunNon200HTMLResponseDiagnostic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "<!DOCTYPE html><html><body>502 Bad Gateway</body></html>")
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	_, err := sb.Commands().Run(context.Background(), "echo hello", CommandOptions{Timeout: time.Second})
	if err == nil {
		t.Fatal("Commands.Run with 502 HTML returned nil error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err=%v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("StatusCode=%d, want 502", apiErr.StatusCode)
	}
	if !strings.Contains(apiErr.Message, "502 Bad Gateway") {
		t.Fatalf("message=%q, want original gateway error", apiErr.Message)
	}
	if !strings.Contains(apiErr.Message, "unreachable") {
		t.Fatalf("message=%q, want upstream-unreachable hint on 5xx", apiErr.Message)
	}

	// Also verify 404 HTML error page clears ErrSandboxNotFound classification
	server404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<html><body>404 Not Found (Portal)</body></html>")
	}))
	defer server404.Close()

	host404, port404 := serverHostPort(t, server404.URL)
	client404 := NewClient(Config{
		ProxyNodeIP:    host404,
		ProxyPortHTTP:  port404,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb404 := &Sandbox{client: client404, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	_, err = sb404.Commands().Run(context.Background(), "echo hello", CommandOptions{Timeout: time.Second})
	if err == nil {
		t.Fatal("Commands.Run with 404 HTML returned nil error")
	}
	if errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("err=%v should not be classified as ErrSandboxNotFound", err)
	}
	if !errors.As(err, &apiErr) || apiErr.Kind != apiErrorKindAPI {
		t.Fatalf("apiErr.Kind=%q, want %q", apiErr.Kind, apiErrorKindAPI)
	}
}

func TestCommandsRunOmittedContentTypeSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Force an empty header value so Header.Get returns "" without net/http sniffing
		w.Header()["Content-Type"] = []string{""}
		w.WriteHeader(http.StatusOK)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":100}}}`))
		w.Write(connectEnvelope(0, fmt.Sprintf(`{"event":{"data":{"stdout":%q}}}`, base64.StdEncoding.EncodeToString([]byte("success\n")))))
		w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{
		ProxyNodeIP:    host,
		ProxyPortHTTP:  port,
		SandboxDomain:  "cube.test",
		RequestTimeout: time.Second,
	})
	sb := &Sandbox{client: client, SandboxID: "sb-proc", TemplateID: "tpl-test", EnvdAccessToken: "t"}

	res, err := sb.Commands().Run(context.Background(), "echo success", CommandOptions{Timeout: time.Second})
	if err != nil {
		t.Fatalf("Commands.Run without Content-Type header failed: %v", err)
	}
	if res.Stdout != "success\n" || res.ExitCode != 0 {
		t.Fatalf("result=%+v, want stdout 'success\\n' and exitCode 0", res)
	}
}

// The create body carries allow_internet_access only when the caller turns
// internet access off. nil and true leave it out, so the server default
// applies; the camelCase key never appears (CubeAPI ignores it).
func TestCreateAllowInternetAccessWireName(t *testing.T) {
	disabled, enabled := false, true
	for _, tc := range []struct {
		name    string
		value   *bool
		wantKey bool
	}{
		{"nil", nil, false},
		{"true", &enabled, false},
		{"false", &disabled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Fatalf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-net"))
			}))
			defer server.Close()

			client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-net"})
			if _, err := client.Create(context.Background(), CreateOptions{AllowInternetAccess: tc.value}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			v, ok := got["allow_internet_access"]
			if ok != tc.wantKey || (ok && v != false) {
				t.Fatalf("allow_internet_access present=%v value=%#v, want present=%v false", ok, v, tc.wantKey)
			}
			if _, ok := got["allowInternetAccess"]; ok {
				t.Fatalf("camelCase allowInternetAccess must not be sent on create: %#v", got)
			}
			if tc.wantKey {
				if _, ok := got["network"]; ok {
					t.Fatalf("turning internet off alone must not add a network body: %#v", got["network"])
				}
			}
		})
	}
}

func TestConnectWithDistributionScope(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sandboxes/"+testSandboxID+"/connect" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode connect body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-test"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test"})
	timeout := 120 * time.Second
	if _, err := client.Connect(context.Background(), testSandboxID, ConnectOptions{
		Timeout:           &timeout,
		DistributionScope: []string{"node-b", "10.0.0.3"},
	}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if got["timeout"] != float64(120) {
		t.Fatalf("timeout=%#v, want 120", got["timeout"])
	}
	scope, ok := got["distributionScope"].([]any)
	if !ok || len(scope) != 2 || scope[0] != "node-b" || scope[1] != "10.0.0.3" {
		t.Fatalf("distributionScope=%#v, want [node-b 10.0.0.3]", got["distributionScope"])
	}

	if _, err := client.Connect(
		context.Background(),
		testSandboxID,
		ConnectOptions{Timeout: &timeout},
		ConnectOptions{DistributionScope: []string{"node-b"}},
	); err == nil {
		t.Fatal("expected error when passing multiple ConnectOptions")
	}
}
