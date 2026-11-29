// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package facade

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/connect"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

// fakeGateway stands in for the Sandswap gateway's agent API with an
// in-memory workspace, so the facade's HTTP translation can be tested
// end to end without a stack. It honours the warden's read semantics that
// matter here: a read is capped at maxRead per op and pages by offset.
type fakeGateway struct {
	mu      sync.Mutex
	files   map[string][]byte
	maxRead int
	// lastExecute is the last /agent/execute body the facade sent.
	lastExecute sandswap.ExecuteRequest
	// executeResp is what /agent/execute answers (defaults to "done").
	executeResp *sandswap.ExecuteResponse
	hc          *http.Client
	base        string
}

func newFakeGateway(t *testing.T) *fakeGateway {
	f := &fakeGateway{files: map[string][]byte{}, maxRead: 16 << 20}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.hc = srv.Client()
	f.base = srv.URL
	return f
}

func (f *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/agent/execute":
		var req sandswap.ExecuteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		f.lastExecute = req
		resp := f.executeResp
		if resp == nil {
			resp = &sandswap.ExecuteResponse{Status: "done", ExitCode: 0, Stdout: "ok\n"}
		}
		_ = json.NewEncoder(w).Encode(resp)
	case "/agent/file":
		var req sandswap.FileRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		switch req.Action {
		case "read":
			data, ok := f.files[req.Path]
			if !ok {
				http.Error(w, `{"error":"path does not exist: `+req.Path+`","error_code":"APP"}`, 400)
				return
			}
			if req.Offset < 0 || req.Offset >= int64(len(data)) {
				_ = json.NewEncoder(w).Encode(sandswap.FileResponse{DataBase64: "", Size: 0})
				return
			}
			end := int64(len(data))
			if req.Length > 0 && req.Offset+req.Length < end {
				end = req.Offset + req.Length
			}
			if end-req.Offset > int64(f.maxRead) {
				end = req.Offset + int64(f.maxRead)
			}
			chunk := data[req.Offset:end]
			_ = json.NewEncoder(w).Encode(sandswap.FileResponse{DataBase64: base64.StdEncoding.EncodeToString(chunk), Size: int64(len(chunk))})
		case "write":
			raw, err := base64.StdEncoding.DecodeString(req.DataBase64)
			if err != nil {
				http.Error(w, "bad base64", 400)
				return
			}
			f.files[req.Path] = raw
			_ = json.NewEncoder(w).Encode(sandswap.FileResponse{OK: true, Size: int64(len(raw))})
		case "stat":
			data, ok := f.files[req.Path]
			if !ok {
				http.Error(w, `{"error":"path does not exist: `+req.Path+`"}`, 400)
				return
			}
			_ = json.NewEncoder(w).Encode(sandswap.Entry{Name: req.Path, Path: req.Path, FileType: "file", Size: uint64(len(data)), Mode: 0o100644})
		default:
			http.Error(w, `{"error":"unknown action"}`, 400)
		}
	default:
		http.NotFound(w, r)
	}
}

// newTestServer wires a facade in front of the fake gateway with one binding.
func newTestServer(t *testing.T, f *fakeGateway) (*httptest.Server, *Server) {
	bindings := NewBindingStore("")
	bindings.m = map[string]Binding{"sbx": {SandfsID: "sandfs-1", APIKey: "sk-test"}}
	s := New(sandswap.New(f.base, ""), bindings, 50*time.Millisecond, 180)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, s
}

func hostHeader() string { return "49983-sbx.p0.local" }

func TestFilesGetPagesBeyondTheWardenCap(t *testing.T) {
	f := newFakeGateway(t)
	// 20 MiB with a recognisable byte at the very end: the old single-read
	// path would have returned 16 MiB and dropped the tail silently.
	big := bytes.Repeat([]byte{0xAB}, 20<<20)
	big[len(big)-1] = 0x42
	f.files["big.bin"] = big
	srv, _ := newTestServer(t, f)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/files?path=/workspace/big.bin", nil)
	req.Host = hostHeader()
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !bytes.Equal(got, big) {
		t.Fatalf("status %d, got %d bytes want %d (last byte %#x)", resp.StatusCode, len(got), len(big), got[len(got)-1])
	}
}

func TestFilesPostMultipartWritesFileContentNotTheEnvelope(t *testing.T) {
	f := newFakeGateway(t)
	srv, _ := newTestServer(t, f)

	// What the SDK sends when it falls back after a failed octet-stream POST.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "/workspace/note.txt")
	_, _ = part.Write([]byte("hello multipart\n"))
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/files?path=/workspace/note.txt&username=root", &buf)
	req.Host = hostHeader()
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if string(f.files["note.txt"]) != "hello multipart\n" {
		t.Fatalf("file content is %q — the multipart envelope leaked into the file", f.files["note.txt"])
	}
}

