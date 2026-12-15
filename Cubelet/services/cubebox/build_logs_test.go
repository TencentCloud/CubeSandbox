// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestBuildTailRedoRotationAndDeadline(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tpl_0")
	require.NoError(t, os.Mkdir(dir, 0700))
	path := filepath.Join(dir, "stderr")
	require.NoError(t, os.WriteFile(path, []byte("old: Permission denied\n"), 0600))
	tail := newBuildTail(base, "tpl_0", "stderr")
	var got []string
	emit := func(stream, code string) { require.Equal(t, "stderr", stream); got = append(got, code) }
	tail.read(false, emit)
	require.Empty(t, got)
	appendLog := func(s string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		require.NoError(t, err)
		_, err = f.WriteString(s)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	appendLog("cube-entrypoint: started envd (pid=5)\nTOKEN=sensitive-value\nbash: /app/run: /bin/bash^M: bad inter")
	tail.read(false, emit)
	require.Equal(t, []string{"envd_started", "redacted"}, got)
	appendLog("preter: No such file or directory")
	tail.read(false, emit)
	require.Equal(t, "crlf_interpreter", got[2])
	tail.read(true, emit)
	require.Len(t, got, 3)
	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", buildTailBytes)+"\nexec format error\n"), 0600))
	tail.read(true, emit)
	require.Equal(t, []string{"rotated", "truncated", "redacted", "exec_format"}, got[3:])
}

func TestBuildTailNeverForwardsArbitraryValues(t *testing.T) {
	for _, s := range []string{"-----BEGIN PRIVATE KEY-----", "docker login --password=example", "TOKEN=example", "envd --token example"} {
		require.Equal(t, "redacted", diagnosticCode([]byte(s)))
	}
	require.Equal(t, "envd_failed", diagnosticCode([]byte("cube-entrypoint: envd exited with code 1")))
	require.Equal(t, "entrypoint_exec", diagnosticCode([]byte("cube-entrypoint: exec user command: TOKEN=example")))
	require.Equal(t, "crlf_interpreter", diagnosticCode(bytes.Join([][]byte{[]byte("/bin/bash"), []byte(": bad interpreter")}, []byte{'\r'})))
}

func TestBuildTailNoisyStdoutCannotHideFailure(t *testing.T) {
	var got []string
	emit := boundedDiagnostics(func(stream, code string) { got = append(got, stream+"/"+code) })
	for i := 0; i < 100000; i++ {
		emit("stdout", "redacted")
		emit("stdout", "envd_started")
	}
	emit("stderr", "crlf_interpreter")
	require.Len(t, got, 130)
	require.Equal(t, "stdout/truncated", got[128])
	require.Equal(t, "stderr/crlf_interpreter", got[129])
}

type captureBuildStream struct {
	pb.CubeboxMgr_AppSnapshotWithLogsServer
	frames chan *pb.BuildLogFrame
}

func (s *captureBuildStream) Context() context.Context       { return context.Background() }
func (s *captureBuildStream) Send(f *pb.BuildLogFrame) error { s.frames <- f; return nil }

func TestStreamBuildLogsDeliversCauseBeforeCompletion(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "sandbox")
	require.NoError(t, os.Mkdir(dir, 0700))
	path := filepath.Join(dir, "stderr")
	require.NoError(t, os.WriteFile(path, []byte("old run: command not found\n"), 0600))
	out := &captureBuildStream{frames: make(chan *pb.BuildLogFrame, 8)}
	err := streamBuildLogs(out, base, "sandbox", func() (*pb.BuildLogFrame, error) {
		require.Equal(t, "accepted", (<-out.frames).Code)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		require.NoError(t, err)
		_, err = f.WriteString("bash: /private/path: /bin/bash^M: bad interpreter")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		select {
		case event := <-out.frames:
			require.Equal(t, "crlf_interpreter", event.Code)
			require.Equal(t, "stderr", event.Stream)
		case <-time.After(3 * time.Second):
			t.Fatal("no live event before commit completed")
		}
		return &pb.BuildLogFrame{CommitResult: &pb.CommitSandboxResponse{TemplateID: "tpl"}}, nil
	})
	require.NoError(t, err)
	require.Len(t, out.frames, 1)
	require.Equal(t, "tpl", (<-out.frames).GetCommitResult().GetTemplateID())
}

func TestBuildTailMissingInterpreterOnNewBash(t *testing.T) {
	// bash 5.2 emits this text even for a CRLF shebang. A missing interpreter
	// has the same symptom, so do not infer CRLF with certainty.
	require.Equal(t, "interpreter_missing", diagnosticCode([]byte("/bin/bash: line 1: /bad.sh: cannot execute: required file not found")))
}
