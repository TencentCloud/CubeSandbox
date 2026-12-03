// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	stdlog "log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/sys/mountinfo"
	coremount "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/core/mount"
	"golang.org/x/sys/unix"
)

const (
	stateMigrationStagingDir = ".state-migrate-staging"
	stateBootIDFileName      = ".boot_id"
	stateMaxUnmountAttempts  = 16
)

var (
	// Overridden in tests.
	systemBootIDPath = "/proc/sys/kernel/random/boot_id"

	// containerdTaskParentDirs are containerd task dirs that only reference shims.
	containerdTaskParentDirs = []string{
		"io.containerd.runtime.v2.task",
		"io.containerd.runtime.v2/task",
	}
)

// prepareStateDir keeps stateDir on its backing filesystem and migrates an
// existing tmpfs to the underlying directory before unmounting it.
//
// A failed migration keeps the tmpfs mounted and startup continues with the
// old state intact.
func prepareStateDir(stateDir string, tmpfsSizeExplicit bool) error {
	if tmpfsSizeExplicit {
		stdlog.Printf("deprecated: --state-tmpfs-size is ignored; %s is no longer mounted as tmpfs", stateDir)
	}

	resolved, err := coremount.CanonicalizePath(stateDir)
	if err != nil {
		stdlog.Printf("warn: resolve state dir %s: %v", stateDir, err)
		return nil
	}

	if info, err := lookupExactMount(resolved); err != nil {
		stdlog.Printf("warn: inspect state dir %s: %v", resolved, err)
	} else if info != nil && info.FSType == "tmpfs" {
		if err := migrateStateTmpfsToDisk(resolved); err != nil {
			stdlog.Printf("ERROR: migrate state from tmpfs %s to disk: %v; keeping tmpfs", resolved, err)
		}
	}

	if err := syncStateBootID(resolved); err != nil {
		stdlog.Printf("warn: update state boot id: %v", err)
	}
	return nil
}

type stateCopyStats struct {
	files, dirs, symlinks, fifos, sockets int
	bytes                                 int64
}

func migrateStateTmpfsToDisk(stateDir string) error {
	blocked, err := mountsUnder(stateDir)
	if err != nil {
		return fmt.Errorf("inspect submounts: %w", err)
	}
	if len(blocked) > 0 {
		// Leave the old layout in place when submounts exist.
		stdlog.Printf("WARN: skip state migration from tmpfs %s: active submounts %v", stateDir, blocked)
		return nil
	}

	parentDir := filepath.Dir(stateDir)
	baseName := filepath.Base(stateDir)
	tmpBind, err := os.MkdirTemp("", "cubelet-state-migrate-*")
	if err != nil {
		return fmt.Errorf("create bind dir: %w", err)
	}
	defer os.RemoveAll(tmpBind)

	// A non-recursive bind exposes the directory hidden under the tmpfs
	// without its submounts.
	if err := unix.Mount(parentDir, tmpBind, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s: %w", parentDir, err)
	}
	bindMounted := true
	defer func() {
		if bindMounted {
			_ = unix.Unmount(tmpBind, unix.MNT_DETACH)
		}
	}()
	if err := unix.Mount("", tmpBind, "", unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make %s private: %w", tmpBind, err)
	}

	underlayDir := filepath.Join(tmpBind, baseName)
	if err := os.MkdirAll(underlayDir, 0o711); err != nil {
		return fmt.Errorf("create underlay %s: %w", underlayDir, err)
	}

	// Staging is a sibling of the underlay, so entries move into place by
	// rename. A leftover staging dir is rebuilt.
	stagingDir := filepath.Join(tmpBind, stateMigrationStagingDir)
	if err := os.RemoveAll(stagingDir); err != nil {
		return fmt.Errorf("clean stale staging %s: %w", stagingDir, err)
	}
	if err := os.Mkdir(stagingDir, 0o700); err != nil {
		return fmt.Errorf("create staging %s: %w", stagingDir, err)
	}

	started := time.Now()
	stats, err := copyStateTree(stateDir, stagingDir)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return fmt.Errorf("copy state: %w", err)
	}

	// The tmpfs is still authoritative: the underlay only holds leftovers and
	// is replaced by the staged copy.
	if err := clearDirectory(underlayDir); err != nil {
		return fmt.Errorf("clear underlay %s: %w", underlayDir, err)
	}
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		return fmt.Errorf("read staging %s: %w", stagingDir, err)
	}
	for _, entry := range entries {
		src := filepath.Join(stagingDir, entry.Name())
		dst := filepath.Join(underlayDir, entry.Name())
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("move %s into place: %w", entry.Name(), err)
		}
	}
	if err := fsyncDir(underlayDir); err != nil {
		return fmt.Errorf("fsync underlay %s: %w", underlayDir, err)
	}
	if err := os.Remove(stagingDir); err != nil {
		return fmt.Errorf("remove staging %s: %w", stagingDir, err)
	}

	if err := unix.Unmount(tmpBind, unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount bind %s: %w", tmpBind, err)
	}
	bindMounted = false

	detached, err := unmountTmpfsLayers(stateDir)
	if err != nil {
		return err
	}
	stdlog.Printf("migrated state from tmpfs %s to disk: files=%d dirs=%d symlinks=%d fifos=%d sockets_skipped=%d bytes=%d took=%s detached=%t",
		stateDir, stats.files, stats.dirs, stats.symlinks, stats.fifos, stats.sockets,
		stats.bytes, time.Since(started).Round(time.Millisecond), detached)
	return nil
}

