// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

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
