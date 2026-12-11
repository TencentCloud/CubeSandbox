// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow/xfscow"
)

const (
	cowKindVolume   = cow.KindVolume
	cowKindSnapshot = cow.KindSnapshot
)

var ErrCowObjectMissing = errors.New("cubecow object missing")
var ErrCowObjectAlreadyExists = errors.New("cubecow object already exists")
var ErrMemorySnapshotTooSmall = errors.New("cloned memory snapshot smaller than requested")

type CowObjectMissingError struct {
	VolumeName string
	Kind       string
	Cause      error
}

func (e *CowObjectMissingError) Error() string {
	if e == nil {
		return ErrCowObjectMissing.Error()
	}
	if e.Cause == nil {
		return fmt.Sprintf("%s: name=%s kind=%s", ErrCowObjectMissing, e.VolumeName, e.Kind)
	}
	return fmt.Sprintf("%s: name=%s kind=%s: %v", ErrCowObjectMissing, e.VolumeName, e.Kind, e.Cause)
}

func (e *CowObjectMissingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *CowObjectMissingError) Is(target error) bool {
	return target == ErrCowObjectMissing
}

// CowObjectAlreadyExistsError carries the colliding object's kind structurally
// so callers (such as stale resume rootfs reclaim) never need to parse error text.
type CowObjectAlreadyExistsError struct {
	VolumeName string
	Kind       string
	Origin     string
	Cause      error
}

func (e *CowObjectAlreadyExistsError) Error() string {
	if e == nil {
		return ErrCowObjectAlreadyExists.Error()
	}
	base := fmt.Sprintf("%s: name=%s", ErrCowObjectAlreadyExists, e.VolumeName)
	if e.Kind != "" {
		base += fmt.Sprintf(" kind=%s", e.Kind)
	}
	if e.Origin != "" {
		base += fmt.Sprintf(" origin=%s", e.Origin)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", base, e.Cause)
	}
	return base
}

func (e *CowObjectAlreadyExistsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *CowObjectAlreadyExistsError) Is(target error) bool {
	return target == ErrCowObjectAlreadyExists
}

// cowVolumeManager is the in-package Store handle used by local storage.
// Prefer [cow.Store] / [ActiveCowStore] for new code.
type cowVolumeManager = cow.Store

type cowEngine interface {
	CreateVolume(name string, sizeBytes uint64) (string, error)
	CreateSnapshotFromVolume(sourceName, snapshotName string, activate bool) (string, error)
	CreateVolumeFromSnapshot(sourceSnapshot, volumeName string) (string, error)
	ActivateVolume(name string) (string, error)
	DeactivateVolume(name string) error
	DeleteVolume(name string) error
	DeleteSnapshot(name string) error
	ResizeVolume(name string, newSizeBytes uint64) (uint64, uint64, error)
	GetObjectInfo(name string) (*cubecow.Volume, error)
	GetVolumeInfo(name string) (*cubecow.Volume, error)
	ListSnapshots(volumeName string, pageSize uint64, pageToken string) (*cubecow.ListSnapshotsResult, error)
	GetMetrics() (map[string]uint64, error)
}

// cowVolume is the historical name for a CoW object handle.
type cowVolume = cow.Object

// XfsCow is the local XFS/reflink CoW Store implementation (cubecow).
// It is the concrete subclass of [cow.Store] used when storage_backend=cubecow.
type XfsCow struct {
	engine cowEngine
}

// CowVolumeManager is a historical alias for [XfsCow].
type CowVolumeManager = XfsCow

func newCowVolumeManager(engine *cubecow.Engine) *XfsCow {
	return &XfsCow{engine: engine}
}

// Name implements [cow.Store].
func (m *XfsCow) Name() string {
	return xfscow.Name
}

var _ cow.Store = (*XfsCow)(nil)

var initDefaultMediumDevice = initExt4BlockDevice

