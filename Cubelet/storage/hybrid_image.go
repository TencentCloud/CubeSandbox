// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const (
	// Cloud Hypervisor requires virtio-pmem backing sizes to be 2 MiB aligned
	// (size % 0x20_0000 == 0); 2 MiB is also a multiple of Cubestor's 4 KiB
	// block size.
	cubestorPmemAlignBytes        = 2 << 20
	cubestorImportWaitPollDelay   = 250 * time.Millisecond
	cubestorImportWaitMaxDuration = 10 * time.Minute
)

// EnsureSharedImageVolume makes sure the shared read-only image volume exists
// in Cubestor's shared baseline. If missing, it downloads the ext4 via fetch
// into a deterministic per-volume staging file, aligns it to 2 MiB (for
// virtio-pmem + DAX), runs `cubestorcli import`, and removes the staging file.
func (s *HybridStore) EnsureSharedImageVolume(ctx context.Context, name string, fetch func(ctx context.Context, dstPath string) error) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	unlock := s.nameLocks.lock(name)
	defer unlock()

	info, err := s.infoOverlay(ctx, s.sharedImageInfoDir(), name)
	if err == nil && info.full {
		return nil
	}
	if err != nil && !errors.Is(err, ErrCowObjectMissing) {
		if !isCubestorHeaderInProgressError(err) {
			return fmt.Errorf("check cubestor image volume %s: %w", name, err)
		}
		if waitErr := s.waitSharedVolumeFull(ctx, name); waitErr == nil {
			return nil
		} else if !errors.Is(waitErr, ErrCowObjectMissing) {
			return fmt.Errorf("wait cubestor image volume %s: %w", name, waitErr)
		}
	} else if err == nil && !info.full {
		if waitErr := s.waitSharedVolumeFull(ctx, name); waitErr == nil {
			return nil
		} else if !errors.Is(waitErr, ErrCowObjectMissing) {
			return fmt.Errorf("wait cubestor image volume %s: %w", name, waitErr)
		}
	}
	if fetch == nil {
		return fmt.Errorf("cubestor image volume %s missing and no fetcher provided", name)
	}
	return s.importSharedImageLocked(ctx, name, fetch)
}

func (s *HybridStore) importSharedImageLocked(ctx context.Context, name string, fetch func(ctx context.Context, dstPath string) error) error {
	stageDir := s.localDir
	if stageDir == "" {
		stageDir = os.TempDir()
	}
	// Deterministic path under nameLocks avoids leaking random temp files;
	// clean up both the staging file and any partial .download on exit.
	stagePath := filepath.Join(stageDir, ".import-"+name+".ext4")
	defer func() {
		_ = os.Remove(stagePath)
		_ = os.Remove(stagePath + ".download")
	}()

	if err := fetch(ctx, stagePath); err != nil {
		return fmt.Errorf("download ext4 for cubestor image %s: %w", name, err)
	}
	if err := alignFileToBlockSize(stagePath, cubestorPmemAlignBytes); err != nil {
		return fmt.Errorf("align ext4 for cubestor image %s: %w", name, err)
	}

	// Drop any stale unattached local overlay left by an interrupted prior run
	// so `cubestorcli import` does not fail O_CREAT|O_EXCL on localDir/<name>.
	if s.localDir != "" {
		if dev, devErr := s.findDevice(ctx, name); devErr == nil && dev == "" {
			_ = os.Remove(filepath.Join(s.localDir, name))
		}
	}

	importArgs := []string{"import", "--file", stagePath, "--name", name, "--type", CubestorVolumeTypeImage}
	if s.verifyCRC {
		importArgs = append(importArgs, "--verify")
	}
	if s.configPath == "" {
		importArgs = append(importArgs, "--dir", s.sharedDir, "--local-dir", s.localDir)
	}
	if _, err := s.command(ctx, importArgs...); err != nil {
		// Another node may have started importing the same artifact concurrently.
		if isCubestorImportConflictError(err) {
			if waitErr := s.waitSharedVolumeFull(ctx, name); waitErr == nil {
				return nil
			}
		}
		return fmt.Errorf("import cubestor image %s: %w", name, err)
	}
	return nil
}

func (s *HybridStore) sharedImageInfoDir() string {
	if s.configPath != "" {
		return ""
	}
	return s.sharedDir
}

func isCubestorHeaderInProgressError(err error) bool {
	if errors.Is(err, errCubestorInfoIncomplete) {
		return true
	}
	var cliErr *cubestorCLIError
	if !errors.As(err, &cliErr) {
		return false
	}
	switch cliErr.Code {
	case cubestorErrVolumeBusy:
		return true
	case cubestorErrVolumeCorrupt, cubestorErrIOError, cubestorErrUnsupported:
	default:
		return false
	}
	// Concurrent `import` does not yet have a dedicated structured code in
	// cubestorcli (an active peer writer can surface as an incomplete/unwritten
	// header), so check known header diagnostics on cliErr.Message only.
	msg := strings.ToLower(cliErr.Message)
	return strings.Contains(msg, "byte order does not match") ||
		strings.Contains(msg, "not a cubestor image") ||
		strings.Contains(msg, "unsupported cubestor header size") ||
		(strings.Contains(msg, "read header") && strings.Contains(msg, "input/output error")) ||
		strings.Contains(msg, "invalid header") ||
		strings.Contains(msg, "bad magic") ||
		strings.Contains(msg, "short read") ||
		strings.Contains(msg, "truncated") ||
		strings.Contains(msg, "eof")
}