func TestFilesPostOversizedIsRefusedNotTruncated(t *testing.T) {
	f := newFakeGateway(t)
	srv, _ := newTestServer(t, f)
	body := bytes.Repeat([]byte{'x'}, maxUploadBytes+1)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/files?path=/workspace/big.txt", bytes.NewReader(body))
	req.Host = hostHeader()
	req.Header.Set("Content-Type", connect.ContentTypeOctets)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d want 413", resp.StatusCode)
	}
	if _, written := f.files["big.txt"]; written {
		t.Fatal("an oversized upload must not be written (truncated) to the sandbox")
	}
}

func TestProcessStartWithoutClientDeadlineUsesGatewayMax(t *testing.T) {
	f := newFakeGateway(t)
	srv, _ := newTestServer(t, f)
	payload := `{"process":{"cmd":"/bin/bash","args":["-l","-c","echo hi"],"envs":{},"cwd":""},"stdin":false}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/process.Process/Start", strings.NewReader(string(connect.Encode(0, []byte(payload)))))
	req.Host = hostHeader()
	req.Header.Set("Content-Type", connect.ContentTypeStream)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if f.lastExecute.Timeout != 180 {
		t.Fatalf("execute timeout = %d, want the gateway max 180 (no Connect-Timeout-Ms means no client deadline)", f.lastExecute.Timeout)
	}
	if got := f.lastExecute.Argv; len(got) != 3 || got[0] != "/bin/bash" || got[1] != "-c" || got[2] != "echo hi" {
		t.Fatalf("unexpected argv %q (the default must be a direct exec and must not source a login profile)", got)
	}
	if f.lastExecute.Code != "" {
		t.Fatalf("argv mode must not also send a shell string, got %q", f.lastExecute.Code)
	}
}

func TestProcessStartShellAPIModeUsesAShellString(t *testing.T) {
	f := newFakeGateway(t)
	srv, s := newTestServer(t, f)
	s.ExecArgv = false // gateway without the exec extras
	payload := `{"process":{"cmd":"/bin/bash","args":["-l","-c","echo hi"],"envs":{},"cwd":""},"stdin":false}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/process.Process/Start", strings.NewReader(string(connect.Encode(0, []byte(payload)))))
	req.Host = hostHeader()
	req.Header.Set("Content-Type", connect.ContentTypeStream)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.HasPrefix(f.lastExecute.Code, "exec '/bin/bash' -c 'echo hi'") {
		t.Fatalf("unexpected shell command %q", f.lastExecute.Code)
	}
	if len(f.lastExecute.Argv) != 0 {
		t.Fatalf("shell mode must not send argv, got %q", f.lastExecute.Argv)
	}
}

func TestProcessStartDeliversPartialOutputBeforeDeadlineError(t *testing.T) {
	f := newFakeGateway(t)
	f.executeResp = &sandswap.ExecuteResponse{Status: "timed_out", Stdout: "partial output\n"}
	srv, _ := newTestServer(t, f)
	payload := `{"process":{"cmd":"/bin/bash","args":["-l","-c","sleep 9"],"envs":{},"cwd":""},"stdin":false}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/process.Process/Start", strings.NewReader(string(connect.Encode(0, []byte(payload)))))
	req.Host = hostHeader()
	req.Header.Set("Content-Type", connect.ContentTypeStream)
	req.Header.Set("Connect-Timeout-Ms", "1000")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	dec := connect.NewDecoder(bytes.NewReader(raw))
	var stdout bytes.Buffer
	var endErr *connect.StreamError
	for {
		env, err := dec.Next()
		if err != nil {
			break
		}
		if env.EndOfStream() {
			if len(env.Data) > 0 {
				se := &connect.StreamError{}
				_ = json.Unmarshal(env.Data, se)
				endErr = se
			}
			continue
		}
		var msg processStartResponse
		_ = json.Unmarshal(env.Data, &msg)
		if msg.Event.Data != nil {
			b, _ := base64.StdEncoding.DecodeString(msg.Event.Data.Stdout)
			stdout.Write(b)
		}
	}
	if stdout.String() != "partial output\n" {
		t.Fatalf("partial stdout lost: %q", stdout.String())
	}
	if endErr == nil || endErr.Error.Code != connect.CodeDeadlineExceeded {
		t.Fatalf("expected a deadline_exceeded end frame, got %+v", endErr)
	}
}

func TestStatWorkspaceRootItself(t *testing.T) {
	f := newFakeGateway(t)
	f.files["."] = nil
	srv, _ := newTestServer(t, f)
	body := `{"path":"/workspace"}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/filesystem.Filesystem/Stat", strings.NewReader(body))
	req.Host = hostHeader()
	req.Header.Set("Content-Type", connect.ContentTypeJSON)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"path":"/workspace"`) {
		t.Fatalf("status %d body %s", resp.StatusCode, raw)
	}
}
