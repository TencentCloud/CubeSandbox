// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/moby/sys/mountinfo"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"golang.org/x/sys/unix"
)

var hostDirBasePath = "/data/cubelet/hostdir"

const hostDirMountTimeout = 3 * time.Second

const hostDirMountBinary = "/usr/bin/mount"

// hostDirMountFDSource is the fd the mount helper sees when it receives the
// already-opened hostdir source through ExtraFiles.
const hostDirMountFDSource = "/proc/self/fd/3"

var runHostDirCommand = defaultRunHostDirCommand

var runHostDirMountWithFD = defaultRunHostDirMountWithFD

var (
	listHostDirMounts = mountinfo.GetMounts
	unmountHostDir    = unix.Unmount
	lstatHostDir      = os.Lstat
	openat2HostDir    = unix.Openat2
	openHostDirFile   = openHostDirSource
)

// hostDirOpenTimeout bounds source path resolution, which runs in-process and
// can block on an unhealthy FUSE or hard NFS mount just like the bind step.
var hostDirOpenTimeout = hostDirMountTimeout

// maxStackedHostDirMounts bounds the per-mountpoint unmount loop.
const maxStackedHostDirMounts = 64

type HostDirBackendInfo struct {
	VolumeName string `json:"volume_name"`

	ShareDir string `json:"share_dir"`

	BindPath string `json:"bind_path"`

	ReadOnly bool `json:"read_only"`
}

func defaultRunHostDirCommand(ctx context.Context, name string, args ...string) error {
	return runHostDirCommandWithExtraFile(ctx, nil, name, args...)
}

func defaultRunHostDirMountWithFD(ctx context.Context, name string, srcFile *os.File, args ...string) error {
	return runHostDirCommandWithExtraFile(ctx, srcFile, name, args...)
}

func runHostDirCommandWithExtraFile(ctx context.Context, extra *os.File, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if extra != nil {
		// ExtraFiles[0] becomes fd 3 in the child; the source path is then
		// resolved through the open directory fd instead of a string path.
		cmd.ExtraFiles = []*os.File{extra}
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s %v: %w", name, args, err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		if stderr.Len() > 0 {
			return fmt.Errorf("%w: %s", err, stderr.String())
		}
		return err
	case <-ctx.Done():
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return ctx.Err()
	}
}

// openHostDirSource opens hostPath as a directory fd without following any
// symbolic link below allowedRoot. allowedRoot is the operator-configured
// host-mount prefix supplied by CubeMaster; opening the prefix itself may
// follow operator-managed symlinks (for example /data -> /mnt/ssd/data), but
// every path component under it is resolved without following symlinks. When
// allowedRoot is empty (rolling upgrade from an older CubeMaster), validation
// is anchored at "/" instead.
//
// Trust boundary: the allowed root path and its ancestors are trusted, operator
// controlled locations. Sandboxes must not be able to rename or replace them;
// CubeMaster anchors at the broadest matching prefix so a nested prefix that
// another allowed prefix exposes is never used as the anchor.
//
// The returned fd is mounted through
// /proc/self/fd/3 with --no-canonicalize, so replacing the path with a symlink
// after this check can never change what gets bind mounted.
func openHostDirSource(hostPath, allowedRoot string) (*os.File, error) {
	if hostPath == "" || !filepath.IsAbs(hostPath) {
		return nil, fmt.Errorf("hostPath %q must be an absolute path", hostPath)
	}
	for _, part := range strings.Split(hostPath, "/") {
		if part == ".." {
			return nil, fmt.Errorf("hostPath %q must not contain \"..\"", hostPath)
		}
	}
	cleaned := filepath.Clean(hostPath)
	if cleaned == "/" {
		return nil, fmt.Errorf("hostPath must not be the filesystem root")
	}

	rootPath := "/"
	rel := strings.TrimPrefix(cleaned, "/")
	if allowedRoot != "" {
		if !filepath.IsAbs(allowedRoot) {
			return nil, fmt.Errorf("allowed root %q must be an absolute path", allowedRoot)
		}
		for _, part := range strings.Split(allowedRoot, "/") {
			if part == ".." {
				return nil, fmt.Errorf("allowed root %q must not contain \"..\"", allowedRoot)
			}
		}
		cleanedRoot := filepath.Clean(allowedRoot)
		if cleanedRoot == "/" {
			return nil, fmt.Errorf("allowed root must not be the filesystem root")
		}
		var err error
		rel, err = filepath.Rel(cleanedRoot, cleaned)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil, fmt.Errorf("hostPath %q is not under allowed root %q", hostPath, cleanedRoot)
		}
		rootPath = cleanedRoot
	}

	rootFd, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open allowed root %q: %w", rootPath, err)
	}
	defer unix.Close(rootFd)

	fd, err := openHostDirBelow(rootFd, rel)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) {
			return nil, fmt.Errorf("hostPath %q must be reachable from allowed root %q without symlinks: %w", hostPath, rootPath, err)
		}
		if errors.Is(err, unix.ENOTDIR) {
			return nil, fmt.Errorf("hostPath %q must be a directory: %w", hostPath, err)
		}
		return nil, fmt.Errorf("open hostPath %q: %w", hostPath, err)
	}
	return os.NewFile(uintptr(fd), cleaned), nil
}

const hostDirOpenFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC

// openHostDirSourceBounded runs openHostDirSource under hostDirOpenTimeout and
// ctx so an unhealthy mount under the allowed prefix cannot block sandbox
// creation. On timeout or cancellation the lookup keeps running in the
// background until the filesystem answers; a late successful fd is closed.
func openHostDirSourceBounded(ctx context.Context, hostPath, allowedRoot string) (*os.File, error) {
	type openResult struct {
		file *os.File
		err  error
	}
	open := openHostDirFile
	done := make(chan openResult, 1)
	go func() {
		f, err := open(hostPath, allowedRoot)
		done <- openResult{file: f, err: err}
	}()

	openCtx, cancel := context.WithTimeout(ctx, hostDirOpenTimeout)
	defer cancel()

	select {
	case r := <-done:
		return r.file, r.err
	case <-openCtx.Done():
		go func() {
			if r := <-done; r.file != nil {
				_ = r.file.Close()
			}
		}()
		err := openCtx.Err()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("open hostPath %q timed out after %s: %w", hostPath, hostDirOpenTimeout, err)
		}
		return nil, fmt.Errorf("open hostPath %q canceled: %w", hostPath, err)
	}
}

// openHostDirBelow opens rel below the pinned rootFd without following any
// symbolic link. It uses openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) when
// available, and falls back to walking each path component with
// openat(O_NOFOLLOW) on kernels older than 5.6 (or where openat2 is blocked),
// which provides the same guarantee with pre-5.6 primitives.
func openHostDirBelow(rootFd int, rel string) (int, error) {
	fd, err := openat2HostDir(rootFd, rel, &unix.OpenHow{
		Flags:   hostDirOpenFlags,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM) {
		return -1, err
	}
	return openHostDirBelowByComponent(rootFd, rel)
}

func openHostDirBelowByComponent(rootFd int, rel string) (int, error) {
	if rel == "." {
		return openHostDirComponent(rootFd, ".")
	}
	curFd := rootFd
	owned := false
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if owned {
				unix.Close(curFd)
			}
			return -1, unix.EINVAL
		}
		nextFd, err := openHostDirComponent(curFd, part)
		if owned {
			unix.Close(curFd)
		}
		if err != nil {
			return -1, err
		}
		curFd = nextFd
		owned = true
	}
	if !owned {
		return openHostDirComponent(rootFd, ".")
	}
	return curFd, nil
}

// openHostDirComponent opens one path component without O_DIRECTORY, so with
// O_PATH|O_NOFOLLOW a symlink is opened as itself and fstat can report it as
// ELOOP instead of the kernel's ambiguous ENOTDIR.
func openHostDirComponent(dirFd int, name string) (int, error) {
	fd, err := unix.Openat(dirFd, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return fd, nil
	case unix.S_IFLNK:
		unix.Close(fd)
		return -1, unix.ELOOP
	default:
		unix.Close(fd)
		return -1, unix.ENOTDIR
	}
}

