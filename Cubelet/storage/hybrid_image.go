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

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const (
	// Cloud Hypervisor requires virtio-pmem backing sizes to be 2 MiB aligned
	// (size % 0x20_0000 == 0); 2 MiB is also a multiple of Cubestor's 4 KiB
	// block size.
	cubestorPmemAlignBytes = 2 << 20
	cubestorMaxNodeIDLen   = 214
)

// EnsureSharedImageVolume makes sure the shared read-only image volume exists
// in Cubestor's shared baseline. If missing, it downloads the ext4 via fetch
// into a deterministic per-volume staging file, aligns it to 2 MiB (for
// virtio-pmem + DAX), runs `cubestorcli import` (which stages under a private
// temp name and publishes atomically via RENAME_NOREPLACE), and removes the
// staging file.
func (s *HybridStore) EnsureSharedImageVolume(ctx context.Context, name string, fetch func(ctx context.Context, dstPath string) error) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	unlock := s.nameLocks.lock(name)
	defer unlock()

	info, err := s.infoOverlay(ctx, s.sharedImageInfoDir(), name)
	if err == nil {
		if info.full {
			return nil
		}
		return fmt.Errorf("shared cubestor image volume %s is not FULL", name)
	}
	if !errors.Is(err, ErrCowObjectMissing) {
		return fmt.Errorf("check cubestor image volume %s: %w", name, err)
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
	// so `cubestorcli import` does not fail local preflight with EEXIST.
	if s.localDir != "" {
		if dev, devErr := s.findDevice(ctx, name); devErr == nil && dev == "" {
			_ = os.Remove(filepath.Join(s.localDir, name))
		}
	}

	importArgs := s.buildImportArgs(stagePath, name, CubestorVolumeTypeImage)
	if _, err := s.command(ctx, importArgs...); err != nil {
		// Another node published the volume atomically via RENAME_NOREPLACE.
		if isCubestorErrorCode(err, cubestorErrVolumeAlreadyExists) {
			if full, infoErr := s.isSharedVolumeFull(ctx, name); infoErr == nil && full {
				return nil
			}
		}
		return fmt.Errorf("import cubestor image %s: %w", name, err)
	}
	return nil
}

func (s *HybridStore) buildImportArgs(srcPath, name, volumeType string) []string {
	args := []string{
		"import",
		"--file", srcPath,
		"--name", name,
		"--node-id", cubestorImportNodeID(),
		"--type", volumeType,
	}
	if s.verifyCRC {
		args = append(args, "--verify")
	}
	if s.configPath == "" {
		args = append(args, "--dir", s.sharedDir, "--local-dir", s.localDir)
	}
	return args
}

func cubestorImportNodeID() string {
	id, err := utils.GetInstanceID()
	if err != nil {
		return "unknown"
	}
	return sanitizeCubestorNodeID(id)
}

func sanitizeCubestorNodeID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unknown"
	}
	var b strings.Builder
	for i := 0; i < len(raw) && b.Len() < cubestorMaxNodeIDLen; i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	id := b.String()
	if id == "." || id == ".." {
		return "unknown"
	}
	return id
}

