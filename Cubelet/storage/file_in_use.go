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

// fileInUse reports whether anything else has path open or mapped. It asks
// the kernel for a write lease, which is granted only when no other open file
// refers to the inode, instead of walking /proc. A mapping keeps its file open
// after the descriptor is closed, so a VM that mapped the disk counts, and so
// does a holder in another mount or PID namespace or behind a bind mount. The
// check is one open and one fcntl on path; it does not depend on how many
// processes run on the node or touch any other file.
//
// The lease is released when the file is closed on return, so the answer can
// be out of date by the time the caller acts on it. Some older kernels also
// refuse the lease while anything else references the inode, which only makes
// the caller keep the file. On overlayfs a mapping holds the file underneath,
// so a file mapped and then closed there is not seen; sandbox disks are on xfs.
// A missing file is returned as an error that matches os.ErrNotExist.
func fileInUse(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }() // read-only, and closing drops the lease
	_, err = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK)
	if errors.Is(err, unix.EAGAIN) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("lease %s: %w", path, err)
	}
	return false, nil
}
