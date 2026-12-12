// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package reflink shares file extents between files on a reflink-capable
// filesystem (XFS with reflink=1, btrfs) with FICLONERANGE, and probes a
// directory for that capability.
package reflink

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ErrUnsupported means the platform has no FICLONERANGE.
var ErrUnsupported = errors.New("reflink is not supported on this platform")

// The probe clones like composing a layered EROFS image does: whole 4 KiB
// blocks of a blob placed at a 4 KiB aligned offset that is not a multiple of
// a larger block. A filesystem whose block size exceeds 4 KiB refuses it.
const (
	probeSize   = 8192
	probeOffset = 4096
)

// probeClone is the clone Probe makes; tests swap it to see the arguments.
var probeClone = CloneRange

// Probe reports whether files created in dir can share extents at 4 KiB
// granularity: it writes an 8 KiB file, clones it to offset 4096 of a second
// file and removes both. A nil error means composing works in dir.
func Probe(dir string) (err error) {
	src, err := os.CreateTemp(dir, ".reflink-probe-src-*")
	if err != nil {
		return fmt.Errorf("create reflink probe in %s: %w", dir, withoutPath(err))
	}
	defer func() {
		src.Close()
		os.Remove(src.Name())
	}()
	dst, err := os.CreateTemp(dir, ".reflink-probe-dst-*")
	if err != nil {
		return fmt.Errorf("create reflink probe in %s: %w", dir, withoutPath(err))
	}
	defer func() {
		dst.Close()
		os.Remove(dst.Name())
	}()
	block := make([]byte, probeSize)
	for i := range block {
		block[i] = byte(i)
	}
	if _, err := src.Write(block); err != nil {
		return fmt.Errorf("write reflink probe in %s: %w", dir, withoutPath(err))
	}
	if err := probeClone(dst, src, probeOffset, probeSize); err != nil {
		return fmt.Errorf("reflink probe in %s: %w", dir, err)
	}
	return nil
}

// withoutPath drops the random temporary file name from a file error, so a
// probe that keeps failing the same way reports the same error.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