func (s *HybridStore) sharedImageInfoDir() string {
	if s.configPath != "" {
		return ""
	}
	return s.sharedDir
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

// AcquireSharedImageVolume attaches an already-published shared image volume on
// this node, verifies its 2 MiB virtio-pmem alignment, and records a
// sandbox-owned reference in the managed image pool (pinning one read-only FD
// while referenced and detaching the device after the idle TTL once all
// sandboxes release it).
func (s *HybridStore) AcquireSharedImageVolume(ctx context.Context, name, sandbox string) (string, uint64, string, error) {
	if err := validateCubestorName(name); err != nil {
		return "", 0, "", err
	}
	sandbox = strings.TrimSpace(sandbox)
	if sandbox == "" {
		return "", 0, "", errors.New("missing image ref owner")
	}
	if err := ctx.Err(); err != nil {
		return "", 0, "", err
	}

	// Cleanup needs the name write lock, so run it after both unlocks.
	var unaligned *cubestorAttachment
	defer func() {
		if unaligned != nil {
			s.cleanupUnalignedImageAttachment(ctx, name, *unaligned)
		}
	}()
	defer s.nameLocks.rlock(name)()
	defer s.restoreLocks.lock(name)()
	if s.image != nil && s.image.isClosed() {
		return "", 0, "", errors.New("cubestor image pool closed")
	}
	att, err := s.attachWithPolicyAndIdentityLocked(ctx, name, true)
	if err != nil {
		return "", 0, "", err
	}
	size, err := s.imageAttachmentSize(ctx, name, att)
	if err != nil {
		return "", 0, "", err
	}
	if size == 0 || size%cubestorPmemAlignBytes != 0 {
		unaligned = &att
		return "", 0, "", fmt.Errorf("cubestor image volume %s size %d is not 2 MiB aligned for virtio-pmem", name, size)
	}
	if s.image == nil {
		return att.path, size, "", nil
	}
	refID := uuid.NewString()
	tracked, _, err := s.trackDevice(ctx, s.image, name, att, refID, sandbox)
	if err != nil {
		return "", 0, "", err
	}
	if !tracked && !s.image.deferRef(name, refID, sandbox) {
		return "", 0, "", errors.New("cubestor image pool closed")
	}
	return att.path, size, refID, nil
}

func (s *HybridStore) imageAttachmentSize(ctx context.Context, name string, att cubestorAttachment) (uint64, error) {
	if att.identity != nil && att.identity.SizeBytes > 0 {
		return att.identity.SizeBytes, nil
	}
	return s.infoSizeBytes(ctx, name)
}

func (s *HybridStore) cleanupUnalignedImageAttachment(ctx context.Context, name string, att cubestorAttachment) {
	unlock := s.nameLocks.lock(name)
	defer unlock()
	detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	cur, err := s.findDeviceWithIdentity(detachCtx, name)
	if err != nil || cur.path != att.path {
		return
	}
	if att.identity != nil {
		if cur.identity == nil || !cur.identity.matchesCached(*att.identity) {
			return
		}
	} else if cur.identity != nil {
		return
	}
	_ = s.deactivateLocked(detachCtx, name)
}

func (s *HybridStore) releaseSandboxImage(sandbox string) {
	s.releaseSandboxDevices(s.image, sandbox, "")
}

// RecoverCubestorImage runs after RecoverAllCubebox, before admitting work,
// mirroring RecoverCubestorMemory for shared ext4 OS image volumes.
func RecoverCubestorImage() error {
	if localStorage == nil {
		return nil
	}
	return localStorage.startCubestorImage()
}

var cubestorImageDir = "/run/cubelet/cubestor-image"

func (l *local) startCubestorImage() error {
	s, ok := l.cubestorManager.(*HybridStore)
	if !ok {
		return nil
	}
	return l.startCubestorImageFor(s)
}

func (l *local) startCubestorImageFor(s *HybridStore) error {
	return l.initCubestorImageFor(s, true)
}

func (l *local) initCubestorImageFor(s *HybridStore, recoverOwners bool) error {
	if s == nil {
		return nil
	}
	if l.config == nil {
		return errors.New("storage config is not initialized")
	}
	ttl := time.Duration(l.config.Cow.Cubestor.ImageDeviceIdleTTL) * time.Second
	if ttl == 0 {
		ttl = time.Minute
	}
	owners := make(map[string][]string)
	if recoverOwners && l.cubeboxAPI != nil {
		for _, cb := range l.cubeboxAPI.List() {
			if !isLiveCubeBoxForRecovery(cb) {
				continue
			}
			for _, name := range cb.RecoverySharedImageVolumes() {
				owners[name] = append(owners[name], cb.ID)
			}
		}
	}
	m, err := s.initManagedDevices(cubestorImageDir, ttl, "image", owners)
	if err != nil {
		return err
	}
	s.runDeviceSweep(m)
	s.image = m
	return nil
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

// AcquireCubestorImageVolume attaches a shared ext4 image volume and records a
// sandbox-owned reference so the block device and its pinned read-only FD stay
// active while the sandbox runs and expire after the idle TTL once released.
var AcquireCubestorImageVolume = func(ctx context.Context, volumeName, sandboxID string) (string, uint64, error) {
	hybrid, err := requireHybridStore()
	if err != nil {
		return "", 0, err
	}
	dev, size, _, err := hybrid.AcquireSharedImageVolume(ctx, volumeName, sandboxID)
	return dev, size, err
}

// ReleaseSandboxCubestorImages releases all shared image volume references held
// by sandboxID. Create failures before shim startup release here. Normal teardown
// releases through storage.Destroy.
var ReleaseSandboxCubestorImages = func(sandboxID string) {
	if sandboxID == "" {
		return
	}
	hybrid, err := requireHybridStore()
	if err != nil {
		return
	}
	hybrid.releaseSandboxImage(sandboxID)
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
