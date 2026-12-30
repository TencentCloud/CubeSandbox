// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	shimextv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestUseForkSnapshotPath(t *testing.T) {
	withFork := capability.Resolved{
		Source:       capability.SourceArtifact,
		Capabilities: capability.Set{capability.CapExtSnapshotFork: 1},
	}
	withoutFork := capability.Resolved{
		Source:       capability.SourceArtifact,
		Capabilities: capability.Set{capability.CapUpdateSnapshotCapture: 1},
	}
	require.True(t, useForkSnapshotPath(withFork, snapshotmode.Full))
	require.False(t, useForkSnapshotPath(withFork, snapshotmode.FsOnly))
	require.False(t, useForkSnapshotPath(withoutFork, snapshotmode.Full))
	require.False(t, useForkSnapshotPath(capability.Resolved{}, snapshotmode.Full))
	require.False(t, useForkSnapshotPathForType(withFork, snapshotmode.Full, snapshotTypeSparseFull))
	require.True(t, useForkSnapshotPathForType(withFork, snapshotmode.Full, snapshotTypeSoftDirty))
	require.True(t, useForkSnapshotPathForType(withFork, snapshotmode.Full, snapshotTypeIncremental))
}

func TestRunForkSnapshotWithRootfsResumesWhileSnapshotIsStillWaiting(t *testing.T) {
	pauseDone, leaseStarted, leaseStopped := false, false, false
	snapStarted := make(chan struct{})
	snapshotDone := make(chan struct{})
	allowSnapshotFinish := make(chan struct{})

	snapshotErr, rootfsErr, resumeErr := runForkSnapshotWithRootfs(
		func() error {
			pauseDone = true
			return nil
		},
		func() func() error {
			leaseStarted = true
			return func() error {
				leaseStopped = true
				return nil
			}
		},
		func() error {
			close(snapStarted)
			<-allowSnapshotFinish
			close(snapshotDone)
			return nil
		},
		func() error {
			<-snapStarted
			return nil
		},
		func() error {
			select {
			case <-snapshotDone:
				t.Fatal("resume must run while the Snapshot RPC still waits for the dump")
			default:
			}
			close(allowSnapshotFinish)
			return nil
		},
	)
	require.NoError(t, snapshotErr)
	require.NoError(t, rootfsErr)
	require.NoError(t, resumeErr)
	require.True(t, pauseDone)
	require.True(t, leaseStarted)
	require.True(t, leaseStopped)
}

func TestRunForkSnapshotWithRootfsResumesWhenPauseFailsAmbiguously(t *testing.T) {
	snapshotCalled, resumeCalled := false, false
	snapshotErr, rootfsErr, resumeErr := runForkSnapshotWithRootfs(
		func() error { return errors.New("pause failed") },
		func() func() error { t.Fatal("lease must not start when pause fails"); return nil },
		func() error { snapshotCalled = true; return nil },
		func() error { t.Fatal("rootfs must not run when pause fails"); return nil },
		func() error { resumeCalled = true; return nil },
	)
	require.ErrorContains(t, snapshotErr, "pause failed")
	require.NoError(t, rootfsErr)
	require.NoError(t, resumeErr)
	require.False(t, snapshotCalled)
	require.True(t, resumeCalled, "failed SnapshotPause must attempt the idempotent resume")
}

func TestRunForkSnapshotWithRootfsRecoversRootfsPanic(t *testing.T) {
	leaseStopped, resumeCalled := false, false
	snapshotErr, rootfsErr, resumeErr := runForkSnapshotWithRootfs(
		func() error { return nil },
		func() func() error {
			return func() error { leaseStopped = true; return nil }
		},
		func() error { return nil },
		func() error { panic("rootfs boom") },
		func() error { resumeCalled = true; return errors.New("resume failed") },
	)
	require.NoError(t, snapshotErr)
	require.ErrorContains(t, rootfsErr, "rootfs boom")
	require.ErrorContains(t, resumeErr, "resume failed")
	require.True(t, leaseStopped)
	require.True(t, resumeCalled)
}

