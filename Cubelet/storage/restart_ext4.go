// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// ErrExt4RepairUnrecoverable stops the restart: e2fsck left errors on the
// disk (exit bit 4), or ext4RepairMaxPasses did not reach a clean result.
var ErrExt4RepairUnrecoverable = errors.New("ext4 repair unrecoverable")

// Per-pass cap when the caller context has no tighter deadline.
// Tests shorten this.
var restartExt4RepairTimeout = 60 * time.Second

// Recheck until the disk is clean, then boot.
const ext4RepairMaxPasses = 3

const (
	ext4ExitCorrected = 1 << 0
	ext4ExitReboot    = 1 << 1
	ext4ExitLeftDirty = 1 << 2
)

// Tests replace this.
var runExt4Fsck = utils.ExecVCtx

func (l *local) repairRetainedRootfs(ctx context.Context, sandboxID string) error {
	if l == nil || sandboxID == "" {
		return nil
	}
	info, err := l.readBackendFileInfo(ctx, sandboxID)
	if err != nil && errors.Is(err, ErrCowObjectMissing) {
		info, err = l.readBackendFileInfoRaw(ctx, sandboxID)
	}
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return nil
		}
		return fmt.Errorf("restart repair rootfs %s: %w", sandboxID, err)
	}
	if info == nil {
		return nil
	}
	if err := l.resolveDynamicVolumePaths(ctx, info); err != nil {
		return fmt.Errorf("restart repair rootfs %s: %w", sandboxID, err)
	}
	targets, err := retainedRootfsTargets(sandboxID, info.Volumes)
	if err != nil {
		return err
	}
	var repaired error
	for _, vol := range targets {
		if err := repairExt4AfterCrash(ctx, vol.FilePath); err != nil {
			log.G(ctx).Errorf("restart repair ext4 %s (%s): %v", vol.FilePath, vol.VolumeName, err)
			repaired = errors.Join(repaired, err)
			continue
		}
		log.G(ctx).Warnf("restart repair ext4 %s (%s) done", vol.FilePath, vol.VolumeName)
	}
	return repaired
}

// Cubecow rootfs is only sb-<sandboxID>-rootfs-genN. A node that does not
// use cubecow still has a default-medium ext4 with no volume name.
func retainedRootfsTargets(sandboxID string, vols map[string]*BackendFileInfo) ([]*BackendFileInfo, error) {
	prefix := fmt.Sprintf("sb-%s-rootfs-gen", sandboxID)
	var cow []*BackendFileInfo
	var plain []*BackendFileInfo
	for _, vol := range vols {
		if vol == nil || strings.TrimSpace(vol.FilePath) == "" {
			continue
		}
		if strings.HasPrefix(vol.VolumeName, prefix) {
			cow = append(cow, vol)
			continue
		}
		if vol.VolumeName == "" && vol.Type == "ext4" && vol.Medium == cubebox.StorageMedium_StorageMediumDefault {
			plain = append(plain, vol)
		}
	}
	if len(cow) > 1 {
		return nil, fmt.Errorf("multiple cubecow rootfs candidates for sandbox %s", sandboxID)
	}
	if len(cow) == 1 {
		return cow, nil
	}
	return plain, nil
}

// Exit 1, 2, or 3 (1|2) changed the disk and needs another check.
func ext4RepairAccepted(exitCode int) bool {
	if exitCode <= 0 || ext4RepairUnrecoverable(exitCode) {
		return false
	}
	return exitCode&(ext4ExitCorrected|ext4ExitReboot) != 0 &&
		exitCode&^(ext4ExitCorrected|ext4ExitReboot) == 0
}

// e2fsck runs under the caller context. A destroy deadline or a sibling
// step cancels it with SIGKILL; that attempt stays retryable and the next
// destroy runs e2fsck -fy again.
func repairExt4AfterCrash(ctx context.Context, path string) error {
	return repairExt4(ctx, path, true)
}