func (m *XfsCow) CreateDefaultMediumVolume(ctx context.Context, sandboxID, volumeName string, gen uint32, sizeBytes uint64) (*cowVolume, error) {
	name := defaultMediumVolumeName(sandboxID, volumeName, gen)
	devPath, created, err := m.createOrResolveVolumePath(ctx, name, sizeBytes)
	if err != nil {
		return nil, err
	}
	if created {
		if err := m.initializeNewDefaultMediumVolume(ctx, name, devPath); err != nil {
			return nil, err
		}
	}
	// Gen is rollback lineage, so only the name carries gen.
	return newCowVolume(name, cowKindVolume, 0, devPath), nil
}

func (m *XfsCow) createOrResolveVolumePath(ctx context.Context, name string, sizeBytes uint64) (string, bool, error) {
	devPath, err := m.engine.CreateVolume(name, sizeBytes)
	if err != nil {
		if !isCowSemantic(err, cubecow.SemAlreadyExists) {
			return "", false, err
		}
		devPath, err = m.ResolveDevPath(ctx, name, cowKindVolume)
		if err != nil {
			return "", false, err
		}
		return devPath, false, nil
	}
	return devPath, true, nil
}

func (m *XfsCow) initializeNewDefaultMediumVolume(ctx context.Context, name, devPath string) error {
	if err := initDefaultMediumDevice(devPath); err != nil {
		if cleanupErr := m.DeleteByKind(ctx, name, cowKindVolume); cleanupErr != nil {
			return fmt.Errorf("initialize cubecow default medium %s at %s: %w (cleanup failed: %v)", name, devPath, err, cleanupErr)
		}
		return fmt.Errorf("initialize cubecow default medium %s at %s: %w", name, devPath, err)
	}
	return nil
}

func (m *XfsCow) CreateSandboxRootfsFromTemplate(ctx context.Context, sandboxID, templateID string, gen uint32, desiredSizeBytes uint64) (*cowVolume, error) {
	sourceName := cowTemplateRootfsName(templateID)
	return m.RollbackDeriveNewGen(ctx, sandboxID, sourceName, gen, desiredSizeBytes)
}

func (m *XfsCow) RollbackDeriveNewGen(ctx context.Context, sandboxID, snapshotRootfsVol string, gen uint32, desiredSizeBytes uint64) (*cowVolume, error) {
	if snapshotRootfsVol == "" {
		return nil, fmt.Errorf("snapshot rootfs volume is required")
	}
	snapshotName := SandboxRootfsName(sandboxID, gen)
	sourceSize := m.objectSizeBytes(snapshotRootfsVol, desiredSizeBytes)
	if sourceSize > 0 && sourceSize < desiredSizeBytes {
		return m.deriveResizedVolumeFromSource(ctx, snapshotRootfsVol, snapshotName, gen, desiredSizeBytes)
	}
	devPath, err := m.createOrResolveSnapshotPathFromSource(ctx, snapshotRootfsVol, snapshotName)
	if err != nil {
		return nil, err
	}
	// When sourceSize already satisfies desiredSizeBytes, skip the redundant
	// GetVolumeInfo stat on the freshly cloned snapshot on the non-resize hot path.
	var resized bool
	if desiredSizeBytes > 0 && sourceSize == 0 {
		resized, err = m.resizeSnapshotIfTooSmall(snapshotName, desiredSizeBytes)
		if err != nil {
			if isCowSemantic(err, cubecow.SemInvalidArgument) {
				// Real cubecow reflink engines reject ResizeVolume on snapshots;
				// recreate as a writable volume when source size wasn't known beforehand.
				if delErr := m.DeleteByKind(ctx, snapshotName, cowKindSnapshot); delErr != nil {
					return nil, errors.Join(err, delErr)
				}
				return m.deriveResizedVolumeFromSource(ctx, snapshotRootfsVol, snapshotName, gen, desiredSizeBytes)
			}
			return nil, err
		}
	}
	if resized {
		devPath, err = m.ResolveDevPath(ctx, snapshotName, cowKindSnapshot)
		if err != nil {
			return nil, err
		}
	}
	vol := newCowVolume(snapshotName, cowKindSnapshot, gen, devPath)
	vol.Resized = resized
	return vol, nil
}

