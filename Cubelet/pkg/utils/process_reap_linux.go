// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// ReapProcessIdentity pins the process with a pidfd before checking its saved
// incarnation. Never fall back to signaling a bare, potentially recycled PID.
func ReapProcessIdentity(ctx context.Context, id ProcessIdentity) error {
	if id.Pid <= 1 || id.Pid == os.Getpid() || id.StartTime == 0 || normalizeProcRoot(id.procRoot) != procRootDefault {
		return fmt.Errorf("refuse to reap invalid runtime identity %d", id.Pid)
	}
	fd, err := unix.PidfdOpen(id.Pid, 0)
	if err != nil {
		if id.Status() == LivenessGone {
			return nil
		}
		return fmt.Errorf("pin runtime pid %d: %w", id.Pid, err)
	}
	defer unix.Close(fd)
	switch id.Status() {
	case LivenessGone:
		return nil
	case LivenessUnknown:
		return fmt.Errorf("runtime pid %d identity is unresolved", id.Pid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && err != unix.ESRCH {
		return fmt.Errorf("reap runtime pid %d: %w", id.Pid, err)
	}
	return WaitIdentityGone(ctx, id)
}