func bindHostDir(ctx context.Context, srcFile *os.File, bindDest string, readOnly bool) error {
	srcPath := srcFile.Name()
	mountCtx, cancel := context.WithTimeout(ctx, hostDirMountTimeout)
	defer cancel()

	if err := runHostDirMountWithFD(mountCtx, hostDirMountBinary, srcFile, "--no-canonicalize", "--rbind", hostDirMountFDSource, bindDest); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("bind mount %s -> %s timed out after %s: %w", srcPath, bindDest, hostDirMountTimeout, err)
		}
		if errors.Is(err, context.Canceled) {
			return fmt.Errorf("bind mount %s -> %s canceled: %w", srcPath, bindDest, err)
		}
		return fmt.Errorf("bind mount %s -> %s: %w", srcPath, bindDest, err)
	}

	if !readOnly {
		return nil
	}

	remountCtx, remountCancel := context.WithTimeout(ctx, hostDirMountTimeout)
	defer remountCancel()

	if err := runHostDirCommand(remountCtx, hostDirMountBinary, "-o", "remount,bind,ro", bindDest); err != nil {
		// Undo the rw bind so a failed ro remount never leaves a writable mount behind.
		_ = unmountHostDir(bindDest, unix.MNT_DETACH)
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("remount ro %s timed out after %s: %w", bindDest, hostDirMountTimeout, err)
		}
		if errors.Is(err, context.Canceled) {
			return fmt.Errorf("remount ro %s canceled: %w", bindDest, err)
		}
		return fmt.Errorf("remount ro %s: %w", bindDest, err)
	}
	return nil
}

func hasHostDirVolumes(req *cubebox.RunCubeSandboxRequest) bool {
	if req == nil {
		return false
	}
	for _, v := range req.GetVolumes() {
		if v.GetVolumeSource().GetHostDirVolumes() != nil {
			return true
		}
	}
	return false
}

// detectStaleFuseBinds inspects existing mounts under sandboxDir and records
// FUSE mountpoints whose backing daemon has disconnected (ENOTCONN). Non-FUSE
// mounts (e.g. hard NFS or local binds) are never statted so they cannot block.
func detectStaleFuseBinds(sandboxDir string) map[string]bool {
	mounts, err := listHostDirMounts(mountinfo.PrefixFilter(sandboxDir))
	if err != nil || len(mounts) == 0 {
		return nil
	}
	var stale map[string]bool
	for _, m := range mounts {
		if m == nil || m.Mountpoint == "" {
			continue
		}
		if m.FSType != "fuse" && !strings.HasPrefix(m.FSType, "fuse.") {
			continue
		}
		if _, statErr := lstatHostDir(m.Mountpoint); errors.Is(statErr, syscall.ENOTCONN) {
			if stale == nil {
				stale = make(map[string]bool)
			}
			stale[m.Mountpoint] = true
		}
	}
	return stale
}

// resetSandboxHostDirBinds inspects any existing FUSE binds under the
// sandbox's hostdir root for ENOTCONN, then detaches all mounts under that
// root so the caller can rebuild a clean single-layer bind view.
func resetSandboxHostDirBinds(sandboxID string) (map[string]bool, error) {
	if err := pathutil.ValidateSafeID(sandboxID); err != nil {
		return nil, err
	}
	resolvedBase, err := filepath.EvalSymlinks(hostDirBasePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve hostdir base %s: %w", hostDirBasePath, err)
	}
	sandboxDir := filepath.Join(resolvedBase, sandboxID)
	fi, err := os.Lstat(sandboxDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat sandbox hostdir %s: %w", sandboxDir, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("sandbox hostdir %s is not a directory", sandboxDir)
	}
	stale := detectStaleFuseBinds(sandboxDir)
	if err := detachHostDirMounts(sandboxDir); err != nil {
		return nil, fmt.Errorf("detach hostdir mounts under %s: %w", sandboxDir, err)
	}
	return stale, nil
}