// unmountTmpfsLayers removes the visible tmpfs and any layers stacked below
// it. Busy mounts are detached.
func unmountTmpfsLayers(stateDir string) (bool, error) {
	detached := false
	for i := 0; i < stateMaxUnmountAttempts; i++ {
		info, err := lookupExactMount(stateDir)
		if err != nil {
			return detached, fmt.Errorf("inspect state mount: %w", err)
		}
		if info == nil || info.FSType != "tmpfs" {
			return detached, nil
		}
		if err := unix.Unmount(stateDir, 0); err != nil {
			if !errors.Is(err, unix.EBUSY) {
				return detached, fmt.Errorf("unmount tmpfs %s: %w", stateDir, err)
			}
			if err := unix.Unmount(stateDir, unix.MNT_DETACH); err != nil {
				return detached, fmt.Errorf("detach tmpfs %s: %w", stateDir, err)
			}
			detached = true
		}
	}
	return detached, fmt.Errorf("state dir %s is still tmpfs after %d unmount attempts", stateDir, stateMaxUnmountAttempts)
}

func copyStateTree(srcRoot, dstRoot string) (*stateCopyStats, error) {
	stats := &stateCopyStats{}
	var copiedDirs []string

	err := filepath.WalkDir(srcRoot, func(path string, entry iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == srcRoot {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}

		switch {
		case entry.IsDir():
			if err := os.Mkdir(dst, info.Mode().Perm()); err != nil {
				return fmt.Errorf("mkdir %s: %w", dst, err)
			}
			if err := copyOwnership(dst, info); err != nil {
				return err
			}
			copiedDirs = append(copiedDirs, dst)
			stats.dirs++
		case info.Mode()&iofs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
			if err := os.Symlink(target, dst); err != nil {
				return fmt.Errorf("symlink %s: %w", dst, err)
			}
			if err := copySymlinkOwnership(dst, info); err != nil {
				return err
			}
			stats.symlinks++
		case info.Mode()&iofs.ModeNamedPipe != 0:
			// Never open a FIFO: a reader blocks until a writer appears.
			if err := unix.Mkfifo(dst, uint32(info.Mode().Perm())); err != nil {
				return fmt.Errorf("mkfifo %s: %w", dst, err)
			}
			if err := copyOwnership(dst, info); err != nil {
				return err
			}
			stats.fifos++
		case info.Mode()&iofs.ModeSocket != 0:
			stdlog.Printf("skip socket during state migration: %s", path)
			stats.sockets++
		case info.Mode()&iofs.ModeDevice != 0 || info.Mode()&iofs.ModeCharDevice != 0:
			stdlog.Printf("skip device during state migration: %s", path)
		case info.Mode().IsRegular():
			n, err := copyStateFile(path, dst, info)
			if err != nil {
				return err
			}
			stats.files++
			stats.bytes += n
		default:
			stdlog.Printf("skip unsupported entry during state migration: %s", path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// fsync each directory after its children are copied.
	for i := len(copiedDirs) - 1; i >= 0; i-- {
		if err := fsyncDir(copiedDirs[i]); err != nil {
			return nil, fmt.Errorf("fsync %s: %w", copiedDirs[i], err)
		}
	}
	if err := fsyncDir(dstRoot); err != nil {
		return nil, fmt.Errorf("fsync %s: %w", dstRoot, err)
	}
	return stats, nil
}

func copyStateFile(src, dst string, info iofs.FileInfo) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", dst, err)
	}
	n, copyErr := io.Copy(out, in)
	if copyErr == nil {
		copyErr = out.Sync()
	}
	closeErr := out.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("copy %s: %w", src, copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close %s: %w", dst, closeErr)
	}
	if err := copyOwnership(dst, info); err != nil {
		return 0, err
	}
	// Chown clears setuid/setgid; restore the full mode afterwards.
	if err := os.Chmod(dst, info.Mode()); err != nil {
		return 0, fmt.Errorf("chmod %s: %w", dst, err)
	}
	return n, nil
}

func copyOwnership(path string, info iofs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if err := os.Chown(path, int(st.Uid), int(st.Gid)); err != nil {
		return fmt.Errorf("chown %s: %w", path, err)
	}
	return os.Chtimes(path, accessTime(st), info.ModTime())
}

func copySymlinkOwnership(path string, info iofs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if err := os.Lchown(path, int(st.Uid), int(st.Gid)); err != nil {
		return fmt.Errorf("lchown %s: %w", path, err)
	}
	return nil
}

func accessTime(st *syscall.Stat_t) time.Time {
	return time.Unix(st.Atim.Sec, st.Atim.Nsec)
}

func clearDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func fsyncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fsync(fd)
}

// syncStateBootID records the current boot and clears containerd task entries
// left by the previous boot.
//
// A boot change means every shim is gone. A process restart keeps boot_id
// unchanged, so live shims are never touched.
func syncStateBootID(stateDir string) error {
	raw, err := os.ReadFile(systemBootIDPath)
	if err != nil {
		return fmt.Errorf("read boot id: %w", err)
	}
	currentID := strings.TrimSpace(string(raw))
	if currentID == "" {
		return fmt.Errorf("boot id is empty")
	}

	bootIDPath := filepath.Join(stateDir, stateBootIDFileName)
	raw, err = os.ReadFile(bootIDPath)
	switch {
	case err == nil:
	case errors.Is(err, iofs.ErrNotExist):
		raw = nil
	default:
		return fmt.Errorf("read %s: %w", bootIDPath, err)
	}
	lastID := strings.TrimSpace(string(raw))

	if lastID != "" && lastID != currentID {
		cleanupRebootBundles(stateDir)
	}
	if lastID == currentID {
		return nil
	}
	return writeFileAtomic(bootIDPath, []byte(currentID+"\n"), 0o644)
}

func cleanupRebootBundles(stateDir string) {
	for _, rel := range containerdTaskParentDirs {
		root := filepath.Join(stateDir, rel)
		entries, err := os.ReadDir(root)
		if err != nil {
			if !errors.Is(err, iofs.ErrNotExist) {
				stdlog.Printf("warn: inspect %s: %v", root, err)
			}
			continue
		}
		for _, entry := range entries {
			child := filepath.Join(root, entry.Name())
			if mounted, err := mountinfo.Mounted(child); err != nil || mounted {
				stdlog.Printf("WARN: keep %s during dead bundle cleanup: mounted=%t err=%v", child, mounted, err)
				continue
			}
			submounts, err := mountsUnder(child)
			if err != nil || len(submounts) > 0 {
				stdlog.Printf("WARN: keep %s during dead bundle cleanup: submounts=%v err=%v", child, submounts, err)
				continue
			}
			if err := os.RemoveAll(child); err != nil {
				stdlog.Printf("warn: remove dead bundle %s: %v", child, err)
			}
		}
	}
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return fsyncDir(dir)
}

// mountsUnder returns every mountpoint below dir, including hidden layers.
func mountsUnder(dir string) ([]string, error) {
	infos, err := mountinfo.GetMounts(nil)
	if err != nil {
		return nil, err
	}
	prefix := dir + string(filepath.Separator)
	var blocked []string
	for _, info := range infos {
		if strings.HasPrefix(info.Mountpoint, prefix) {
			blocked = append(blocked, info.Mountpoint)
		}
	}
	sort.Strings(blocked)
	return blocked, nil
}

func lookupExactMount(mountpoint string) (*mountinfo.Info, error) {
	// Mountinfo stores resolved paths; a symlinked state dir would otherwise
	// hide its exact mount.
	resolved, err := coremount.CanonicalizePath(mountpoint)
	if err != nil {
		return nil, fmt.Errorf("canonicalize %s: %w", mountpoint, err)
	}
	return lookupVisibleExactMount(resolved)
}

// lookupVisibleExactMount returns nil unless the path is the exact visible
// mountpoint.
func lookupVisibleExactMount(mountpoint string) (*mountinfo.Info, error) {
	mountID, err := visibleMountID(mountpoint)
	if err != nil {
		return nil, fmt.Errorf("resolve visible mount at %s: %w", mountpoint, err)
	}
	mounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		return nil, fmt.Errorf("read mount table: %w", err)
	}
	for _, info := range mounts {
		if uint64(info.ID) == mountID {
			if info.Mountpoint != mountpoint {
				return nil, nil
			}
			return info, nil
		}
	}
	return nil, fmt.Errorf("visible mount ID %d at %s is absent from mount table", mountID, mountpoint)
}

// visibleMountID prefers statx and uses fdinfo on kernels without mount IDs.
func visibleMountID(path string) (uint64, error) {
	var st unix.Statx_t
	statErr := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_MNT_ID, &st)
	if statErr == nil && st.Mask&unix.STATX_MNT_ID != 0 {
		return st.Mnt_id, nil
	}
	id, fdErr := mountIDFromPathFD(path)
	if fdErr == nil {
		return id, nil
	}
	if statErr == nil {
		statErr = fmt.Errorf("statx mount ID unavailable")
	}
	return 0, errors.Join(fmt.Errorf("statx %s: %w", path, statErr), fmt.Errorf("fdinfo %s: %w", path, fdErr))
}

func mountIDFromPathFD(path string) (uint64, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "mnt_id:" {
			return strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("mount ID missing from fdinfo for %s", path)
}