func (m *XfsCow) objectSizeBytes(sourceName string, desiredSizeBytes uint64) uint64 {
	if desiredSizeBytes == 0 {
		return 0
	}
	info, err := m.engine.GetObjectInfo(sourceName)
	if err != nil || info == nil {
		return 0
	}
	return info.SizeBytes
}

func (m *XfsCow) deriveResizedVolumeFromSource(ctx context.Context, sourceName, volumeName string, gen uint32, desiredSizeBytes uint64) (*cowVolume, error) {
	created := true
	if _, err := m.engine.CreateVolumeFromSnapshot(sourceName, volumeName); err != nil {
		if !isCowSemantic(err, cubecow.SemAlreadyExists) {
			return nil, err
		}
		created = false
	}
	if created {
		if _, _, err := m.engine.ResizeVolume(volumeName, desiredSizeBytes); err != nil {
			cleanupErr := m.DeleteByKind(ctx, volumeName, cowKindVolume)
			return nil, errors.Join(err, cleanupErr)
		}
		devPath, err := m.ResolveDevPath(ctx, volumeName, cowKindVolume)
		if err != nil {
			cleanupErr := m.DeleteByKind(ctx, volumeName, cowKindVolume)
			return nil, errors.Join(err, cleanupErr)
		}
		vol := newCowVolume(volumeName, cowKindVolume, gen, devPath)
		vol.Resized = true
		return vol, nil
	}
	// Retry idempotency: reuse the existing volume derived by an earlier attempt
	// (e.g. create retry after an image-pull timeout or evacuation replay),
	// ensuring it is at least desiredSizeBytes without deleting it on failure.
	if err := m.ensureVolumeSizeAtLeast(ctx, volumeName, desiredSizeBytes); err != nil {
		return nil, err
	}
	devPath, err := m.ResolveDevPath(ctx, volumeName, cowKindVolume)
	if err != nil {
		return nil, err
	}
	vol := newCowVolume(volumeName, cowKindVolume, gen, devPath)
	vol.Resized = true
	return vol, nil
}

func (m *XfsCow) resizeSnapshotIfTooSmall(snapshotName string, desiredSizeBytes uint64) (bool, error) {
	if desiredSizeBytes == 0 {
		return false, nil
	}
	info, err := m.engine.GetVolumeInfo(snapshotName)
	if err != nil {
		return false, err
	}
	if info == nil || info.SizeBytes >= desiredSizeBytes {
		return false, nil
	}
	if _, _, err := m.engine.ResizeVolume(snapshotName, desiredSizeBytes); err != nil {
		return false, err
	}
	return true, nil
}

func (m *XfsCow) CreateTemplateBuildRootfs(ctx context.Context, templateID string, sizeBytes uint64) (*cowVolume, error) {
	return m.createInitializedTemplateVolume(ctx, cowTemplateBuildRootfsName(templateID), sizeBytes)
}

func (m *XfsCow) CommitTemplateRootfs(ctx context.Context, sourceName, templateID string) (*cowVolume, error) {
	snapshotName := cowTemplateRootfsName(templateID)
	devPath, err := m.createTemplateSnapshotPath(sourceName, snapshotName)
	if err != nil {
		return nil, err
	}
	return newCowVolume(snapshotName, cowKindSnapshot, 0, devPath), nil
}

// CreateImportedTemplateRootfs allocates an empty sparse XFS volume named
// tpl-<templateID>-rootfs so ImportSnapshotPackage can stream sparse rootfs
// extents directly into it. ReflinkEngine allows cloning both sandbox
// snapshots and resized writable volumes from a Volume source.
func (m *XfsCow) CreateImportedTemplateRootfs(ctx context.Context, templateID string, sizeBytes uint64) (*cowVolume, error) {
	return m.createSizedTemplateVolume(ctx, cowTemplateRootfsName(templateID), sizeBytes, true)
}

