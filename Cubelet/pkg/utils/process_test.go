// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package utils

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessExists(t *testing.T) {
	flag := ProcessExists(1)
	assert.True(t, flag)

	flag = ProcessExists(1000000000)
	assert.False(t, flag)
}

// TestProcessExistsDoesNotBlock ensures one probe answers a live process.
func TestProcessExistsDoesNotBlock(t *testing.T) {
	start := time.Now()
	flag := ProcessExists(os.Getpid())
	elapsed := time.Since(start)

	assert.True(t, flag)
	assert.Less(t, elapsed, 200*time.Millisecond,
		"ProcessExists must not busy-wait on a live process")
}

func TestProcessExistsRejectsNonPositivePid(t *testing.T) {
	orig := processKill
	t.Cleanup(func() { processKill = orig })

	var probed int32
	processKill = func(int, syscall.Signal) error {
		atomic.AddInt32(&probed, 1)
		return nil
	}

	assert.False(t, ProcessExists(0))
	assert.False(t, ProcessExists(-1))
	assert.Zero(t, atomic.LoadInt32(&probed),
		"a non-positive pid must never reach kill(2)")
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
			assert.Equal(t, tc.want, ProcessExists(12345))
		})
	}
}

// TestProcessExistsCountsUnreapedZombieAsHeld: kill(pid, 0) succeeds on a
// zombie, while the /proc identity reads it as gone.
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

	assert.True(t, ProcessExists(pid), "kill(0) succeeds on a zombie")
}

// TestProcessHeld pins the release-decision semantics.
func TestProcessHeld(t *testing.T) {
	self, err := ReadProcessIdentity(os.Getpid())
	require.NoError(t, err)

	assert.True(t, ProcessHeld(self.Pid, self.Pid, self.StartTime),
		"the pinned incarnation is still running")

	// A mismatched start time is a recycled number.
	assert.False(t, ProcessHeld(self.Pid, self.Pid, self.StartTime+1))

	// Records that do not pin the pid fall back to the bare probe.
	assert.True(t, ProcessHeld(self.Pid, self.Pid+1, self.StartTime),
		"a diverged record falls back to the bare probe")
	assert.True(t, ProcessHeld(self.Pid, self.Pid, 0),
		"a legacy record falls back to the bare probe")

	assert.False(t, ProcessHeld(1000000000, 1000000000, 1))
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

// fakeProcStat is the content of a /proc/<pid>/stat with the given state,
// thread count and start time.
func fakeProcStat(pid int, state string, threads int, startTime uint64) []byte {
	return []byte(fmt.Sprintf("%d (fake) %s %s%d 0 %d\n", pid, state, strings.Repeat("0 ", 16), threads, startTime))
}

func writeFakeProcStat(t *testing.T, procRoot string, pid int, state string, threads int, startTime uint64) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), fakeProcStat(pid, state, threads, startTime), 0o644))
}

// The main thread of a process can exit before its other threads do. /proc
// then shows the process as a zombie while those threads still hold its fds.
func TestProcessIdentityStatusOfZombieWithThreadsLeft(t *testing.T) {
	procRoot := t.TempDir()
	const pid = 4242

	writeFakeProcStat(t, procRoot, pid, "Z", 3, 777)
	id, err := ReadProcessIdentityAt(procRoot, pid)
	require.NoError(t, err)
	assert.Equal(t, LivenessAlive, id.Status(), "threads are left, so the fds may still be held")
	assert.Equal(t, LivenessUnknown, ProcessIdentity{Pid: pid, procRoot: procRoot}.Status(),
		"no start time was recorded, so it cannot be told whose threads these are")
	assert.Equal(t, LivenessGone, ProcessIdentity{Pid: pid, StartTime: 778, procRoot: procRoot}.Status(),
		"a recycled number is not our process")

	writeFakeProcStat(t, procRoot, pid, "Z", 1, 777)
	assert.Equal(t, LivenessGone, id.Status(), "only the zombie itself is left")
}

func TestProcessIdentityStatusRefusesUnreadableThreadCount(t *testing.T) {
	procRoot := t.TempDir()
	const pid = 4243
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"),
		[]byte(strconv.Itoa(pid)+" (fake) Z "+strings.Repeat("0 ", 16)+"x 0 777\n"), 0o644))

	assert.Equal(t, LivenessUnknown, ProcessIdentity{Pid: pid, StartTime: 777, procRoot: procRoot}.Status())
}

// The wait runs on a fake clock, so the result does not depend on how fast the
// machine is.
func TestWaitIdentityGoneWaitsForTheThreadsOfAZombie(t *testing.T) {
	procRoot := t.TempDir()
	const pid = 4244
	writeFakeProcStat(t, procRoot, pid, "Z", 2, 777)
	id, err := ReadProcessIdentityAt(procRoot, pid)
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := WaitIdentityGone(ctx, id)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "still running")

		ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- WaitIdentityGone(ctx, id) }()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the wait ended with a thread left: %v", err)
		default:
		}

		// The last thread exits.
		writeFakeProcStat(t, procRoot, pid, "Z", 1, 777)
		require.NoError(t, <-done)
	})
}

const zombieLeaderChildEnv = "CUBELET_TEST_ZOMBIE_LEADER_CHILD"

// A child started with zombieLeaderChildEnv set ends its main thread and keeps
// its other threads until stdin is closed. init runs on the main thread.
func init() {
	if os.Getenv(zombieLeaderChildEnv) != "1" {
		return
	}
	go func() {
		_, _ = os.Stdin.Read(make([]byte, 1))
		os.Exit(0)
	}()
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

// The same case on a real process: its main thread has exited and /proc shows
// a zombie, while the threads that are left still share the fd table.
func TestProcessIdentityStatusOfRealZombieWithThreadsLeft(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), zombieLeaderChildEnv+"=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	id, err := ReadProcessIdentity(pid)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		st, err := readProcStatAt(procRootDefault, pid)
		return err == nil && st.state == 'Z'
	}, 10*time.Second, 5*time.Millisecond, "the main thread of the child must exit")
	st, err := readProcStatAt(procRootDefault, pid)
	require.NoError(t, err)
	require.Greater(t, st.threads, 1, "the other threads of the child are still there")
	assert.Equal(t, LivenessAlive, id.Status(), "threads are left, so the fds may still be held")

	// The other threads exit.
	require.NoError(t, stdin.Close())
	require.Eventually(t, func() bool { return id.Status() == LivenessGone },
		10*time.Second, 5*time.Millisecond, "only the zombie itself is left")
}