// repairSnapshotRootfs replays the journal of a rootfs cloned from a
// crash-consistent snapshot before boot. A quiesced capture leaves a clean
// filesystem, so the call is a no-op there.
func repairSnapshotRootfs(ctx context.Context, path string) error {
	started := time.Now()
	err := repairExt4(ctx, path, false)
	log.G(ctx).Infof("snapshot rootfs repair %s took %s (err=%v)", path, time.Since(started).Round(time.Millisecond), err)
	return err
}

// repairExt4 runs e2fsck until the disk is clean. force=true is the
// same-host restart policy (full check); force=false replays the journal and
// only checks the rest if the superblock says the filesystem is dirty.
func repairExt4(ctx context.Context, path string, force bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	ext4, err := hasExt4Superblock(path)
	if err != nil {
		return err
	}
	if !ext4 {
		return nil
	}
	label := "snapshot repair ext4"
	if force {
		label = "restart repair ext4"
	}
	var lastCode int
	var lastOut, lastErr string
	for pass := 1; pass <= ext4RepairMaxPasses; pass++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("e2fsck %s: %w", path, err)
		}
		passCtx, cancel := context.WithTimeout(ctx, restartExt4RepairTimeout)
		stdout, stderr, err := runExt4Fsck(passCtx, ext4FsckArgs(path, force))
		passErr := passCtx.Err()
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("e2fsck %s: %w stdout=%s stderr=%s", path, ctxErr, trimFsckOutput(stdout), trimFsckOutput(stderr))
		}
		if passErr != nil {
			return fmt.Errorf("e2fsck %s: %w stdout=%s stderr=%s", path, passErr, trimFsckOutput(stdout), trimFsckOutput(stderr))
		}
		code, ok := ext4FsckExitCode(err)
		if !ok {
			return fmt.Errorf("e2fsck %s: %w stdout=%s stderr=%s", path, err, trimFsckOutput(stdout), trimFsckOutput(stderr))
		}
		line := fmt.Sprintf("%s %s pass %d/%d exit %d: %s", label, path, pass, ext4RepairMaxPasses, code, trimFsckOutput(stdout))
		if code == 0 {
			log.G(ctx).Infof("%s", line)
			return nil
		}
		log.G(ctx).Warnf("%s", line)
		lastCode, lastOut, lastErr = code, stdout, stderr
		if ext4RepairUnrecoverable(code) {
			return fmt.Errorf("%w: e2fsck %s exit %d stdout=%s stderr=%s", ErrExt4RepairUnrecoverable, path, code, trimFsckOutput(stdout), trimFsckOutput(stderr))
		}
		if !ext4RepairAccepted(code) {
			return fmt.Errorf("e2fsck %s exit %d stdout=%s stderr=%s", path, code, trimFsckOutput(stdout), trimFsckOutput(stderr))
		}
	}
	return fmt.Errorf("%w: e2fsck %s still exit %d after %d passes stdout=%s stderr=%s",
		ErrExt4RepairUnrecoverable, path, lastCode, ext4RepairMaxPasses, trimFsckOutput(lastOut), trimFsckOutput(lastErr))
}

// ext4FsckArgs keeps the two repair policies in one place so a caller cannot
// accidentally pick "force" for an on-demand import.
func ext4FsckArgs(path string, force bool) []string {
	flags := "-y"
	if force {
		flags = "-fy"
	}
	return []string{"e2fsck", flags, path}
}

func ext4FsckExitCode(err error) (int, bool) {
	if err == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

func trimFsckOutput(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const max = 240
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func ext4RepairUnrecoverable(exitCode int) bool {
	return exitCode > 0 && exitCode&ext4ExitLeftDirty != 0
}

// hasExt4Superblock reads the little-endian magic at offset 0x438.
// A non-ext4 retained disk must not be passed to e2fsck -fy.
func hasExt4Superblock(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	var magic [2]byte
	if _, err := f.ReadAt(magic[:], 0x438); err != nil {
		return false, fmt.Errorf("read ext4 superblock %s: %w", path, err)
	}
	return binary.LittleEndian.Uint16(magic[:]) == 0xEF53, nil
}