func (m *XfsCow) CreateMemoryVolume(ctx context.Context, templateID string, sizeBytes uint64) (*cowVolume, error) {
	return m.createSizedTemplateVolume(ctx, cowTemplateMemoryName(templateID), sizeBytes, false)
}

func (m *XfsCow) createSizedTemplateVolume(ctx context.Context, name string, sizeBytes uint64, recordSize bool) (*cowVolume, error) {
	devPath, err := m.createTemplateVolumePath(name, sizeBytes)
	if err != nil {
		return nil, err
	}
	cleanupOnErr := func(cause error) (*cowVolume, error) {
		if cleanupErr := m.DeleteByKind(ctx, name, cowKindVolume); cleanupErr != nil {
			return nil, fmt.Errorf("%w (cleanup failed: %v)", cause, cleanupErr)
		}
		return nil, cause
	}
	if err := m.ensureVolumeSizeAtLeast(ctx, name, sizeBytes); err != nil {
		return cleanupOnErr(err)
	}
	resolvedPath, err := m.ResolveDevPath(ctx, name, cowKindVolume)
	if err != nil {
		return cleanupOnErr(err)
	}
	if resolvedPath != "" {
		devPath = resolvedPath
	}
	if recordSize {
		return newCowVolumeWithSize(name, cowKindVolume, 0, devPath, sizeBytes), nil
	}
	return newCowVolume(name, cowKindVolume, 0, devPath), nil
}

// CommitTemplateMemory clones an existing memory object (sourceName) into the
// canonical template memory name for templateID via cubecow's
// CreateSnapshotFromVolume. Unlike CreateMemoryVolume which produces an empty volume,
// this preserves the source memory bytes so the hypervisor can perform an
// incremental (pagemap_anon) snapshot that only overwrites CoW anonymous
// pages while keeping the rest of the base memory intact.
//
// activate=true is passed through so callers immediately receive a usable
// device path. With the reflink backend, activation is effectively a no-op
// (snapshots are addressable via their filesystem path).
func (m *XfsCow) CommitTemplateMemory(ctx context.Context, sourceName, templateID string, sizeBytes uint64) (*cowVolume, error) {
	snapshotName := cowTemplateMemoryName(templateID)
	devPath, err := m.engine.CreateSnapshotFromVolume(sourceName, snapshotName, true)
	if err != nil {
		if isCowSemantic(err, cubecow.SemAlreadyExists) {
			return nil, &CowObjectAlreadyExistsError{VolumeName: snapshotName, Kind: cowKindSnapshot, Cause: err}
		}
		return nil, err
	}
	info, infoErr := m.engine.GetObjectInfo(snapshotName)
	if infoErr != nil {
		if cleanupErr := m.DeleteByKind(ctx, snapshotName, cowKindSnapshot); cleanupErr != nil {
			return nil, fmt.Errorf("%w (cleanup failed: %v)", infoErr, cleanupErr)
		}
		return nil, infoErr
	}
	if info == nil {
		infoErr = fmt.Errorf("cubecow object %q has empty info", snapshotName)
		if cleanupErr := m.DeleteByKind(ctx, snapshotName, cowKindSnapshot); cleanupErr != nil {
			return nil, fmt.Errorf("%w (cleanup failed: %v)", infoErr, cleanupErr)
		}
		return nil, infoErr
	}
	actual := info.SizeBytes
	if info.DevicePath != "" {
		devPath = info.DevicePath
	}
	if actual < sizeBytes {
		sizeErr := fmt.Errorf("%w: %s size %d is smaller than requested %d", ErrMemorySnapshotTooSmall, snapshotName, actual, sizeBytes)
		if cleanupErr := m.DeleteByKind(ctx, snapshotName, cowKindSnapshot); cleanupErr != nil {
			return nil, fmt.Errorf("%w (cleanup failed: %v)", sizeErr, cleanupErr)
		}
		return nil, sizeErr
	}
	return newCowVolumeWithSize(snapshotName, cowKindSnapshot, 0, devPath, actual), nil
}

