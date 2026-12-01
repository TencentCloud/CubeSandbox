// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// fileInUse reports whether anything else has path open or mapped. It takes
// a write lease on the inode; any other open or mapping conflicts, including
// one behind a bind mount or in another PID namespace.
//
// The answer can be stale once the file is closed. The caller keeps the file
// on a conflict (EAGAIN) or any fcntl error; Go ignores the lease-break
// SIGIO. On overlayfs a mapping is not seen, and a missing file returns
// os.ErrNotExist.
func fileInUse(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }() // read-only, and closing drops the lease
	for {
		_, err = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.EAGAIN) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("lease %s: %w", path, err)
	}
	return false, nil
}
