// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestRunForkSnapshotWithRootfsSkipsResumeWhenPauseFails(t *testing.T) {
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
	require.False(t, resumeCalled)
}