func TestRunForkSnapshotWithRootfsRecoversSnapshotPanic(t *testing.T) {
	resumeCalled := false
	snapshotErr, rootfsErr, resumeErr := runForkSnapshotWithRootfs(
		func() error { return nil },
		func() func() error { return func() error { return nil } },
		func() error { panic("snapshot boom") },
		func() error { return nil },
		func() error { resumeCalled = true; return nil },
	)
	require.ErrorContains(t, snapshotErr, "snapshot boom")
	require.NoError(t, rootfsErr)
	require.NoError(t, resumeErr)
	require.True(t, resumeCalled)
}

// fakeShimExt mimics the shim's ShimExt contract for the fork snapshot and
// keep_vm pause RPCs: Snapshot blocks until SnapshotResume arrives (the dump
// outlives the freeze), and PauseSnapshotResume reports whether a paused VM
// was actually resumed.
type fakeShimExt struct {
	mu           sync.Mutex
	calls        []string
	snapshotReq  *shimextv1.SnapshotRequest
	snapshotIDs  []string
	snapshotErr  error
	resumed      chan struct{}
	resumeOnce   sync.Once
	pauseResumed bool
	pauseErr     error
}

func newFakeShimExt() *fakeShimExt {
	return &fakeShimExt{resumed: make(chan struct{})}
}

func (f *fakeShimExt) record(call, snapshotID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	if snapshotID != "" {
		f.snapshotIDs = append(f.snapshotIDs, snapshotID)
	}
}

func (f *fakeShimExt) HotplugVirtioFs(context.Context, *shimextv1.HotplugVirtioFsRequest) (*shimextv1.HotplugVirtioFsResponse, error) {
	return &shimextv1.HotplugVirtioFsResponse{}, nil
}

func (f *fakeShimExt) SnapshotPause(_ context.Context, req *shimextv1.SnapshotPauseRequest) (*shimextv1.SnapshotPauseResponse, error) {
	f.record("SnapshotPause", req.GetSnapshotId())
	return &shimextv1.SnapshotPauseResponse{}, nil
}

func (f *fakeShimExt) Snapshot(_ context.Context, req *shimextv1.SnapshotRequest) (*shimextv1.SnapshotResponse, error) {
	f.mu.Lock()
	f.snapshotReq = req
	f.mu.Unlock()
	f.record("Snapshot", req.GetSnapshotId())
	select {
	case <-f.resumed:
	case <-time.After(10 * time.Second):
		return nil, errors.New("SnapshotResume never arrived while the dump was running")
	}
	f.record("SnapshotDone", "")
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	return &shimextv1.SnapshotResponse{WrittenBytes: 4096}, nil
}

func (f *fakeShimExt) SnapshotResume(_ context.Context, req *shimextv1.SnapshotResumeRequest) (*shimextv1.SnapshotResumeResponse, error) {
	f.record("SnapshotResume", req.GetSnapshotId())
	f.resumeOnce.Do(func() { close(f.resumed) })
	return &shimextv1.SnapshotResumeResponse{}, nil
}

func (f *fakeShimExt) SnapshotRenew(_ context.Context, req *shimextv1.SnapshotRenewRequest) (*shimextv1.SnapshotRenewResponse, error) {
	f.record("SnapshotRenew", req.GetSnapshotId())
	return &shimextv1.SnapshotRenewResponse{}, nil
}

func (f *fakeShimExt) PauseSnapshotResume(context.Context, *shimextv1.PauseSnapshotResumeRequest) (*shimextv1.PauseSnapshotResumeResponse, error) {
	f.record("PauseSnapshotResume", "")
	if f.pauseErr != nil {
		return nil, f.pauseErr
	}
	return &shimextv1.PauseSnapshotResumeResponse{Resumed: f.pauseResumed}, nil
}

func (f *fakeShimExt) snapshot() ([]string, []string, *shimextv1.SnapshotRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...), append([]string(nil), f.snapshotIDs...), f.snapshotReq
}