func (l *local) ensureRetainedHostDirVolumes(ctx context.Context, opts *workflow.CreateContext, info *StorageInfo) (bool, error) {
	if opts == nil || opts.ReqInfo == nil || info == nil {
		return false, nil
	}
	sandboxID := opts.SandboxID
	if sandboxID == "" {
		sandboxID = info.SandboxID
	}
	if sandboxID == "" {
		return false, fmt.Errorf("ensureRetainedHostDirVolumes: sandbox ID is empty")
	}

	dirty := false
	for _, v := range opts.ReqInfo.GetVolumes() {
		hdv := v.GetVolumeSource().GetHostDirVolumes()
		if hdv == nil {
			continue
		}
		for _, src := range hdv.GetVolumeSources() {
			if err := validateHostDirSourceName(src.GetName()); err != nil {
				return dirty, fmt.Errorf("ensureRetainedHostDirVolumes: %w", err)
			}
			if src.GetHostPath() == "" {
				return dirty, fmt.Errorf("ensureRetainedHostDirVolumes: volume %q has empty host_path", src.GetName())
			}

			key := v.GetName() + "/" + src.GetName()
			var shareDir, bindDest string
			var readOnly bool
			if existing := info.HostDirBackendInfos[key]; existing != nil {
				shareDir = existing.ShareDir
				bindDest = existing.BindPath
				readOnly = existing.ReadOnly
			}
			if bindDest == "" {
				roStr := "rw"
				for _, c := range opts.ReqInfo.GetContainers() {
					for _, vm := range c.GetVolumeMounts() {
						if vm.GetName() == v.GetName() && vm.GetReadonly() {
							roStr = "ro"
							readOnly = true
						}
					}
				}
				shareDir = filepath.Join(hostDirBasePath, sandboxID, roStr)
				bindDest = filepath.Join(shareDir, src.GetName())
				if info.HostDirBackendInfos == nil {
					info.HostDirBackendInfos = make(map[string]*HostDirBackendInfo)
				}
				info.HostDirBackendInfos[key] = &HostDirBackendInfo{
					VolumeName: v.GetName(),
					ShareDir:   shareDir,
					BindPath:   bindDest,
					ReadOnly:   readOnly,
				}
				dirty = true
			}

			if err := os.MkdirAll(bindDest, 0755); err != nil {
				return dirty, fmt.Errorf("ensureRetainedHostDirVolumes: mkdir %s: %w", bindDest, err)
			}
			log.G(ctx).Infof("[hostdir] restart binding %s -> %s (ro=%v)", src.GetHostPath(), bindDest, readOnly)
			srcFile, err := openHostDirSourceBounded(ctx, src.GetHostPath(), src.GetAllowedRoot())
			if err != nil {
				return dirty, fmt.Errorf("ensureRetainedHostDirVolumes: volume %q: %w", src.GetName(), err)
			}
			err = bindHostDir(ctx, srcFile, bindDest, readOnly)
			srcFile.Close()
			if err != nil {
				return dirty, fmt.Errorf("ensureRetainedHostDirVolumes: %w", err)
			}
		}
	}
	return dirty, nil
}

