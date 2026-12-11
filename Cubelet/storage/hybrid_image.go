// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

	full, err := s.isSharedVolumeFull(ctx, name)
	if err == nil && full {
		return nil
	}
	// If another node is currently streaming sharedDir/<name>, `info` may see
	// an incomplete header until import finishes; wait for it before importing.
	if err != nil {
		if waitErr := s.waitSharedVolumeFull(ctx, name); waitErr == nil {
			return nil
		}
		// Re-check whether the file vanished after a failed peer import; if so,
		// proceed with our own import below instead of failing immediately.
		full, recheckErr := s.isSharedVolumeFull(ctx, name)
		if recheckErr != nil {
			return fmt.Errorf("check cubestor image volume %s: %w", name, recheckErr)
		}
		if full {
			return nil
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
	// Deterministic path under nameLocks lets tryDownloadPmemFile resume a
	// partial .download across retries and avoids leaking random temp files.
	stagePath := filepath.Join(stageDir, ".import-"+name+".ext4")
	defer func() {
		_ = os.Remove(stagePath)
	}()

	if err := fetch(ctx, stagePath); err != nil {
		return fmt.Errorf("download ext4 for cubestor image %s: %w", name, err)
	}
	_ = os.Remove(stagePath + ".download")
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

	importArgs := []string{"import", "--file", stagePath, "--name", name}
	if s.verifyCRC {
		importArgs = append(importArgs, "--verify")
	}
	if s.configPath == "" {
		importArgs = append(importArgs, "--dir", s.sharedDir, "--local-dir", s.localDir)
	}
	if _, err := s.command(ctx, importArgs...); err != nil {
		// Another node may have started importing the same artifact concurrently.
		if waitErr := s.waitSharedVolumeFull(ctx, name); waitErr == nil {
			return nil
		}
		return fmt.Errorf("import cubestor image %s: %w", name, err)
	}
	return nil
}

// waitSharedVolumeFull polls isSharedVolumeFull while a concurrent peer import
// is streaming sharedDir/<name>. Returns nil once the shared file reaches FULL,
// or an error once the file disappears or the wait deadline expires.
func (s *HybridStore) waitSharedVolumeFull(ctx context.Context, name string) error {
	waitLimit := s.syncTimeout
	if waitLimit <= 0 {
		waitLimit = cubestorImportWaitMaxDuration
	}
	deadline := time.Now().Add(waitLimit)
	for {
		full, err := s.isSharedVolumeFull(ctx, name)
		if err == nil && full {
			return nil
		}
		if err == nil && !full {
			// File does not exist in sharedDir (peer import failed and cleaned up).
			if s.sharedDir != "" {
				if _, statErr := os.Stat(filepath.Join(s.sharedDir, name)); os.IsNotExist(statErr) {
					return fmt.Errorf("shared image %s absent", name)
				}
			}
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
// this node (materializing the local overlay automatically via cubestorcli
// attach) and returns its block device path and 2 MiB-aligned virtual size.
func (s *HybridStore) AttachSharedImageVolume(ctx context.Context, name string) (string, uint64, error) {
	device, err := s.ResolveDevPath(ctx, name, cowKindVolume)
	if err != nil {
		return "", 0, err
	}
	size, err := s.GetSizeBytes(ctx, name)
	if err != nil {
		return "", 0, err
	}
	if size == 0 || size%cubestorPmemAlignBytes != 0 {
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
