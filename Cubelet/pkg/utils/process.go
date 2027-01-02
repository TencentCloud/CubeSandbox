// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package utils

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// procRootDefault is where the kernel exposes the process table on a normal
// host. Callers that scan a different tree (tests, a container's view of the
// host) pass their own root so that every read about a pid — identity, comm
// and liveness — is answered from the same tree.
const procRootDefault = "/proc"

func normalizeProcRoot(procRoot string) string {
	if strings.TrimSpace(procRoot) == "" {
		return procRootDefault
	}
	return procRoot
}

// Liveness is deliberately three-valued. A bool cannot express "we could not
// find out", and treating that case as "gone" is what lets a still-running
// shim look dead to the destroy path.
type Liveness int

const (
	// LivenessUnknown means /proc could not be read. Callers must treat this
	// as "may still be holding resources" and refuse to release anything.
	LivenessUnknown Liveness = iota
	// LivenessGone means the pid is absent, a zombie with no thread left, or
	// belongs to a different incarnation than the one recorded.
	LivenessGone
	// LivenessAlive means the recorded incarnation still has a thread left.
	LivenessAlive
)

func (l Liveness) String() string {
	switch l {
	case LivenessGone:
		return "gone"
	case LivenessAlive:
		return "alive"
	default:
		return "unknown"
	}
}

// ProcessIdentity pins a pid to one incarnation. A bare pid is not an
// identity: Linux recycles pid numbers, so kill(pid, 0) succeeding only means
// *some* process holds that number today. StartTime (/proc/<pid>/stat field
// 22, in clock ticks since boot) never repeats for a reused pid, so a match
// means the very process we recorded rather than a stranger that inherited
// the number.
type ProcessIdentity struct {
	Pid       int
	StartTime uint64
	// procRoot records which /proc tree this identity was read from, so that
	// Status can re-read the same tree later. Empty means the real /proc. It
	// is deliberately unexported: identities are built with keyed literals of
	// Pid and StartTime all over the tree, and the zero value keeps meaning
	// "the host's own process table".
	procRoot string
}

// ReadProcessIdentity captures the identity of a currently running pid.
func ReadProcessIdentity(pid int) (ProcessIdentity, error) {
	return ReadProcessIdentityAt(procRootDefault, pid)
}

// ReadProcessIdentityAt is ReadProcessIdentity against an explicit proc root.
func ReadProcessIdentityAt(procRoot string, pid int) (ProcessIdentity, error) {
	if pid <= 1 {
		return ProcessIdentity{}, fmt.Errorf("invalid pid %d", pid)
	}
	root := normalizeProcRoot(procRoot)
	st, err := readProcStatAt(root, pid)
	if err != nil {
		return ProcessIdentity{}, err
	}
	return ProcessIdentity{Pid: pid, StartTime: st.startTime, procRoot: root}, nil
}

// Status reports whether the recorded incarnation is still running.
//
// Liveness comes from /proc rather than kill(pid, 0): /proc reports the
// process state and start time, which tell a zombie or a recycled number
// apart from our process.
//
// A zero StartTime means the caller never captured one (e.g. a record written
// by an older version). We cannot prove identity in that case, so a live pid
// is reported as LivenessUnknown rather than LivenessAlive — the caller has to
// decide, and the safe decision is to refuse. The same goes for a zombie with
// threads left.
func (id ProcessIdentity) Status() Liveness {
	if id.Pid <= 1 {
		return LivenessGone
	}
	st, err := readProcStatAt(normalizeProcRoot(id.procRoot), id.Pid)
	if err != nil {
		if os.IsNotExist(err) {
			return LivenessGone
		}
		return LivenessUnknown
	}
	if st.state == 'Z' && st.threads <= 1 {
		// A zombie holds no fds: it cannot keep a tap or a volume open, even
		// though the parent has not reaped it yet. That holds only when no
		// other thread is left: /proc shows Z as soon as the main thread has
		// exited, and the threads still exiting share the fd table until the
		// last of them is gone.
		return LivenessGone
	}
	if id.StartTime == 0 {
		return LivenessUnknown
	}
	if st.startTime != id.StartTime {
		// The number was recycled; our process is long gone.
		return LivenessGone
	}
	return LivenessAlive
}

