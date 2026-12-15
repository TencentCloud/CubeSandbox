// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// Only a fixed vocabulary crosses the node boundary. Arbitrary command output
// can include environment values even when it looks like a harmless error.
func diagnosticCode(line []byte) string {
	switch {
	case bytes.Contains(line, []byte("bad interpreter")) && (bytes.Contains(line, []byte("^M")) || bytes.Contains(line, []byte{'\r'})):
		return "crlf_interpreter"
	case bytes.Contains(line, []byte("cannot execute: required file not found")):
		return "interpreter_missing"
	case bytes.Contains(line, []byte("bad interpreter")):
		return "bad_interpreter"
	case bytes.Contains(line, []byte("exec format error")):
		return "exec_format"
	case bytes.Contains(line, []byte("Permission denied")):
		return "permission_denied"
	case bytes.Contains(line, []byte("command not found")):
		return "command_missing"
	case bytes.Contains(line, []byte("No such file or directory")):
		return "file_missing"
	case bytes.Contains(line, []byte("failed to start envd")), bytes.Contains(line, []byte("envd exited")), bytes.Contains(line, []byte("envd failed")):
		return "envd_failed"
	case bytes.Contains(line, []byte("cube-entrypoint: started envd")):
		return "envd_started"
	case bytes.Contains(line, []byte("cube-entrypoint: exec user command")):
		return "entrypoint_exec"
	case bytes.Contains(line, []byte("Address already in use")):
		return "address_in_use"
	case bytes.Contains(line, []byte("out of memory")):
		return "out_of_memory"
	default:
		return "redacted"
	}
}

type buildTail struct {
	path, stream string
	file         os.FileInfo
	offset       int64
	pending      []byte
	last         string
}

func newBuildTail(base, id, stream string) *buildTail {
	t := &buildTail{path: filepath.Join(base, id, stream), stream: stream}
	// Do not attribute the previous attempt's output to a redo.
	if f, err := os.Lstat(t.path); err == nil && f.Mode().IsRegular() {
		t.file = f
		t.offset = f.Size()
	}
	return t
}

const buildTailBytes = 64 << 10

func (t *buildTail) read(final bool, emit func(string, string)) {
	// The shim creates regular files; never wait for a pipe or follow a link.
	info, err := os.Lstat(t.path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	f, err := os.Open(t.path)
	if err != nil {
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(info, st) {
		return
	}
	if t.file != nil && (!os.SameFile(t.file, st) || st.Size() < t.offset) {
		t.offset = 0
		t.pending = nil
		t.last = ""
		emit(t.stream, "rotated")
	}
	t.file = st
	if st.Size()-t.offset > buildTailBytes {
		t.offset = st.Size() - buildTailBytes
		t.pending = nil
		emit(t.stream, "truncated")
	}
	if st.Size() > t.offset {
		buf, err := io.ReadAll(io.NewSectionReader(f, t.offset, st.Size()-t.offset))
		if err != nil {
			return
		}
		t.offset += int64(len(buf))
		t.pending = append(t.pending, buf...)
	}
	for len(t.pending) > 0 {
		line, rest, complete := bytes.Cut(t.pending, []byte{'\n'})
		if !complete && !final && len(line) < buildTailBytes {
			// A failing process may never flush a newline before the RPC
			// deadline. Keep the bytes in case the next read completes it.
			if code := diagnosticCode(line); code != "redacted" && code != t.last {
				emit(t.stream, code)
				t.last = code
			}
			break
		}
		t.pending = rest
		if len(line) == 0 {
			continue
		}
		code := diagnosticCode(line)
		if code != t.last {
			emit(t.stream, code)
			t.last = code
		}
	}
}

// Keep a bounded timeline, then only forward previously unseen diagnostic
// codes. A noisy stdout must never exhaust the budget for the failure cause.
func boundedDiagnostics(send func(string, string)) func(string, string) {
	seen := make(map[[2]string]bool)
	remaining := 128
	return func(stream, code string) {
		key := [2]string{stream, code}
		if remaining == 0 && seen[key] {
			return
		}
		seen[key] = true
		send(stream, code)
		if remaining > 0 {
			remaining--
			if remaining == 0 {
				send(stream, "truncated")
			}
		}
	}
}

// AppSnapshotWithLogs runs the original operation exactly once. The first
// frame acknowledges support before dispatch, so fallback never retries a
// snapshot that has already started.
func (s *service) AppSnapshotWithLogs(req *pb.AppSnapshotRequest, out pb.CubeboxMgr_AppSnapshotWithLogsServer) error {
	annotations := req.GetCreateRequest().GetAnnotations()
	id := strings.TrimSpace(annotations[constants.MasterAnnotationAppSnapshotTemplateID])
	if annotations[constants.MasterAnnotationJFSTemplateVariantPolicy] == constants.MasterJFSTemplateVariantPolicyV1 {
		id = strings.TrimSpace(annotations[constants.MasterAnnotationJFSTemplateVariantID])
	}
	// Validate the unmodified identifier before appending the container suffix.
	if pathutil.ValidateSafeID(id) != nil {
		id = ""
	} else {
		id += "_0"
	}
	return streamBuildLogs(out, "/data/log/template", id, func() (*pb.BuildLogFrame, error) {
		result, err := s.AppSnapshot(out.Context(), req)
		return &pb.BuildLogFrame{Result: result}, err
	})
}

// Commit runs against an existing sandbox. Read only output appended while
// this operation is active, never the sandbox's previous execution history.
func (s *service) CommitSandboxWithLogs(req *pb.CommitSandboxRequest, out pb.CubeboxMgr_CommitSandboxWithLogsServer) error {
	id := req.GetSandboxID()
	if pathutil.ValidateSafeID(id) != nil {
		id = ""
	}
	return streamBuildLogs(out, "/data/cubelet/log", id, func() (*pb.BuildLogFrame, error) {
		result, err := s.CommitSandbox(out.Context(), req)
		return &pb.BuildLogFrame{CommitResult: result}, err
	})
}

func streamBuildLogs(out pb.CubeboxMgr_AppSnapshotWithLogsServer, base, id string, run func() (*pb.BuildLogFrame, error)) error {
	if err := out.Send(&pb.BuildLogFrame{Code: "accepted"}); err != nil {
		return err
	}
	var tails []*buildTail
	if id != "" {
		for _, stream := range []string{"stdout", "stderr"} {
			tails = append(tails, newBuildTail(base, id, stream))
		}
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		emit := boundedDiagnostics(func(stream, code string) {
			_ = out.Send(&pb.BuildLogFrame{Code: code, Stream: stream})
		})
		for {
			select {
			case <-out.Context().Done():
				return
			case <-done:
				for _, t := range tails {
					t.read(true, emit)
				}
				return
			case <-ticker.C:
				for _, t := range tails {
					t.read(false, emit)
				}
			}
		}
	}()
	var result *pb.BuildLogFrame
	var err error
	func() {
		defer func() { close(done); <-stopped }()
		result, err = run()
	}()
	if err != nil {
		return err
	}
	return out.Send(result)
}
