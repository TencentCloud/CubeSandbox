// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"fmt"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	reserveMu sync.Mutex
	// reserved is the space promised to running prepares, by blob directory.
	reserved = map[string]int64{}
	// availableBytes is swapped in tests.
	availableBytes = func(dir string) (int64, error) {
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err != nil {
			return 0, err
		}
		return int64(st.Bavail) * int64(st.Bsize), nil
	}
)

// ReserveDisk reserves bytes of free space on the filesystem of dir for the
// blobs a prepare is about to download, counting what concurrent prepares
// already reserved. When the space is not there it fails before anything is
// downloaded, with an error that wraps ENOSPC so the create reports
// NoSpaceLeftOnDevice and the scheduler tries another node.
//
// The estimate errs on the safe side among prepares: concurrent prepares
// that lack the same blob each reserve it although it is stored once, and a
// prepare that starts while another downloads counts that download twice, in
// its reservation and in the space already used. A node near full may
// therefore refuse a prepare that would have fit. Other writers to the
// filesystem are not accounted for.
func ReserveDisk(dir string, bytes int64) (func(), error) {
	if bytes <= 0 {
		return func() {}, nil
	}
	dir = filepath.Clean(dir)
	avail, err := availableBytes(dir)
	if err != nil {
		return nil, fmt.Errorf("check free space for EROFS blobs in %s: %w", dir, err)
	}
	reserveMu.Lock()
	defer reserveMu.Unlock()
	if free := avail - reserved[dir]; free < bytes {
		return nil, fmt.Errorf("EROFS blobs need %d bytes in %s, %d are free (%d reserved by other prepares): %w",
			bytes, dir, max(free, 0), reserved[dir], syscall.ENOSPC)
	}
	reserved[dir] += bytes
	var once sync.Once
	return func() {
		once.Do(func() {
			reserveMu.Lock()
			defer reserveMu.Unlock()
			reserved[dir] -= bytes
			if reserved[dir] <= 0 {
				delete(reserved, dir)
			}
		})
	}, nil
}