func isCubestorImportConflictError(err error) bool {
	return errors.Is(err, ErrCowObjectAlreadyExists) ||
		isCubestorErrorCode(err, cubestorErrVolumeAlreadyExists, cubestorErrVolumeBusy)
}

// waitSharedVolumeFull polls infoOverlay while a concurrent peer import is
// streaming the shared object. Returns nil once FULL, ErrCowObjectMissing if
// the peer cleaned up a failed import, or the underlying hard/timeout error.
func (s *HybridStore) waitSharedVolumeFull(ctx context.Context, name string) error {
	waitLimit := s.syncTimeout
	if waitLimit <= 0 {
		waitLimit = cubestorImportWaitMaxDuration
	}
	deadline := time.Now().Add(waitLimit)
	dir := s.sharedImageInfoDir()
	for {
		info, err := s.infoOverlay(ctx, dir, name)
		if err == nil && info.full {
			return nil
		}
		if errors.Is(err, ErrCowObjectMissing) {
			return err
		}
		if err != nil && !isCubestorHeaderInProgressError(err) {
			return err
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("timed out waiting for shared image %s", name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cubestorImportWaitPollDelay):
		}
	}
}

func alignFileToBlockSize(path string, blockSize int64) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	size := info.Size()
	if size <= 0 {
		return fmt.Errorf("file %s is empty", filepath.Base(path))
	}
	if rem := size % blockSize; rem != 0 {
		if err := os.Truncate(path, size+(blockSize-rem)); err != nil {
			return err
		}
	}
	return nil
}

// AttachSharedImageVolume attaches an already-published shared image volume on
// this node (marking a missing local overlay with --readonly --reclaimable
// during attach) and returns its block device path and 2 MiB-aligned virtual size.
func (s *HybridStore) AttachSharedImageVolume(ctx context.Context, name string) (string, uint64, error) {
	device, err := s.ResolveReadOnlyDevPath(ctx, name, cowKindVolume)
	if err != nil {
		return "", 0, err
	}
	size, err := s.GetSizeBytes(ctx, name)
	if err != nil {
		// Do not detach on transient GetSizeBytes errors: ResolveReadOnlyDevPath may
		// have reused an already-attached device shared by live sandboxes.
		return "", 0, err
	}
	if size == 0 || size%cubestorPmemAlignBytes != 0 {
		detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = s.DeactivateByKind(detachCtx, name, cowKindVolume)
		return "", 0, fmt.Errorf("cubestor image volume %s size %d is not 2 MiB aligned for virtio-pmem", name, size)
	}
	return device, size, nil
}

// DeactivateSharedImageVolume detaches the local block device for a shared
// image volume on this node without deleting the shared baseline.
func (s *HybridStore) DeactivateSharedImageVolume(ctx context.Context, name string) error {
	return s.DeactivateByKind(ctx, name, cowKindVolume)
}

// DeleteSharedImageVolume detaches (if attached on this node) and removes the
// shared image volume from local and shared storage. Missing volumes succeed.
func (s *HybridStore) DeleteSharedImageVolume(ctx context.Context, name string) error {
	return s.DeleteByKind(ctx, name, cowKindVolume)
}

func requireHybridStore() (*HybridStore, error) {
	store, err := requireCowStoreFor(cow.BackendCubestor)
	if err != nil {
		return nil, err
	}
	hybrid, ok := store.(*HybridStore)
	if !ok {
		return nil, fmt.Errorf("cubestor backend store has unexpected type %T", store)
	}
	return hybrid, nil
}

// EnsureCubestorImageVolume ensures a shared ext4 image volume exists in
// Cubestor's shared baseline. Variable hook allows unit tests without cubestorcli.
var EnsureCubestorImageVolume = func(ctx context.Context, volumeName string, fetch func(context.Context, string) error) error {
	hybrid, err := requireHybridStore()
	if err != nil {
		return err
	}
	return hybrid.EnsureSharedImageVolume(ctx, volumeName, fetch)
}

// AttachCubestorImageVolume attaches a shared ext4 image volume on this node.
var AttachCubestorImageVolume = func(ctx context.Context, volumeName string) (string, uint64, error) {
	hybrid, err := requireHybridStore()
	if err != nil {
		return "", 0, err
	}
	return hybrid.AttachSharedImageVolume(ctx, volumeName)
}

// DeactivateCubestorImageVolume detaches a shared ext4 image volume on this
// node without deleting the shared baseline.
var DeactivateCubestorImageVolume = func(ctx context.Context, volumeName string) error {
	hybrid, err := requireHybridStore()
	if err != nil {
		return err
	}
	return hybrid.DeactivateSharedImageVolume(ctx, volumeName)
}

// DeleteCubestorImageVolume detaches and deletes a shared ext4 image volume.
var DeleteCubestorImageVolume = func(ctx context.Context, volumeName string) error {
	hybrid, err := requireHybridStore()
	if err != nil {
		return err
	}
	return hybrid.DeleteSharedImageVolume(ctx, volumeName)
}