// CloneSandboxMemory is kept on the Store interface. XFS restore no
// longer calls it (see prefetchRestoreMemoryVolURL); S3 pause resume
// still does via S3Cow.
func (m *XfsCow) CloneSandboxMemory(ctx context.Context, sandboxID, sourceName string) (*cowVolume, error) {
	return cloneSandboxMemory(ctx, m, sandboxID, sourceName)
}

type sandboxMemoryCloner interface {
	createOrResolveVolumeFromSnapshot(ctx context.Context, sourceSnapshot, volumeName string) (string, error)
	ResolveDevPath(ctx context.Context, name, kind string) (string, error)
}

func cloneSandboxMemory(ctx context.Context, m sandboxMemoryCloner, sandboxID, sourceName string) (*cowVolume, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	sourceName = strings.TrimSpace(sourceName)
	if sandboxID == "" || sourceName == "" {
		return nil, fmt.Errorf("sandbox id and source memory name are required")
	}
	volumeName := SandboxMemoryName(sandboxID)
	devPath, err := m.createOrResolveVolumeFromSnapshot(ctx, sourceName, volumeName)
	if err != nil {
		return nil, err
	}
	if resolved, err := m.ResolveDevPath(ctx, volumeName, cowKindVolume); err == nil && resolved != "" {
		devPath = resolved
	}
	return newCowVolume(volumeName, cowKindVolume, 0, devPath), nil
}

func (m *XfsCow) createOrResolveVolumeFromSnapshot(ctx context.Context, sourceSnapshot, volumeName string) (string, error) {
	devPath, err := m.engine.CreateVolumeFromSnapshot(sourceSnapshot, volumeName)
	if err != nil {
		if !isCowSemantic(err, cubecow.SemAlreadyExists) {
			return "", err
		}
		devPath, err = m.ResolveDevPath(ctx, volumeName, cowKindVolume)
		if err != nil {
			return "", err
		}
		return devPath, nil
	}
	return devPath, nil
}

func (m *XfsCow) createInitializedTemplateVolume(ctx context.Context, name string, sizeBytes uint64) (*cowVolume, error) {
	devPath, err := m.createTemplateVolumePath(name, sizeBytes)
	if err != nil {
		return nil, err
	}
	if err := m.initializeNewDefaultMediumVolume(ctx, name, devPath); err != nil {
		return nil, err
	}
	return newCowVolume(name, cowKindVolume, 0, devPath), nil
}

func (m *XfsCow) createTemplateVolumePath(name string, sizeBytes uint64) (string, error) {
	devPath, err := m.engine.CreateVolume(name, sizeBytes)
	if err != nil {
		if isCowSemantic(err, cubecow.SemAlreadyExists) {
			return "", &CowObjectAlreadyExistsError{VolumeName: name, Kind: cowKindVolume, Cause: err}
		}
		return "", err
	}
	return devPath, nil
}

func (m *XfsCow) createTemplateSnapshotPath(sourceName, snapshotName string) (string, error) {
	devPath, err := m.engine.CreateSnapshotFromVolume(sourceName, snapshotName, false)
	if err != nil {
		if isCowSemantic(err, cubecow.SemAlreadyExists) {
			return "", &CowObjectAlreadyExistsError{VolumeName: snapshotName, Kind: cowKindSnapshot, Cause: err}
		}
		return "", err
	}
	return devPath, nil
}

