// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

func TestRollbackReapsPersistedBundleIdentityAfterRestart(t *testing.T) {
	for _, file := range []string{shimPidFileName, vmmPidFileName} {
		for _, savedWaitOnly := range []bool{false, true} {
			name := file + "/fresh"
			if savedWaitOnly {
				name = file + "/saved-wait-only"
			}
			t.Run(name, func(t *testing.T) {
				bundle := t.TempDir()
				// Use a real process with a shim image name and the bundle cwd.
				sleep, err := exec.LookPath("sleep")
				require.NoError(t, err)
				image, err := os.ReadFile(sleep)
				require.NoError(t, err)
				shim := filepath.Join(t.TempDir(), "containerd-shim-test")
				require.NoError(t, os.WriteFile(shim, image, 0o755))
				cmd := exec.Command(shim, "30")
				cmd.Dir = bundle
				require.NoError(t, cmd.Start())
				t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
				identity, err := utils.ReadProcessIdentity(cmd.Process.Pid)
				require.NoError(t, err)
				withShimBundles(t, bundle)
				writeBundlePidFile(t, bundle, file, identity.Pid)
				s, _, _ := newDestroyLifecycleServiceForTest(nil)
				dir := t.TempDir()
				c := testRollbackCoordinator(t, s, dir)
				task, err := c.Prepare("sandbox", "default", "request", nil)
				require.NoError(t, err)
				require.NoError(t, task.BeginAllocation())
				if savedWaitOnly {
					_, err = task.Remember(rollback.Evidence{Identities: []rollback.Identity{{PID: identity.Pid, StartTime: identity.StartTime}}})
					require.NoError(t, err)
				}
				_, err = s.cubeboxMgr.collectRollbackEvidence(t.Context(), nil, task)
				require.NoError(t, err)
				require.Len(t, task.Snapshot().Evidence.Identities, 1)
				require.True(t, task.Snapshot().Evidence.Identities[0].Reapable)
				require.NoError(t, os.RemoveAll(bundle))
				recovered := testRollbackCoordinator(t, s, dir)
				ev, err := s.cubeboxMgr.collectRollbackEvidence(t.Context(), nil, recovered.Task("sandbox"))
				require.NoError(t, err)
				require.Len(t, ev.reapable, 1, "signal permission must survive bundle removal and restart")
				previous := shimWaitBound
				shimWaitBound = 20 * time.Millisecond
				t.Cleanup(func() { shimWaitBound = previous })
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				require.NoError(t, waitRollbackRuntimeGone(ctx, "sandbox", ev))
				require.Equal(t, utils.LivenessGone, identity.Status())
			})
		}
	}
}

func TestRollbackDoesNotPromoteBareEndpointOrStatusPID(t *testing.T) {
	for _, endpoint := range []bool{false, true} {
		name := "status"
		if endpoint {
			name = "endpoint"
		}
		t.Run(name, func(t *testing.T) {
			identity := startSleeper(t)
			withShimBundles(t, t.TempDir())
			sb := newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{})
			if endpoint {
				sb.Endpoint.Pid = uint32(identity.Pid)
			} else {
				sb = newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{Pid: uint32(identity.Pid)})
			}
			s, _, _ := newDestroyLifecycleServiceForTest(nil)
			c := testRollbackCoordinator(t, s, t.TempDir())
			task, err := c.Prepare("sandbox", "default", "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			for range 2 {
				ev, err := s.cubeboxMgr.collectRollbackEvidence(t.Context(), sb, task)
				require.NoError(t, err)
				require.Len(t, ev.identities, 1)
				require.Empty(t, ev.reapable)
				require.False(t, task.Snapshot().Evidence.Identities[0].Reapable)
			}
			require.Equal(t, utils.LivenessAlive, identity.Status())
		})
	}
}

func TestBundleWorkingDirectoryAloneDoesNotAuthorizeReaping(t *testing.T) {
	bundle := t.TempDir()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = bundle
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	id, err := utils.ReadProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)
	require.False(t, runtimeProcessOwnsBundle(id, "sandbox", bundle))
}

