// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
)

// removeXfsSourceProfileIfGone removes only the exact fixed source's training
// sidecar after native deletion. Reflink clones share their origin directory;
// deleting that directory recursively would destroy live sibling sources.
func removeXfsSourceProfileIfGone(name string) error {
	name = strings.TrimSpace(name)
	// Optional source training registers only tpl/snap memory objects. Avoid
	// scanning the pool for sandbox disks and ordinary rootfs deletion.
	if (!strings.HasPrefix(name, "tpl-tpl-") && !strings.HasPrefix(name, "tpl-snap-")) || !strings.HasSuffix(name, "-memory") {
		return nil
	}
	if err := pathutil.ValidateSafeID(name); err != nil {
		return nil
	}
	root, _, ok := reflinkCleanupRoots()
	if !ok {
		return nil
	}
	volumes := filepath.Join(root, reflinkVolumesDirName)
	info, err := os.Lstat(volumes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	entries, err := os.ReadDir(volumes)
	if err != nil {
		return err
	}
	var profiles []string
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if err := pathutil.ValidateSafeID(entry.Name()); err != nil {
			continue
		}
		parent, err := pathutil.ValidatePathUnderBase(volumes, filepath.Join(volumes, entry.Name()))
		if err != nil {
			continue
		}
		// A native success/NotFound is insufficient if another object incarnation
		// still has a body. Never remove profiles while that source is present.
		if _, err := os.Lstat(filepath.Join(parent, name)); err == nil {
			return nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		profile := filepath.Join(parent, name+".cow-pages.json")
		info, err := os.Lstat(profile)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("refusing to remove non-file source profile %q", profile)
		}
		profiles = append(profiles, profile)
	}
	for _, profile := range profiles {
		parent := filepath.Dir(profile)
		if _, err := os.Lstat(filepath.Join(parent, name)); err == nil {
			return nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Remove unlinks a profile symlink itself; it does not follow its target.
		if err := os.Remove(profile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Native deletion may have left an origin directory because the sidecar
		// was its last entry. Only rmdir an empty directory, preserving siblings.
		if err := os.Remove(parent); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			return err
		}
	}
	return nil
}
