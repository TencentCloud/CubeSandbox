// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"os/exec"
	"testing"
	"time"
)

func TestReapProcessIdentityRejectsReusedPIDAndReapsMatchingRuntime(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	id, err := ReadProcessIdentity(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	stale := id
	stale.StartTime++
	if err := ReapProcessIdentity(ctx, stale); err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) {
			t.Skipf("pidfds unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if id.Status() != LivenessAlive {
		t.Fatal("a mismatched saved identity killed a live process")
	}
	if err := ReapProcessIdentity(ctx, id); err != nil {
		t.Fatal(err)
	}
	if id.Status() != LivenessGone {
		t.Fatal("the matching runtime still owns resources")
	}
}