func (l *local) prepareHostDirVolume(ctx context.Context, opts *workflow.CreateContext,
	v *cubebox.Volume, result *StorageInfo) error {

	hdv := v.GetVolumeSource().GetHostDirVolumes()
	if hdv == nil {
		return nil
	}

	sandboxID := opts.SandboxID
	if sandboxID == "" {
		return fmt.Errorf("prepareHostDirVolume: sandbox ID is empty")
	}

	if result.HostDirBackendInfos == nil {
		result.HostDirBackendInfos = make(map[string]*HostDirBackendInfo)
	}

	for _, src := range hdv.GetVolumeSources() {
		if err := validateHostDirSourceName(src.GetName()); err != nil {
			return fmt.Errorf("prepareHostDirVolume: %w", err)
		}
		if src.GetHostPath() == "" {
			return fmt.Errorf("prepareHostDirVolume: volume %q has empty host_path", src.GetName())
		}

		srcFile, err := openHostDirSourceBounded(ctx, src.GetHostPath(), src.GetAllowedRoot())
		if err != nil {
			return fmt.Errorf("prepareHostDirVolume: volume %q: %w", src.GetName(), err)
		}

		err = func() error {
			defer srcFile.Close()

			roStr := "rw"
			readOnly := false
			for _, c := range opts.ReqInfo.GetContainers() {
				for _, vm := range c.GetVolumeMounts() {
					if vm.GetName() == v.GetName() && vm.GetReadonly() {
						roStr = "ro"
						readOnly = true
					}
				}
			}

			shareDir := filepath.Join(hostDirBasePath, sandboxID, roStr)

			bindDest := filepath.Join(shareDir, src.GetName())

			if err := os.MkdirAll(bindDest, 0755); err != nil {
				return fmt.Errorf("prepareHostDirVolume: mkdir %s: %w", bindDest, err)
			}

			key := v.GetName() + "/" + src.GetName()
			result.HostDirBackendInfos[key] = &HostDirBackendInfo{
				VolumeName: v.GetName(),
				ShareDir:   shareDir,
				BindPath:   bindDest,
				ReadOnly:   readOnly,
			}

			log.G(ctx).Infof("[hostdir] binding %s -> %s (ro=%v)", src.GetHostPath(), bindDest, readOnly)
			if err := bindHostDir(ctx, srcFile, bindDest, readOnly); err != nil {
				return fmt.Errorf("prepareHostDirVolume: %w", err)
			}

			log.G(ctx).Infof("[hostdir] bound %s -> %s (ro=%v, shareDir=%s)",
				src.GetHostPath(), bindDest, readOnly, shareDir)
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

// validateHostDirSourceName requires a single path segment, so a volume stays
// inside its own directory under the share dir.
func validateHostDirSourceName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("volume source name %q must be a single path segment", name)
	}
	return nil
}

func (l *local) cleanupHostDirVolumes(ctx context.Context, info *StorageInfo) error {
	if info == nil || info.SandboxID == "" || len(info.HostDirBackendInfos) == 0 {
		return nil
	}
	if err := pathutil.ValidateSafeID(info.SandboxID); err != nil {
		return fmt.Errorf("cleanupHostDirVolumes: %w", err)
	}

	// Resolve symlinks on the parent (hostDirBasePath and its ancestors) only,
	// not on the per-sandbox leaf component. The kernel records fully resolved
	// mountpoints in /proc/self/mountinfo, so when any ancestor of
	// hostDirBasePath is a symlink (e.g. /data -> /mnt/ssd/data),
	// mountinfo prefix matching would otherwise miss the mounts.
	//
	// We deliberately do NOT EvalSymlinks the leaf <sandboxID>: if that
	// component were ever replaced by a symlink, resolving it would make
	// cleanup follow the link. Keeping the leaf unresolved means we only
	// unlink the symlink itself.
	resolvedBase, err := filepath.EvalSymlinks(hostDirBasePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("cleanupHostDirVolumes: resolve %s: %w", hostDirBasePath, err)
	}
	sandboxDir := filepath.Join(resolvedBase, info.SandboxID)

	fi, err := os.Lstat(sandboxDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("cleanupHostDirVolumes: stat %s: %w", sandboxDir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(sandboxDir); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cleanupHostDirVolumes: remove %s: %w", sandboxDir, err)
		}
		return nil
	}
	if !fi.IsDir() {
		return fmt.Errorf("cleanupHostDirVolumes: refusing to remove non-directory %s", sandboxDir)
	}

	if err := detachHostDirMounts(sandboxDir); err != nil {
		log.G(ctx).Warnf("cleanupHostDirVolumes: skip remove %s: %v", sandboxDir, err)
		return err
	}
	if err := ensureNoHostDirMounts(ctx, sandboxDir); err != nil {
		return err
	}
	if err := removeEmptyHostDirTree(sandboxDir); err != nil {
		log.G(ctx).Warnf("cleanupHostDirVolumes: remove %s: %v; leftover files or mounts must be removed manually before destroy can succeed", sandboxDir, err)
		return err
	}
	return nil
}

// ensureNoHostDirMounts fails closed when mountinfo still lists a mount at or
// under sandboxDir after detach. It does not stat the mountpoint: a deleted
// FUSE source makes lstat return ENOENT while the mount is still live.
func ensureNoHostDirMounts(ctx context.Context, sandboxDir string) error {
	remaining, err := listHostDirMounts(mountinfo.PrefixFilter(sandboxDir))
	if err != nil {
		return fmt.Errorf("cleanupHostDirVolumes: list mounts under %s: %w", sandboxDir, err)
	}
	paths := uniqueMountpoints(remaining)
	if len(paths) == 0 {
		return nil
	}
	log.G(ctx).Warnf("cleanupHostDirVolumes: mounts remain under %s: %v; detach them inside the cubelet mount namespace: nsenter -t %d -m umount -l <path>",
		sandboxDir, paths, os.Getpid())
	return fmt.Errorf("cleanupHostDirVolumes: mounts remain under %s: %s", sandboxDir, strings.Join(paths, ", "))
}

// removeEmptyHostDirTree removes sandboxDir bottom-up with os.Remove (rmdir)
// only. Callers must run detachHostDirMounts and ensureNoHostDirMounts first:
// this function does not independently probe mount points, and relies on
// aborting on any non-directory entry plus rmdir-only removal to ensure host
// files are never deleted.
func removeEmptyHostDirTree(sandboxDir string) error {
	var dirs []string
	err := filepath.WalkDir(sandboxDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return fmt.Errorf("refusing to remove unexpected non-directory entry %s in hostdir staging tree", path)
		}
		dirs = append(dirs, path)
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("rmdir %s: %w", dirs[i], err)
		}
	}
	return nil
}