func TestRollbackStaleBundlePIDCannotAdoptUnrelatedProcess(t *testing.T) {
	for _, file := range []string{shimPidFileName, vmmPidFileName} {
		t.Run(file, func(t *testing.T) {
			identity := startSleeper(t)
			bundle := t.TempDir()
			withShimBundles(t, bundle)
			writeBundlePidFile(t, bundle, file, identity.Pid)
			s, _, _ := newDestroyLifecycleServiceForTest(nil)
			c := testRollbackCoordinator(t, s, t.TempDir())
			task, err := c.Prepare("sandbox", "default", "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			ev, err := s.cubeboxMgr.collectRollbackEvidence(t.Context(), nil, task)
			require.NoError(t, err)
			require.Len(t, ev.identities, 1, "unproven process remains a cleanup blocker")
			require.Empty(t, ev.reapable, "a bundle integer is not ownership proof")
			require.False(t, task.Snapshot().Evidence.Identities[0].Reapable)
			require.Equal(t, utils.LivenessAlive, identity.Status())
		})
	}
}

func TestRollbackUnreadableBundlePIDStaysWaitOnlyAfterBundleRemoval(t *testing.T) {
	identity := startSleeper(t)
	bundle := t.TempDir()
	withShimBundles(t, bundle)
	writeBundlePidFile(t, bundle, shimPidFileName, identity.Pid)
	s, _, _ := newDestroyLifecycleServiceForTest(nil)
	c := testRollbackCoordinator(t, s, t.TempDir())
	task, err := c.Prepare("sandbox", "default", "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	previous := readRuntimeProcessIdentity
	t.Cleanup(func() { readRuntimeProcessIdentity = previous })
	readRuntimeProcessIdentity = func(int) (utils.ProcessIdentity, error) { return utils.ProcessIdentity{}, os.ErrPermission }
	_, err = s.cubeboxMgr.collectRollbackEvidence(t.Context(), nil, task)
	require.NoError(t, err)
	require.Len(t, task.Snapshot().Evidence.Unresolved, 1)
	require.False(t, task.Snapshot().Evidence.Unresolved[0].Reapable)
	require.NoError(t, os.RemoveAll(bundle))
	readRuntimeProcessIdentity = previous
	ev, err := s.cubeboxMgr.collectRollbackEvidence(t.Context(), nil, task)
	require.NoError(t, err)
	require.Len(t, ev.identities, 1)
	require.Empty(t, ev.reapable, "a saved bare PID must not gain signal permission after its source disappears")
}

func TestRollbackAllowsRuntimeToExitAfterTwoSeconds(t *testing.T) {
	cmd := exec.Command("sleep", "2")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	identity, err := utils.ReadProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, waitRollbackRuntimeGone(ctx, "graceful-runtime", sandboxRuntimeEvidence{
		identities: []utils.ProcessIdentity{identity},
	}))
	require.NoError(t, cmd.Wait(), "runtime should exit normally rather than be killed after one second")
}

func TestRollbackDoesNotSignalBarePID(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	identity, err := utils.ReadProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)
	previous := shimWaitBound
	shimWaitBound = 20 * time.Millisecond
	t.Cleanup(func() { shimWaitBound = previous })
	var reaped atomic.Int32
	previousReap := reapProcessIdentity
	reapProcessIdentity = func(context.Context, utils.ProcessIdentity) error {
		reaped.Add(1)
		return nil
	}
	t.Cleanup(func() { reapProcessIdentity = previousReap })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err = waitRollbackRuntimeGone(ctx, "reused-pid", sandboxRuntimeEvidence{identities: []utils.ProcessIdentity{identity}})
	require.Error(t, err)
	require.Zero(t, reaped.Load(), "a start time observed from the current holder is not permission to signal")
	require.NoError(t, cmd.Process.Signal(syscall.Signal(0)), "the unrelated process must still be alive")
}
