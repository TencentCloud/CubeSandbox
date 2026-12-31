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

var runHostDirCommand = defaultRunHostDirCommand

var (
	listHostDirMounts = mountinfo.GetMounts
	unmountHostDir    = unix.Unmount
	lstatHostDir      = os.Lstat
)

// maxStackedHostDirMounts bounds the per-mountpoint unmount loop.
const maxStackedHostDirMounts = 64

type HostDirBackendInfo struct {
	VolumeName string `json:"volume_name"`

	ShareDir string `json:"share_dir"`

	BindPath string `json:"bind_path"`

	ReadOnly bool `json:"read_only"`
}

func defaultRunHostDirCommand(ctx context.Context, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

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

func bindHostDir(ctx context.Context, srcPath, bindDest string, readOnly bool) error {
	mountCtx, cancel := context.WithTimeout(ctx, hostDirMountTimeout)
	defer cancel()

	if err := runHostDirCommand(mountCtx, hostDirMountBinary, "--rbind", srcPath, bindDest); err != nil {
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
			if err := bindHostDir(ctx, src.GetHostPath(), bindDest, readOnly); err != nil {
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
		if err := bindHostDir(ctx, src.GetHostPath(), bindDest, readOnly); err != nil {
			return fmt.Errorf("prepareHostDirVolume: %w", err)
		}

		log.G(ctx).Infof("[hostdir] bound %s -> %s (ro=%v, shareDir=%s)",
			src.GetHostPath(), bindDest, readOnly, shareDir)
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