// serveFakeShimExt serves svc on the ShimExt socket Cubelet dials for
// sandboxID, so the tests exercise the real ttrpc client code.
func serveFakeShimExt(t *testing.T, sandboxID string, svc shimextv1.ShimExtServiceService) {
	t.Helper()
	root, err := os.MkdirTemp("", "shimext")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	prev := shimExtSocketRoot
	shimExtSocketRoot = root
	t.Cleanup(func() { shimExtSocketRoot = prev })

	sock, err := shimExtSocketPath(sandboxID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(sock), 0o755))
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv, err := ttrpc.NewServer()
	require.NoError(t, err)
	shimextv1.RegisterShimExtServiceService(srv, svc)
	go func() { _ = srv.Serve(context.Background(), l) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func runForkSnapshotThroughShimExt(t *testing.T, s *service, sandboxID, snapID string) (uint64, error, error, error) {
	t.Helper()
	ctx := context.Background()
	var written uint64
	snapshotErr, rootfsErr, resumeErr := runForkSnapshotWithRootfs(
		func() error { return s.snapshotPauseWithShimExt(ctx, sandboxID, snapID) },
		func() func() error { return func() error { return nil } },
		func() (err error) {
			written, err = s.snapshotWithShimExt(ctx, sandboxID, snapID,
				"/data/snap/meta", "/dev/cube/mem0", snapshotTypeSoftDirty)
			return err
		},
		func() error { return s.snapshotRenewWithShimExt(ctx, sandboxID, snapID) },
		func() error { return s.resumeSnapshotWithShimExt(ctx, sandboxID, snapID) },
	)
	return written, snapshotErr, rootfsErr, resumeErr
}

func TestForkSnapshotRoundTripThroughShimExt(t *testing.T) {
	const sandboxID, snapID = "sb-fork", "snap-fork"
	fake := newFakeShimExt()
	serveFakeShimExt(t, sandboxID, fake)

	written, snapshotErr, rootfsErr, resumeErr := runForkSnapshotThroughShimExt(t, &service{}, sandboxID, snapID)
	require.NoError(t, snapshotErr)
	require.NoError(t, rootfsErr)
	require.NoError(t, resumeErr)
	require.Equal(t, uint64(4096), written)

	calls, ids, req := fake.snapshot()
	require.Equal(t, "SnapshotPause", calls[0])
	require.Contains(t, calls, "SnapshotRenew")
	require.Less(t, indexOf(calls, "SnapshotResume"), indexOf(calls, "SnapshotDone"),
		"the guest must resume while the forked dump is still running")
	for _, id := range ids {
		require.Equal(t, snapID, id)
	}
	require.NotNil(t, req)
	require.Equal(t, "/data/snap/meta", req.GetDestinationUrl())
	require.Equal(t, "file:///dev/cube/mem0", req.GetMemoryVolUrl())
	require.Equal(t, snapshotTypeSoftDirty, req.GetSnapshotType())
}

func TestForkSnapshotFailureStillResumesThroughShimExt(t *testing.T) {
	const sandboxID, snapID = "sb-fork-fail", "snap-fork-fail"
	fake := newFakeShimExt()
	fake.snapshotErr = errors.New("vmm snapshot failed")
	serveFakeShimExt(t, sandboxID, fake)

	_, snapshotErr, rootfsErr, resumeErr := runForkSnapshotThroughShimExt(t, &service{}, sandboxID, snapID)
	require.ErrorContains(t, snapshotErr, "vmm snapshot failed")
	require.NoError(t, rootfsErr)
	require.NoError(t, resumeErr)
	calls, _, _ := fake.snapshot()
	require.Contains(t, calls, "SnapshotResume")
}

func TestResumePauseSnapshotWithShimRoundTrip(t *testing.T) {
	const sandboxID = "sb-keepvm"
	fake := newFakeShimExt()
	serveFakeShimExt(t, sandboxID, fake)
	s := &service{}

	fake.pauseResumed = true
	resumed, err := s.resumePauseSnapshotWithShim(context.Background(), sandboxID)
	require.NoError(t, err)
	require.True(t, resumed)

	fake.pauseResumed = false
	resumed, err = s.resumePauseSnapshotWithShim(context.Background(), sandboxID)
	require.NoError(t, err)
	require.False(t, resumed, "an already-running sandbox must not be reported as resumed")

	fake.pauseErr = errors.New("paused VM has no keep_vm lease")
	_, err = s.resumePauseSnapshotWithShim(context.Background(), sandboxID)
	require.ErrorContains(t, err, "no keep_vm lease")

	calls, _, _ := fake.snapshot()
	require.Equal(t, []string{"PauseSnapshotResume", "PauseSnapshotResume", "PauseSnapshotResume"}, calls)
}
