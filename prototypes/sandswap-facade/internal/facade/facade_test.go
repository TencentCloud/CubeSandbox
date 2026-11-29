// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package facade

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/connect"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

func startReq(cmd string, args []string, envs map[string]string, cwd string) processStartRequest {
	var p processStartRequest
	p.Process.Cmd, p.Process.Args, p.Process.Envs, p.Process.Cwd = cmd, args, envs, cwd
	return p
}

func TestBuildCommandReproducesEnvdArgv(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	s.LoginShell = true // opt-in envd parity: keep `-l`
	got, err := s.buildCommand(startReq("/bin/bash", []string{"-l", "-c", "echo hi"}, nil, ""))
	if err != nil {
		t.Fatal(err)
	}
	if want := "exec '/bin/bash' '-l' -c 'echo hi'"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestBuildCommandDropsLoginShellByDefault(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	got, _ := s.buildCommand(startReq("/bin/bash", []string{"-l", "-c", "echo hi"}, nil, ""))
	if want := "exec '/bin/bash' -c 'echo hi'"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestBuildCommandEnvsAndCwd(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	s.LoginShell = true // the envd-parity argv; the default drops `-l`
	got, err := s.buildCommand(startReq("/bin/bash", []string{"-l", "-c", "pwd"}, map[string]string{"B": "two words", "A": "it's"}, "/home/agent"))
	if err != nil {
		t.Fatal(err)
	}
	// keys are sorted so the program is deterministic; values are single-quoted
	want := "export A='it'\\''s'; export B='two words'; cd '/home/agent' && exec '/bin/bash' '-l' -c 'pwd'"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestBuildCommandRejectsBadEnvAndCwd(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	if _, err := s.buildCommand(startReq("/bin/sh", []string{"-c", "true"}, map[string]string{"BAD-NAME": "x"}, "")); err == nil {
		t.Fatal("expected env name rejection")
	}
	// A relative cwd resolves against / like envd's cmd.Dir would.
	got, err := s.buildCommand(startReq("/bin/sh", []string{"-c", "true"}, nil, "relative/path"))
	if err != nil || got != "cd '/relative/path' && exec '/bin/sh' -c 'true'" {
		t.Fatalf("relative cwd: got %q err=%v", got, err)
	}
}

func TestBuildCommandNonShellArgv(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	got, _ := s.buildCommand(startReq("/usr/bin/python3", []string{"-c", "print(1)"}, nil, ""))
	if want := "exec '/usr/bin/python3' '-c' 'print(1)'"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestWorkspaceRel(t *testing.T) {
	cases := map[string][2]string{
		"/workspace":         {".", "/workspace"},
		"/workspace/":        {".", "/workspace"},
		"/workspace/a/b.txt": {"a/b.txt", "/workspace/a/b.txt"},
		"/workspace//x/../y": {"y", "/workspace/y"},
	}
	for in, want := range cases {
		rel, abs, err := workspaceRel(in)
		if err != nil || rel != want[0] || abs != want[1] {
			t.Errorf("%q -> (%q,%q,%v) want (%q,%q)", in, rel, abs, err, want[0], want[1])
		}
	}
	for _, bad := range []string{"/etc/passwd", "/workspace2/x", "relative", "/workspacex"} {
		if _, _, err := workspaceRel(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestPermString(t *testing.T) {
	cases := map[[2]string]string{
		{"0100644", "-"}: "-rw-r--r--",
		{"040755", "d"}:  "drwxr-xr-x",
		{"0120755", "l"}: "lrwxr-xr-x",
	}
	for in, want := range cases {
		m, err := strconv.ParseUint(in[0], 8, 32)
		if err != nil {
			t.Fatal(err)
		}
		if got := permString(uint32(m), in[1]); got != want {
			t.Errorf("%s: got %q want %q", in[0], got, want)
		}
	}
}

func TestSandboxIDFromHost(t *testing.T) {
	for host, want := range map[string]string{
		"49983-abc123.cube.app": "abc123",
		"3000-x.p0.local":       "x",
		"cube.app":              "",
	} {
		r, _ := http.NewRequest(http.MethodPost, "/", nil)
		r.Host = host
		if got := sandboxIDFromRequest(r); got != want {
			t.Errorf("%q -> %q want %q", host, got, want)
		}
	}
	// CubeProxy with a maskRequestHost template: the original Host travels
	// in X-Forwarded-Host; the SDK's fixed-address header is the last resort.
	r, _ := http.NewRequest(http.MethodPost, "/", nil)
	r.Host = "10.0.0.5:49984"
	r.Header.Set("X-Forwarded-Host", "49983-fwd123.cube.app")
	if got := sandboxIDFromRequest(r); got != "fwd123" {
		t.Errorf("X-Forwarded-Host -> %q want fwd123", got)
	}
	r, _ = http.NewRequest(http.MethodPost, "/", nil)
	r.Host = "10.0.0.5:49984"
	r.Header.Set("E2b-Sandbox-Id", "hdr456")
	if got := sandboxIDFromRequest(r); got != "hdr456" {
		t.Errorf("E2b-Sandbox-Id -> %q want hdr456", got)
	}
}

func TestTimeoutSeconds(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	cases := map[string]int{"": 180, "0": 180, "-5": 180, "1000": 1, "5000": 5, "600000": 180}
	for in, want := range cases {
		r, _ := http.NewRequest(http.MethodPost, "/", nil)
		if in != "" {
			r.Header.Set("Connect-Timeout-Ms", in)
		}
		if got := s.timeoutSeconds(r); got != want {
			t.Errorf("Connect-Timeout-Ms %q -> %d want %d", in, got, want)
		}
	}
}

func TestConnectDecoderHandlesDataWithEOF(t *testing.T) {
	// strings.Reader returns data and io.EOF from the same Read call.
	a := connect.Encode(0, []byte(`{"a":1}`))
	b := connect.Encode(connect.FlagEndStream, nil)
	dec := connect.NewDecoder(strings.NewReader(string(append(a, b...))))
	if _, err := dec.Next(); err != nil {
		t.Fatal(err)
	}
	env, err := dec.Next()
	if err != nil || !env.EndOfStream() || len(env.Data) != 0 {
		t.Fatalf("end frame: env=%+v err=%v", env, err)
	}
	if _, err := dec.Next(); err == nil {
		t.Fatal("expected EOF")
	}
}

func TestConnectDecoderRejectsGarbage(t *testing.T) {
	dec := connect.NewDecoder(strings.NewReader("<!doctype html>"))
	if _, err := dec.Next(); err == nil || !strings.Contains(err.Error(), "not a Connect envelope") {
		t.Fatalf("expected envelope error, got %v", err)
	}
}

func TestBuildExecRequestUsesArgvEnvAndCwd(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	req, err := s.buildExecRequest(startReq("/bin/bash", []string{"-l", "-c", "echo hi"},
		map[string]string{"GREETING": "hello"}, "workspace"))
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"/bin/bash", "-c", "echo hi"}
	if len(req.Argv) != len(wantArgv) {
		t.Fatalf("argv = %q, want %q", req.Argv, wantArgv)
	}
	for i := range wantArgv {
		if req.Argv[i] != wantArgv[i] {
			t.Fatalf("argv = %q, want %q", req.Argv, wantArgv)
		}
	}
	if req.Env["GREETING"] != "hello" || req.Cwd != "/workspace" {
		t.Fatalf("env/cwd not passed through: env=%v cwd=%q", req.Env, req.Cwd)
	}
	if req.Code != "" {
		t.Fatalf("argv mode must not build a shell string, got %q", req.Code)
	}
}

func TestBuildExecRequestKeepsLoginShellWhenOptedIn(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	s.LoginShell = true
	req, _ := s.buildExecRequest(startReq("/bin/bash", []string{"-l", "-c", "true"}, nil, ""))
	if len(req.Argv) != 4 || req.Argv[1] != "-l" {
		t.Fatalf("login-shell parity must keep -l: %q", req.Argv)
	}
}

func TestBuildExecRequestRejectsInvalidInput(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	if _, err := s.buildExecRequest(startReq("", nil, nil, "")); err == nil {
		t.Fatal("empty cmd must be rejected")
	}
	if _, err := s.buildExecRequest(startReq("/bin/true", nil, map[string]string{"BAD-KEY": "x"}, "")); err == nil {
		t.Fatal("invalid env key must be rejected")
	}
}

func TestBuildExecRequestSignalsReservedEnvForShellFallback(t *testing.T) {
	s := New(sandswap.New("", ""), NewBindingStore(""), time.Second, 180)
	_, err := s.buildExecRequest(startReq("/bin/bash", []string{"-c", "true"},
		map[string]string{"PATH": "/custom"}, ""))
	if !errors.Is(err, errReservedEnv) {
		t.Fatalf("PATH override should signal the shell fallback, got %v", err)
	}
}