func uniqueMountpoints(mounts []*mountinfo.Info) []string {
	seen := make(map[string]struct{}, len(mounts))
	paths := make([]string, 0, len(mounts))
	for _, m := range mounts {
		if m == nil || m.Mountpoint == "" {
			continue
		}
		if _, ok := seen[m.Mountpoint]; ok {
			continue
		}
		seen[m.Mountpoint] = struct{}{}
		paths = append(paths, m.Mountpoint)
	}
	return paths
}

// detachHostDirMounts lazily unmounts every mount that mountinfo lists at or
// below sandboxDir, deepest first, repeating on each mountpoint until none is
// left so stacked mounts are removed too. It must not stat the mountpoints: when
// the source of a FUSE-backed bind is deleted, lstat/statfs on the mountpoint
// fail with ENOENT, which makes stat-based checks (utils.IsMountPoint, and
// containerd's mount.UnmountAll) treat a live mount as absent. umount2 still
// resolves such a mountpoint, so it is called on the mountinfo path directly.
func detachHostDirMounts(sandboxDir string) error {
	mounts, err := listHostDirMounts(mountinfo.PrefixFilter(sandboxDir))
	if err != nil {
		return fmt.Errorf("list mounts under %s: %w", sandboxDir, err)
	}

	targets := uniqueMountpoints(mounts)
	sort.SliceStable(targets, func(i, j int) bool {
		return len(targets[i]) > len(targets[j])
	})

	for _, target := range targets {
		for i := 0; ; i++ {
			if i == maxStackedHostDirMounts {
				return fmt.Errorf("unmount %s: still mounted after %d attempts", target, i)
			}
			err := unmountHostDir(target, unix.MNT_DETACH)
			if err == nil {
				continue
			}
			if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
				break
			}
			return fmt.Errorf("unmount %s: %w", target, err)
		}
	}
	return nil
}
