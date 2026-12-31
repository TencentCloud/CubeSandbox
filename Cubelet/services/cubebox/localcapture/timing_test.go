// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package localcapture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLocalCaptureRecorderDisabledByDefault(t *testing.T) {
	t.Setenv(TimingDirEnv, "")
	r := NewRecorder("snapshot", "req-0", "sb-0", "snap-0", "cubestor", time.Now())
	require.NoError(t, r.Complete())
	require.True(t, r.Done())
	require.False(t, r.Written())

	r2 := NewRecorder("pause", "req-0b", "sb-0", "snap-0b", "cubestor", time.Now())
	require.NoError(t, r2.Fail("failed"))
	require.True(t, r2.Done())
	require.False(t, r2.Written())
}

func TestLocalCaptureRecorderCorrelatesAndWritesAtomically(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(TimingDirEnv, dir)
	r := NewRecorder("snapshot", "req-1", "sb-1", "snap-1", "cubestor", time.Now().Add(-time.Millisecond))
	require.NoError(t, r.Complete())
	require.True(t, r.Done())
	require.True(t, r.Written())

	// Subsequent Fail or Complete calls must not overwrite the recorded result.
	require.NoError(t, r.Fail("late failure"))
	require.NoError(t, r.Complete())

	body, err := os.ReadFile(filepath.Join(dir, "snapshot-snap-1.json"))
	require.NoError(t, err)
	var got Timing
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, 1, got.SchemaVersion)
	require.Equal(t, "snapshot", got.Operation)
	require.Equal(t, "req-1", got.RequestID)
	require.Equal(t, "sb-1", got.SandboxID)
	require.Equal(t, "snap-1", got.SnapshotID)
	require.Equal(t, "cubestor", got.Backend)
	require.True(t, got.Success)
	require.Empty(t, got.Error)
	require.Greater(t, got.LocalCaptureMS, float64(0))
	require.NotEmpty(t, got.RecordedAt)

	matches, err := filepath.Glob(filepath.Join(dir, "*.tmp.*"))
	require.NoError(t, err)
	require.Empty(t, matches)
}

func TestLocalCaptureRecorderFailureIsDiagnostic(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(TimingDirEnv, dir)
	r := NewRecorder("pause", "req-2", "sb-2", "snap-2", "cubestor", time.Now().Add(time.Second))
	require.NoError(t, r.Fail("  capture failed  "))
	require.True(t, r.Done())
	require.True(t, r.Written())

	body, err := os.ReadFile(filepath.Join(dir, "pause-snap-2.json"))
	require.NoError(t, err)
	var got Timing
	require.NoError(t, json.Unmarshal(body, &got))
	require.False(t, got.Success)
	require.Equal(t, "capture failed", got.Error)
	require.Equal(t, float64(0), got.LocalCaptureMS)

	sum := sha256.Sum256([]byte("sb-2"))
	_, err = os.Stat(filepath.Join(dir, "pause-sandbox-"+hex.EncodeToString(sum[:])+"-snap-2.json"))
	require.NoError(t, err)
}

func TestLocalCaptureRecorderValidatesInputsAndPaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	for _, tc := range []struct {
		name string
		dir  string
		op   string
		snap string
	}{
		{"empty snapshot id", dir, "snapshot", ""},
		{"traversal snapshot id", dir, "snapshot", "../escape"},
		{"slash snapshot id", dir, "pause", "a/b"},
		{"unsupported operation", dir, "../other", "snap-1"},
		{"relative dir", "relative/dir", "snapshot", "snap-1"},
		{"traversal dir", dir + "/../escape", "snapshot", "snap-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRecorderInDir(tc.dir, tc.op, "req", "sb", tc.snap, "cubestor", time.Now())
			require.Error(t, r.Complete())
			require.True(t, r.Done())
			require.False(t, r.Written())
		})
	}
}

func TestLocalCaptureRecorderConcurrentSafety(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var wg sync.WaitGroup
	shared := NewRecorderInDir(dir, "pause", "req-shared", "sb-shared", "snap-shared", "cubestor", time.Now().Add(-time.Millisecond))
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				require.NoError(t, shared.Complete())
			} else {
				require.NoError(t, shared.Fail("concurrent"))
			}
			_ = shared.Done()
			_ = shared.Written()
		}(i)
	}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := NewRecorderInDir(dir, "pause", fmt.Sprintf("req-%d", idx), fmt.Sprintf("sb-%d", idx), fmt.Sprintf("snap-%d", idx), "cubestor", time.Now().Add(-time.Millisecond))
			require.NoError(t, r.Complete())
		}(i)
	}
	wg.Wait()

	matches, err := filepath.Glob(filepath.Join(dir, "*.tmp.*"))
	require.NoError(t, err)
	require.Empty(t, matches)
}
