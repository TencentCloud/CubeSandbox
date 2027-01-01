// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func decodeConnectJSONBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if len(raw) < 5 || raw[0] != 0 {
		t.Fatalf("expected unflagged Connect envelope, got %x", raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw[5:], &out); err != nil {
		t.Fatalf("unmarshal connect body: %v", err)
	}
	return out
}

func TestCommandsStartAndWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var capturedBody map[string]any
	var capturedTimeoutHeader string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/process.Process/Start" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		capturedTimeoutHeader = r.Header.Get("Connect-Timeout-Ms")
		capturedBody = decodeConnectJSONBody(t, r)
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":4242}}}`))
		w.Write(commandOutputFrame("stdout", "hello "))
		w.Write(commandOutputFrame("stderr", "warn\n"))
		w.Write(commandOutputFrame("stdout", "world\n"))
		w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer client.Close()
	sb := &Sandbox{client: client, SandboxID: "sb-bg", EnvdAccessToken: "tok-test"}

	var gotOut, gotErr []string
	handle, err := sb.Commands().Start(ctx, "echo hello world", CommandOptions{
		Cwd:      "/work",
		Envs:     map[string]string{"FOO": "bar"},
		Stdin:    true,
		OnStdout: func(s string) { gotOut = append(gotOut, s) },
		OnStderr: func(s string) { gotErr = append(gotErr, s) },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if handle.PID() != 4242 {
		t.Fatalf("PID=%d, want 4242", handle.PID())
	}

	res, err := handle.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Stdout != "hello world\n" || res.Stderr != "warn\n" || res.ExitCode != 0 {
		t.Fatalf("res=%+v", res)
	}
	if code, ok := handle.ExitCode(); !ok || code != 0 {
		t.Fatalf("ExitCode()=(%d, %v), want (0, true)", code, ok)
	}
	if !reflect.DeepEqual(gotOut, []string{"hello ", "world\n"}) || !reflect.DeepEqual(gotErr, []string{"warn\n"}) {
		t.Fatalf("callbacks out=%q err=%q", gotOut, gotErr)
	}
	if capturedTimeoutHeader != "" {
		t.Fatalf("Connect-Timeout-Ms=%q, want empty", capturedTimeoutHeader)
	}
	if capturedBody["stdin"] != true {
		t.Fatalf("stdin=%v, want true", capturedBody["stdin"])
	}
}

func TestCommandsStartNonZeroExitReturnsResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":77}}}`))
		w.Write(commandOutputFrame("stderr", "boom\n"))
		w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":2,"exited":true,"error":"exit status 2"}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer client.Close()
	sb := &Sandbox{client: client, SandboxID: "sb-nz"}

	handle, err := sb.Commands().Start(ctx, "exit 2", CommandOptions{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	res, err := handle.Wait()
	if err != nil {
		t.Fatalf("Wait returned error on non-zero exit: %v", err)
	}
	if res.ExitCode != 2 || res.Stderr != "boom\n" || handle.ErrorMessage() != "exit status 2" {
		t.Fatalf("res=%+v errMsg=%q", res, handle.ErrorMessage())
	}
}

func TestCommandsOutputChannelSplitUTF8(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw := []byte("中文")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":101}}}`))
		w.Write(connectEnvelope(0, `{"event":{"data":{"stdout":"`+base64.StdEncoding.EncodeToString(raw[:2])+`"}}}`))
		w.Write(connectEnvelope(0, `{"event":{"data":{"stdout":"`+base64.StdEncoding.EncodeToString(raw[2:])+`"}}}`))
		w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer client.Close()
	sb := &Sandbox{client: client, SandboxID: "sb-utf8"}

	handle, err := sb.Commands().Start(ctx, "echo 中文", CommandOptions{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var combined strings.Builder
	for chunk := range handle.Output() {
		combined.WriteString(chunk.Stdout)
	}
	res, err := handle.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if combined.String() != "中文" || res.Stdout != "中文" {
		t.Fatalf("combined=%q stdout=%q, want 中文", combined.String(), res.Stdout)
	}
}

func TestCommandsListConnectSendCloseKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/process.Process/List":
			if r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("List content-type=%q", r.Header.Get("Content-Type"))
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"processes":[{"pid":500,"tag":"web","config":{"cmd":"/bin/bash","args":["-l","-c","python -m http.server"],"envs":{"PORT":"8000"},"cwd":"/app"}}]}`))
		case "/process.Process/Connect":
			body := decodeConnectJSONBody(t, r)
			proc := body["process"].(map[string]any)
			if int(proc["pid"].(float64)) != 500 {
				t.Errorf("Connect pid=%v", proc["pid"])
			}
			w.Header().Set("Content-Type", connectContentType)
			w.Write(connectEnvelope(0, `{"event":{"start":{"pid":500}}}`))
			w.Write(commandOutputFrame("stdout", "serving\n"))
			w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`))
			w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
		case "/process.Process/SendInput":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode SendInput: %v", err)
			}
			inp := body["input"].(map[string]any)
			want := base64.StdEncoding.EncodeToString([]byte("hello\n"))
			if inp["stdin"] != want {
				t.Errorf("stdin=%v, want %q", inp["stdin"], want)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		case "/process.Process/CloseStdin":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		case "/process.Process/SendSignal":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode SendSignal: %v", err)
			}
			if body["signal"] != signalSIGKILL {
				t.Errorf("signal=%v", body["signal"])
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer client.Close()
	sb := &Sandbox{client: client, SandboxID: "sb-ctrl"}

	procs, err := sb.Commands().List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	wantProcs := []ProcessInfo{{
		PID:  500,
		Cmd:  "/bin/bash",
		Args: []string{"-l", "-c", "python -m http.server"},
		Envs: map[string]string{"PORT": "8000"},
		Cwd:  "/app",
		Tag:  "web",
	}}
	if !reflect.DeepEqual(procs, wantProcs) {
		t.Fatalf("procs=%+v, want %+v", procs, wantProcs)
	}

	handle, err := sb.Commands().Connect(ctx, 500, CommandConnectOptions{})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := handle.SendStdin(ctx, []byte("hello\n")); err != nil {
		t.Fatalf("SendStdin: %v", err)
	}
	if err := handle.CloseStdin(ctx); err != nil {
		t.Fatalf("CloseStdin: %v", err)
	}
	killed, err := handle.Kill(ctx)
	if err != nil || !killed {
		t.Fatalf("Kill=(%v, %v), want (true, nil)", killed, err)
	}
	res, err := handle.Wait()
	if err != nil || res.Stdout != "serving\n" || res.ExitCode != 0 {
		t.Fatalf("Wait=(%+v, %v)", res, err)
	}

	wantPaths := []string{
		"/process.Process/List",
		"/process.Process/Connect",
		"/process.Process/SendInput",
		"/process.Process/CloseStdin",
		"/process.Process/SendSignal",
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("paths=%v, want %v", paths, wantPaths)
	}
}

func TestCommandsKillNotFoundReturnsFalse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"code":"not_found","message":"process 999 not found"}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer client.Close()
	sb := &Sandbox{client: client, SandboxID: "sb-nf"}

	killed, err := sb.Commands().Kill(ctx, 999)
	if err != nil || killed {
		t.Fatalf("Kill=(%v, %v), want (false, nil)", killed, err)
	}
}

func TestCommandsDisconnectDoesNotErrorOnStreamClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"start":{"pid":88}}}`))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	defer client.Close()
	sb := &Sandbox{client: client, SandboxID: "sb-disc"}

	handle, err := sb.Commands().Start(ctx, "sleep 60", CommandOptions{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := handle.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	for range handle.Output() {
	}
}