// WaitIdentityGone blocks until the recorded incarnation has exited or ctx is
// done. An unknown state is an error, never a success: the caller asked us to
// confirm the process is gone, and we cannot.
//
// Unknown is retried rather than reported on the first read, because a failed
// /proc read says nothing about whether the process is still there. Reporting
// it straight away spends the caller's cleanup budget on one transient error
// and quarantines a sandbox that is not stuck; the deadline is what turns it
// into the fail-closed answer, and that answer still never claims the process
// exited.
func WaitIdentityGone(ctx context.Context, id ProcessIdentity) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if id.Status() == LivenessGone {
			return nil
		}
		select {
		case <-ctx.Done():
			if id.Status() == LivenessUnknown {
				return fmt.Errorf("process %d liveness unknown: refusing to assume it exited: %w",
					id.Pid, ctx.Err())
			}
			return fmt.Errorf("process %d still running: %w", id.Pid, ctx.Err())
		case <-ticker.C:
		}
	}
}

// ProcessComm returns the command name of a pid, or "" if it cannot be read.
// For operator-facing diagnostics only — never base a decision on it, since
// a recycled pid answers just as readily as the process you meant.
func ProcessComm(pid int) string {
	return ProcessCommAt(procRootDefault, pid)
}

// ProcessCommAt is ProcessComm against an explicit proc root.
func ProcessCommAt(procRoot string, pid int) string {
	b, err := os.ReadFile(filepath.Join(normalizeProcRoot(procRoot), strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

type procStat struct {
	state     byte   // field 3
	threads   int    // field 20, threads of the process that have not finished exiting
	startTime uint64 // field 22, clock ticks since boot
}

// readProcStat parses the fields of /proc/<pid>/stat that we care about.
//
// Fields 1 and 2 (pid and comm) cannot be split on whitespace: comm is an
// arbitrary command name wrapped in parentheses and may contain both spaces
// and parentheses. Everything after the last ')' is regular, and the first
// token there is field 3, so field 20 sits at index 17 and field 22 at 19.
func readProcStatAt(procRoot string, pid int) (procStat, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, err
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return procStat{}, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(string(b[i+2:]))
	const (
		threadsIndex   = 17
		startTimeIndex = 19
	)
	if len(fields) <= startTimeIndex {
		return procStat{}, fmt.Errorf("malformed /proc/%d/stat: %d fields after comm", pid, len(fields))
	}
	threads, err := strconv.Atoi(fields[threadsIndex])
	if err != nil {
		return procStat{}, fmt.Errorf("parse thread count of pid %d: %w", pid, err)
	}
	startTime, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil {
		return procStat{}, fmt.Errorf("parse start time of pid %d: %w", pid, err)
	}
	return procStat{state: fields[0][0], threads: threads, startTime: startTime}, nil
}

// processKill is the syscall edge; tests replace it, never in parallel.
var processKill = syscall.Kill

// ProcessExists reports whether the pid number is occupied, not whether the
// process is alive: a zombie and a recycled number both count. Only ESRCH
// means free; callers releasing resources must use ProcessHeld instead.
func ProcessExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	return !errors.Is(processKill(pid, syscall.Signal(0)), syscall.ESRCH)
}

// ProcessHeld reports whether pid may still hold resources. A record that
// pins pid to one incarnation is judged by /proc, where an unreadable read
// counts as held; otherwise it falls back to ProcessExists.
func ProcessHeld(pid, recordedPid int, recordedStartTime uint64) bool {
	if recordedPid == pid && recordedStartTime != 0 {
		return ProcessIdentity{Pid: pid, StartTime: recordedStartTime}.Status() != LivenessGone
	}
	return ProcessExists(pid)
}