func (m *XfsCow) ensureVolumeSizeAtLeast(ctx context.Context, name string, requestedSizeBytes uint64) error {
	if requestedSizeBytes == 0 {
		return nil
	}
	actualSizeBytes, err := m.GetSizeBytes(ctx, name)
	if err != nil {
		return err
	}
	if actualSizeBytes >= requestedSizeBytes {
		return nil
	}
	if _, _, err := m.engine.ResizeVolume(name, requestedSizeBytes); err != nil {
		return fmt.Errorf("resize cubecow volume %s from %d to %d bytes: %w", name, actualSizeBytes, requestedSizeBytes, err)
	}
	actualSizeBytes, err = m.GetSizeBytes(ctx, name)
	if err != nil {
		return err
	}
	if actualSizeBytes < requestedSizeBytes {
		return fmt.Errorf("cubecow volume %s size %d is smaller than requested %d", name, actualSizeBytes, requestedSizeBytes)
	}
	return nil
}

func newCowVolume(name, kind string, gen uint32, devPath string) *cowVolume {
	return &cowVolume{
		VolumeName: name,
		Kind:       kind,
		Gen:        gen,
		FilePath:   devPath,
	}
}

func newCowVolumeWithSize(name, kind string, gen uint32, devPath string, sizeBytes uint64) *cowVolume {
	volume := newCowVolume(name, kind, gen, devPath)
	volume.SizeBytes = sizeBytes
	return volume
}

func (m *XfsCow) createOrResolveSnapshotPathFromSource(ctx context.Context, sourceName, snapshotName string) (string, error) {
	devPath, err := m.engine.CreateSnapshotFromVolume(sourceName, snapshotName, true)
	if err != nil {
		if !isCowSemantic(err, cubecow.SemAlreadyExists) {
			return "", err
		}
		if err := m.ensureSnapshotOrigin(sourceName, snapshotName); err != nil {
			return "", err
		}
		devPath, err = m.ResolveDevPath(ctx, snapshotName, cowKindSnapshot)
		if err != nil {
			return "", err
		}
	}
	return devPath, nil
}

func (m *XfsCow) ensureSnapshotOrigin(sourceName, snapshotName string) error {
	result, err := m.engine.ListSnapshots(sourceName, 0, "")
	if err != nil {
		return fmt.Errorf("verify existing snapshot %s origin from %s: %w", snapshotName, sourceName, err)
	}
	if result == nil {
		return &CowObjectAlreadyExistsError{VolumeName: snapshotName, Kind: cowKindSnapshot, Origin: sourceName}
	}
	for _, snapshot := range result.Snapshots {
		if snapshot.Name != snapshotName {
			continue
		}
		if snapshot.OriginVolume != "" && snapshot.OriginVolume != sourceName {
			return fmt.Errorf("existing snapshot %s origin %s does not match expected %s", snapshotName, snapshot.OriginVolume, sourceName)
		}
		return nil
	}
	return &CowObjectAlreadyExistsError{VolumeName: snapshotName, Kind: cowKindSnapshot, Origin: sourceName}
}

func (m *XfsCow) DeleteByKind(ctx context.Context, name, kind string) error {
	_ = ctx
	deleteFn, err := m.deleteFunc(kind)
	if err != nil {
		return err
	}
	if err = deleteFn(name); err == nil || isCowSemantic(err, cubecow.SemNotFound) {
		return nil
	}
	// FIX-3: the recorded kind may not match the object's real cubecow type
	// (e.g. an incremental memory snapshot recorded/derived as a volume).
	// cubecow returns SemInvalidArgument ("is a snapshot; use delete_snapshot")
	// in that case. Retry with the opposite delete function so cleanup stays
	// kind-agnostic and idempotent rather than leaking the object.
	if isCowSemantic(err, cubecow.SemInvalidArgument) {
		if otherFn := m.oppositeDeleteFunc(kind); otherFn != nil {
			if retryErr := otherFn(name); retryErr == nil || isCowSemantic(retryErr, cubecow.SemNotFound) {
				return nil
			}
		}
		return err
	}
	if isCowSemantic(err, cubecow.SemIoError) {
		if retryErr := deleteFn(name); retryErr == nil || isCowSemantic(retryErr, cubecow.SemNotFound) {
			return nil
		} else {
			return retryErr
		}
	}
	return err
}

