// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A cubeiaa program that ends cleanly when it is asked to stop, and says so.
const stoppableProgram = `#!/bin/sh
trap 'kill $p 2>/dev/null; echo stopped >> "'"$TRACE"'"; exit 0' TERM
sleep 60 &
p=$!
wait $p
`

// A cubeiaa program that pays no attention to being asked to stop.
const stubbornProgram = `#!/bin/sh
trap '' TERM
exec sleep 60
`

func useProgram(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	trace := filepath.Join(dir, "trace")
	require.NoError(t, os.WriteFile(trace, nil, 0o644))
	t.Setenv("TRACE", trace)
	program := filepath.Join(dir, "cubeiaa")
	require.NoError(t, os.WriteFile(program, []byte(body), 0o755))
	t.Setenv(EnvCubeIAABin, program)
	return trace
}

func TestRunCubeIAAAsksTheProgramToStopWhenTheContextEnds(t *testing.T) {
	// Killing it would do as well here, but the program ends cleanly on TERM
	// and that is what a job in flight at the accelerator needs.
	trace := useProgram(t, stoppableProgram)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	err := runCubeIAA(ctx, "decompress", "image.cubeiaa", "image")
	require.ErrorIs(t, err, context.Canceled)
	out, readErr := os.ReadFile(trace)
	require.NoError(t, readErr)
	require.Equal(t, "stopped\n", string(out))
	require.Less(t, time.Since(started), 10*time.Second, "the program was not waited for")
}

func TestRunCubeIAAKillsAProgramThatDoesNotStop(t *testing.T) {
	trace := useProgram(t, stubbornProgram)
	old := cubeiaaStopGrace
	cubeiaaStopGrace = 500 * time.Millisecond
	t.Cleanup(func() { cubeiaaStopGrace = old })
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	err := runCubeIAA(ctx, "compress", "image", "image.cubeiaa")
	require.ErrorIs(t, err, context.Canceled)
	out, readErr := os.ReadFile(trace)
	require.NoError(t, readErr)
	require.Equal(t, "", string(out), "the program did not stop by itself")
	// It is not waited for beyond the grace.
	require.Less(t, time.Since(started), 10*time.Second)
}

func TestRunCubeIAAEndsWellWhenNothingStopsIt(t *testing.T) {
	trace := useProgram(t, `#!/bin/sh
sleep 1
echo "$@" >> "$TRACE"
printf 'serve engine=iaa chunks=3\n'
`)
	err := runCubeIAA(context.Background(), "serve", "--sock", "/x/y", "image")
	require.NoError(t, err)
	out, readErr := os.ReadFile(trace)
	require.NoError(t, readErr)
	// The command, then -j with its number, as every command gets it.
	require.True(t, strings.HasPrefix(string(out), "serve -j "), string(out))
	require.True(t, strings.HasSuffix(string(out), " --sock /x/y image\n"), string(out))
}

func TestCompressPassesTheChunkSizeOfTheNode(t *testing.T) {
	// The program stands in for cubeiaa's compress: it says what it was given
	// and leaves no stream, so the image has no stored bytes.
	trace := useProgram(t, `#!/bin/sh
echo "$@" >> "$TRACE"
printf 'compress engine=iaa chunks=1\n'
`)
	src := filepath.Join(t.TempDir(), "memory")
	require.NoError(t, os.WriteFile(src, []byte("guest ram"), 0o644))
	// What the program was given, without -j and its number and without the
	// stream it was to write, which comes last.
	given := func() []string {
		t.Helper()
		image, err := NewCubeIAACodec().(MemoryCodec).Encode(context.Background(), src)
		require.NoError(t, err)
		stream := image.Path
		require.NoError(t, image.Close())
		out, err := os.ReadFile(trace)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(trace, nil, 0o644))
		fields := strings.Fields(string(out))
		require.GreaterOrEqual(t, len(fields), 5, string(out))
		require.Equal(t, []string{"compress", "-j"}, fields[:2], string(out))
		require.Equal(t, stream, fields[len(fields)-1], string(out))
		return fields[3 : len(fields)-1 : len(fields)-1]
	}
	t.Setenv(EnvCubeIAAEngine, "")
	t.Setenv(EnvCubeIAAChunk, "")
	// Unset, cubeiaa compresses in its own chunks, 4M.
	require.Equal(t, []string{"-e", "iaa", src}, given())
	t.Setenv(EnvCubeIAAChunk, " 1M ")
	require.Equal(t, []string{"-e", "iaa", "-c", "1M", src}, given())
}

func TestDecodeMemoryImageWaitsForTheDiskUnlessToldNotTo(t *testing.T) {
	// The program stands in for cubeiaa's decompress: it says what it was
	// given and leaves the image as it is.
	trace := useProgram(t, `#!/bin/sh
echo "$@" >> "$TRACE"
`)
	src := filepath.Join(t.TempDir(), "memory.cubeiaa")
	dst := filepath.Join(t.TempDir(), "memory")
	require.NoError(t, os.WriteFile(src, []byte("guest ram"), 0o644))
	require.NoError(t, os.WriteFile(dst, []byte("encoded"), 0o644))
	// What the program was given, without -j and its number.
	given := func() string {
		t.Helper()
		require.NoError(t, DecodeMemoryImage(context.Background(), MemoryEncodingCubeIAA, src, dst))
		out, err := os.ReadFile(trace)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(trace, nil, 0o644))
		return strings.Join(strings.Fields(string(out))[3:], " ")
	}
	// Unset or 1: decoded into dst, which is on the disk when the VM starts.
	t.Setenv(EnvCubeIAADecodeSync, "")
	require.Equal(t, "-e auto "+src+" "+dst, given())
	t.Setenv(EnvCubeIAADecodeSync, "1")
	require.Equal(t, "-e auto "+src+" "+dst, given())
	// Off: written beside dst, put in place once complete, not synced.
	t.Setenv(EnvCubeIAADecodeSync, " 0 ")
	require.Equal(t, "-e auto --atomic --no-sync "+src+" "+dst, given())
}
