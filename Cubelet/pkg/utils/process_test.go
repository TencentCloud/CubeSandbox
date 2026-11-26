// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package utils

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessExists(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	flag := ProcessExists(ctx, 1)
	assert.True(t, flag)

	flag = ProcessExists(ctx, 1000000000)
	assert.False(t, flag)
}

// TestProcessExistsDoesNotBlock guards the fix for the previous busy-wait: a
// live process must be reported "exists" without polling for a full second.
func TestProcessExistsDoesNotBlock(t *testing.T) {
	start := time.Now()
	flag := ProcessExists(context.Background(), os.Getpid())
	elapsed := time.Since(start)

	assert.True(t, flag)
	assert.Less(t, elapsed, 200*time.Millisecond,
		"ProcessExists must not busy-wait on a live process")
}

func TestProcessExistsRejectsNonPositivePid(t *testing.T) {
	start := time.Now()
	assert.False(t, ProcessExists(context.Background(), 0))
	assert.False(t, ProcessExists(context.Background(), -1))
	assert.Less(t, time.Since(start), 50*time.Millisecond)
}

// TestProcessExistsViaKillSeam drives the syscall edge deterministically.
// EPERM in particular is otherwise not reproducible when the test runner owns
// every pid it probes (e.g. running as root in CI).
func TestProcessExistsViaKillSeam(t *testing.T) {
	orig := processKill
	t.Cleanup(func() { processKill = orig })

	for _, tc := range []struct {
		name string
		ret  error
		want bool
	}{
		{name: "owned by someone", ret: nil, want: true},
		{name: "eperm still held", ret: syscall.EPERM, want: true},
		{name: "esrch means free", ret: syscall.ESRCH, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processKill = func(int, syscall.Signal) error { return tc.ret }
			assert.Equal(t, tc.want, ProcessExists(context.Background(), 12345))
		})
	}
}

// TestProcessExistsCountsUnreapedZombieAsHeld pins the reason release
// decisions go through ProcessIdentity.Status() instead: kill(pid, 0) on a
// zombie succeeds, so the bare probe reads the number as still held, while
// the /proc-backed identity reads the same process as gone.
func TestProcessExistsCountsUnreapedZombieAsHeld(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait() // reap only at the end of the test
	})
	pid := cmd.Process.Pid

	id, err := ReadProcessIdentity(pid)
	require.NoError(t, err)

	require.NoError(t, cmd.Process.Kill())
	// Deliberately no Wait() yet: the child is now a zombie. Give the kernel a
	// moment to settle the state field.
	require.Eventually(t, func() bool { return id.Status() == LivenessGone },
		2*time.Second, 5*time.Millisecond, "identity of a zombie must read as gone")

	assert.True(t, ProcessExists(context.Background(), pid),
		"kill(0) succeeds on a zombie, so the pid number is still held")
}

// TestProcessExistsIgnoresCancelledContext documents the intended probe: the
// function is a pure synchronous probe; context parameters exist only for
// signature compatibility with its call sites and must never suppress the
// probe. (Historically a cancelled ctx short-circuited to a wrong "held".)
func TestProcessExistsIgnoresCancelledContext(t *testing.T) {
	orig := processKill
	t.Cleanup(func() { processKill = orig })

	var probed int32
	processKill = func(int, syscall.Signal) error {
		atomic.AddInt32(&probed, 1)
		return syscall.ESRCH
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, ProcessExists(ctx, 12345))
	assert.Equal(t, int32(1), atomic.LoadInt32(&probed),
		"the pid must be probed even on a cancelled context")
}

func TestReadProcessIdentity(t *testing.T) {
	self, err := ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)
	assert.Equal(t, os.Getpid(), self.Pid)
	assert.NotZero(t, self.StartTime, "start time is what pins a pid to one incarnation")

	again, err := ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)
	assert.Equal(t, self.StartTime, again.StartTime, "start time must be stable across reads")

	_, err = ReadProcessIdentity(0)
	assert.Error(t, err)
	_, err = ReadProcessIdentity(1000000000)
	assert.Error(t, err)
}

// The command name is embedded in /proc/<pid>/stat inside parentheses and can
// contain both spaces and parentheses, which breaks naive field splitting.
func TestReadProcessIdentityHandlesCommWithSpacesAndParens(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "we ird (name)")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 5\n"), 0o755))

	cmd := exec.Command(script)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	id, err := ReadProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)
	assert.NotZero(t, id.StartTime)
	assert.Equal(t, LivenessAlive, id.Status())
}

func TestProcessIdentityStatus(t *testing.T) {
	self, err := ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)
	assert.Equal(t, LivenessAlive, self.Status())

	// A live pid whose start time does not match is a recycled number, not
	// our process. Reporting it as alive would make callers wait forever on a
	// stranger; reporting it as gone is what lets them make progress.
	recycled := ProcessIdentity{Pid: self.Pid, StartTime: self.StartTime + 1}
	assert.Equal(t, LivenessGone, recycled.Status())

	// No start time recorded: the pid is alive but we cannot say whose it is.
	// This must not be reported as gone.
	assert.Equal(t, LivenessUnknown, ProcessIdentity{Pid: self.Pid}.Status())

	assert.Equal(t, LivenessGone, ProcessIdentity{Pid: 1000000000, StartTime: 1}.Status())
	assert.Equal(t, LivenessGone, ProcessIdentity{Pid: 0}.Status())
}

func TestWaitIdentityGone(t *testing.T) {
	cmd := exec.Command("sleep", "0.15")
	require.NoError(t, cmd.Start())
	id, err := ReadProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, WaitIdentityGone(ctx, id))
	_ = cmd.Wait()
}

func TestWaitIdentityGoneRefusesUnknown(t *testing.T) {
	// A pid with no recorded start time is unknown, not gone. WaitProcessGone
	// would happily return nil here once the number looked free; this must not.
	//
	// It is unknown on every read rather than only the first one, so the
	// refusal has to come from the caller's deadline: one failed /proc read is
	// not a verdict, and reporting it as one spends a cleanup budget on an
	// error that usually clears by itself.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := WaitIdentityGone(ctx, ProcessIdentity{Pid: os.Getpid()})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond,
		"a single failed read must not be reported before the context is done")
}

func TestWaitIdentityGoneHonorsCancel(t *testing.T) {
	cmd := exec.Command("sleep", "5")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	id, err := ReadProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err = WaitIdentityGone(ctx, id)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// A proc root is threaded through every read about a pid, so that a diagnostic
// pointed at a fake tree is not silently described by the host's own processes.
func TestReadProcessIdentityAtReadsTheGivenProcRoot(t *testing.T) {
	procRoot := t.TempDir()
	pid := os.Getpid()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"),
		[]byte(strconv.Itoa(pid)+" (fake) S "+strings.Repeat("0 ", 18)+"777\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "comm"), []byte("fake-shim\n"), 0o644))

	id, err := ReadProcessIdentityAt(procRoot, pid)
	require.NoError(t, err)
	assert.Equal(t, uint64(777), id.StartTime)
	assert.Equal(t, LivenessAlive, id.Status(), "liveness must be re-read from the same tree")
	assert.Equal(t, "fake-shim", ProcessCommAt(procRoot, pid))

	// An empty root means the host's own process table, which reports a real
	// start time rather than the fake one.
	host, err := ReadProcessIdentityAt("", pid)
	require.NoError(t, err)
	assert.NotEqual(t, uint64(777), host.StartTime)
	assert.Equal(t, LivenessAlive, host.Status())
}