func (m *XfsCow) DeactivateByKind(ctx context.Context, name, kind string) error {
	_ = ctx
	if _, err := m.deleteFunc(kind); err != nil {
		return err
	}
	return m.engine.DeactivateVolume(name)
}

func (m *XfsCow) ResolveDevPath(ctx context.Context, name, kind string) (string, error) {
	_ = ctx
	if _, err := m.deleteFunc(kind); err != nil {
		return "", err
	}
	info, err := m.engine.GetObjectInfo(name)
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", fmt.Errorf("cubecow object %q has empty info", name)
	}
	if info.DevicePath == "" {
		devPath, err := m.engine.ActivateVolume(name)
		if err != nil {
			return "", err
		}
		if devPath == "" {
			return "", fmt.Errorf("cubecow object %q has empty device path after activate", name)
		}
		return devPath, nil
	}
	return info.DevicePath, nil
}

func (m *XfsCow) GetSizeBytes(ctx context.Context, name string) (uint64, error) {
	_ = ctx
	info, err := m.engine.GetObjectInfo(name)
	if err != nil {
		return 0, err
	}
	if info == nil {
		return 0, fmt.Errorf("cubecow object %q has empty info", name)
	}
	return info.SizeBytes, nil
}

func (m *XfsCow) GetVolumeInfo(ctx context.Context, name string) (*cubecow.Volume, error) {
	_ = ctx
	return m.engine.GetVolumeInfo(name)
}

func (m *XfsCow) GetMetrics(ctx context.Context) (map[string]uint64, error) {
	_ = ctx
	return m.engine.GetMetrics()
}

func (m *XfsCow) deleteFunc(kind string) (func(string) error, error) {
	switch kind {
	case cowKindVolume:
		return m.engine.DeleteVolume, nil
	case cowKindSnapshot:
		return m.engine.DeleteSnapshot, nil
	default:
		return nil, fmt.Errorf("unsupported cubecow kind %q", kind)
	}
}

// oppositeDeleteFunc returns the delete function for the other cubecow kind, so
// DeleteByKind can recover when the recorded kind does not match the object's
// real type. Returns nil for an unrecognized kind.
func (m *XfsCow) oppositeDeleteFunc(kind string) func(string) error {
	switch kind {
	case cowKindVolume:
		return m.engine.DeleteSnapshot
	case cowKindSnapshot:
		return m.engine.DeleteVolume
	default:
		return nil
	}
}

func RefreshStorageInfoPathsWithEngine(ctx context.Context, info *StorageInfo, engine *cubecow.Engine) error {
	if info == nil || len(info.Volumes) == 0 {
		return nil
	}
	if engine == nil {
		for _, volume := range info.Volumes {
			if volume != nil && volume.VolumeName != "" {
				return fmt.Errorf("cubecow engine not initialized")
			}
		}
		return nil
	}
	return refreshStorageInfoPathsWithManager(ctx, info, newCowVolumeManager(engine))
}

func refreshStorageInfoPathsWithManager(ctx context.Context, info *StorageInfo, manager cowVolumeManager) error {
	if info == nil || len(info.Volumes) == 0 || manager == nil {
		return nil
	}
	for _, volume := range info.Volumes {
		if volume == nil || volume.VolumeName == "" {
			continue
		}
		devPath, err := manager.ResolveDevPath(ctx, volume.VolumeName, volume.Kind)
		if err != nil {
			if isCowSemantic(err, cubecow.SemNotFound) {
				return &CowObjectMissingError{VolumeName: volume.VolumeName, Kind: volume.Kind, Cause: err}
			}
			return err
		}
		volume.FilePath = devPath
	}
	return nil
}

func isCowSemantic(err error, code cubecow.SemanticCode) bool {
	var target *cubecow.CowError
	return errors.As(err, &target) && target != nil && target.Code == code
}
