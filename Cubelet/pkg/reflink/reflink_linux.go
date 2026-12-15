// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//go:build linux

package reflink

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// CloneRange shares length bytes of src, from its start, at dstOffset in dst
// (FICLONERANGE). Both files must be on the same reflink-capable filesystem;
// offsets and length must be block aligned, except that length may end at
// the end of src. There is no copy fallback: a failure is reported.
func CloneRange(dst, src *os.File, dstOffset, length int64) error {
	if dstOffset < 0 || length <= 0 {
		return fmt.Errorf("FICLONERANGE: invalid range offset=%d length=%d", dstOffset, length)
	}
	err := unix.IoctlFileCloneRange(int(dst.Fd()), &unix.FileCloneRange{
		Src_fd:      int64(src.Fd()),
		Src_offset:  0,
		Src_length:  uint64(length),
		Dest_offset: uint64(dstOffset),
	})
	if err != nil {
		return fmt.Errorf("FICLONERANGE: %w", err)
	}
	return nil
}
