// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestTemplateBuildLogWindow(t *testing.T) {
	for _, id := range []string{"tpl-hf1-ed4321_0", "sandbox-commit"} {
		t.Run(id, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, id)
			require.NoError(t, os.Mkdir(dir, 0700))
			errFile := filepath.Join(dir, "stderr")
			require.NoError(t, os.WriteFile(errFile, []byte("previous attempt\n"), 0600))
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(pb.BuildJobMetadata, "attempt-1"))
			s := new(service)
			finish := s.buildLogs.begin(ctx, base, id, []*pb.ContainerConfig{{Envs: []*pb.KeyValue{{Key: "DB", Value: "db-sensitive-value"}}}})
			f, err := os.OpenFile(errFile, os.O_APPEND|os.O_WRONLY, 0600)
			require.NoError(t, err)
			_, err = f.WriteString("Traceback in /app/train.py:42\nKeyError: db-sensitive-value\nAuthorization: Bearer secretText\nTOKEN=tokenValue\nhttps://tester:credential@example.com\n-----BEGIN PRIVATE KEY-----\nprivateMaterial\n-----END PRIVATE KEY-----\nbash: /app/start.sh: /bin/bash^M: bad interpreter")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			req := &pb.GetTemplateBuildLogsRequest{JobID: "attempt-1"}
			_, err = s.GetTemplateBuildLogs(ctx, &pb.GetTemplateBuildLogsRequest{JobID: "wrong"})
			require.Equal(t, codes.NotFound, status.Code(err))
			read := func() string {
				out, err := s.GetTemplateBuildLogs(ctx, req)
				require.NoError(t, err)
				return strings.Join(out.Stderr, "\n")
			}
			live := read()
			require.Contains(t, live, "/app/train.py:42")
			require.NotContains(t, live, "bad interpreter")
			for _, val := range []string{"previous", "sensitive-value", "secretText", "tokenValue", "credential", "privateMaterial"} {
				require.NotContains(t, live, val)
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() { defer wg.Done(); _, _ = s.GetTemplateBuildLogs(ctx, req) }()
			}
			finish(true)
			wg.Wait()
			require.NoError(t, os.WriteFile(errFile, []byte("different job"), 0600))
			require.Contains(t, read(), "bad interpreter")
			require.NotContains(t, read(), "different job")
		})
	}
}

func TestTemplateBuildLogRotation(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tpl_0")
	require.NoError(t, os.Mkdir(dir, 0700))
	path := filepath.Join(dir, "stdout")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(pb.BuildJobMetadata, "redo"))
	s := new(service)
	finish := s.buildLogs.begin(ctx, base, "tpl_0", nil)
	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", tailBytes)+"\n"+strings.Repeat("ordinary line\n", 40)+"last line\n"), 0600))
	require.NoError(t, os.Symlink(path+".old", filepath.Join(dir, "stderr")))
	req := &pb.GetTemplateBuildLogsRequest{JobID: "redo"}
	out, err := s.GetTemplateBuildLogs(ctx, req)
	require.NoError(t, err)
	require.True(t, out.Rotated)
	require.True(t, out.Truncated)
	require.Len(t, out.Stdout, tailLines)
	require.Equal(t, "last line", out.Stdout[tailLines-1])
	require.Empty(t, out.Stderr)
	finish(false)
	_, err = s.GetTemplateBuildLogs(ctx, req)
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestTemplateBuildLogShortEnvValues(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tpl_0")
	require.NoError(t, os.Mkdir(dir, 0700))
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(pb.BuildJobMetadata, "trace"))
	s := new(service)
	finish := s.buildLogs.begin(ctx, base, "tpl_0", []*pb.ContainerConfig{{Envs: []*pb.KeyValue{
		{Key: "PYTHONUNBUFFERED", Value: "1"}, {Key: "LANG", Value: "C"}, {Key: "PWD", Value: "/"},
		{Key: "PYTHONPATH", Value: "/usr/local/lib"}, {Key: "EPOCH", Value: "1234567890"},
		{Key: "SERVICE_TOKEN", Value: "543210123"}, {Key: "AUTH_KEY", Value: "/x"},
		{Key: "DB_PASSWORD", Value: "xy"}, {Key: "API_KEY", Value: "abc"}, {Key: "CUSTOM", Value: "hidden-value"},
	}}})
	const traceback = "CRITICAL /usr/local/lib/python3/site-packages/uvicorn/main.py:111 exit 1"
	const path = "/app/scripts/start_for_sandbox_entrypoint: config 9876543210"
	const stamp = "at 1234567890"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stderr"), []byte(traceback+"\n"+path+"\n"+stamp+"\ninput xy abc hidden-value 543210123 /x\n"), 0600))
	for _, final := range []bool{false, true} {
		if final {
			finish(true)
		}
		out, err := s.GetTemplateBuildLogs(ctx, &pb.GetTemplateBuildLogsRequest{JobID: "trace"})
		require.NoError(t, err)
		require.Equal(t, []string{traceback, path, stamp, "input [redacted] [redacted] [redacted] [redacted] [redacted]"}, out.Stderr)
	}
}
