// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package snapshotusage measures referenced filesystem allocation. Shared CoW
// extents remain shared: these numbers are not exclusive or reclaimable bytes.
package snapshotusage

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
)

// Files measures regular files and directories, without following symlinks or
// crossing filesystems. Hardlinks are counted once across all paths in a call.
// The entry limit bounds metadata traversal. Failure never returns a partial sum.
func Files(ctx context.Context, paths ...string) (uint64, error) {
	type inode struct {
		dev uint64
		ino uint64
	}
	seen := map[inode]bool{}
	var total uint64
	entries := 0
	for _, root := range paths {
		if root == "" {
			return 0, fmt.Errorf("missing storage path")
		}
		var device uint64
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			entries++
			if entries > 10000 {
				return fmt.Errorf("metadata entry limit exceeded")
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() && !info.IsDir() {
				return fmt.Errorf("unsupported file type at %s", path)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Blocks < 0 {
				return fmt.Errorf("allocated blocks unavailable")
			}
			if path == root {
				device = uint64(stat.Dev)
			}
			if uint64(stat.Dev) != device {
				return fmt.Errorf("storage path crosses filesystems")
			}
			key := inode{uint64(stat.Dev), stat.Ino}
			if seen[key] {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			seen[key] = true
			blocks := uint64(stat.Blocks)
			if blocks > (math.MaxUint64-total)/512 {
				return fmt.Errorf("allocated size overflow")
			}
			total += blocks * 512
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

// File requires a regular backing file; block devices do not expose allocation.
func File(ctx context.Context, path string) (uint64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("backing path is not a regular file")
	}
	return Files(ctx, path)
}
