// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	coremount "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/core/mount"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

const (
	// S3MetadataBaseVolumeName is the per-node, local-only cubecow volume
	// that Cubelet formats as ext4 during S3 init.
	S3MetadataBaseVolumeName = "cubelet-s3-metadata-base"
	// S3MetadataBaseSnapshotName is the RO snapshot of the base volume.
	// Package metadata disks are writable volumes cloned from this snap
	// (or from a parent package metadata volume via snap→clone).
	S3MetadataBaseSnapshotName = "cubelet-s3-metadata-base-snap"
	s3MetadataBaseSizeBytes    = 8 << 20
	s3MetadataVolumePrefix     = "s3-meta-"
	s3MetadataBucket           = "s3-metadata/v1"
	s3MetadataStateKey         = "state"
	// rollbackMetadataOwnerSuffix distinguishes the metadata copy a rollback
	// reads from the sandbox's own metadata disk, which keeps its plain id.
	rollbackMetadataOwnerSuffix = "-rollback"
	rollbackMetadataDirName     = "rollback-metadata"
)

type s3MetadataBaseRecord struct {
	Name         string `json:"name"`
	SnapshotName string `json:"snapshot_name,omitempty"`
	SizeBytes    uint64 `json:"size_bytes"`
	Formatted    bool   `json:"formatted"`
}

type s3MetadataDerivedRecord struct {
	SnapshotID string `json:"snapshot_id"`
	VolName    string `json:"vol_name"`
	MountPath  string `json:"mount_path,omitempty"`
}

type s3MetadataState struct {
	Base    s3MetadataBaseRecord               `json:"base"`
	Derived map[string]s3MetadataDerivedRecord `json:"derived,omitempty"`
}

type s3MetadataKV interface {
	Get() ([]byte, error)
	Set([]byte) error
}

var (
	formatS3MetadataBaseDevice   = formatS3MetadataBaseDeviceImpl
	packS3MetadataDevice         = packS3MetadataDeviceImpl
	execS3MetadataPack           = utils.ExecV
	checkMkfsExt4PopulateSupport = checkMkfsExt4PopulateSupportImpl
	mountS3MetadataDevice        = mountS3MetadataDeviceImpl
	execS3MetadataMount          = utils.ExecV
	unmountS3MetadataPath        = unmountS3MetadataPathImpl
	s3MetadataIsMounted          = s3MetadataIsMountedImpl
	s3MetadataMountSource        = s3MetadataMountSourceImpl

	// s3MetadataMu is a leaf mutex guarding only in-memory s3MetadataMounts
	// and BoltDB s3MetadataState KV persistence. It must never be held across
	// cubecow RPCs or kernel mount/umount syscalls.
	s3MetadataMu     sync.Mutex
	s3MetadataMounts = map[string]string{} // snapshotID -> current mount path
	// s3MetadataOpsMu is a leaf mutex guarding only s3MetadataOperations so
	// heartbeat inventory checks (S3PackageOperationInProgress) never block on
	// slow storage or mount operations.
	s3MetadataOpsMu      sync.Mutex
	s3MetadataOperations = map[string]*s3PackageOperation{}
	// s3MetadataBaseMu serializes node-local metadata base initialization.
	s3MetadataBaseMu sync.Mutex
	// s3MetadataPkgLocksMu guards per-package mutexes so operations on distinct
	// packages run in parallel while operations on the same package serialize.
	s3MetadataPkgLocksMu      sync.Mutex
	s3MetadataPkgLocks        = map[string]*s3MetadataPkgLock{}
	testS3MetadataKV          s3MetadataKV
	mkfsExt4PopulateSupported atomic.Bool
)

type s3MetadataPkgLock struct {
	mu   sync.Mutex
	refs int
}

func lockS3MetadataPackage(id string) func() {
	key := strings.TrimSpace(id)
	if key == "" {
		return func() {}
	}
	s3MetadataPkgLocksMu.Lock()
	entry := s3MetadataPkgLocks[key]
	if entry == nil {
		entry = &s3MetadataPkgLock{}
		s3MetadataPkgLocks[key] = entry
	}
	entry.refs++
	s3MetadataPkgLocksMu.Unlock()

	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			s3MetadataPkgLocksMu.Lock()
			entry.refs--
			if entry.refs == 0 && s3MetadataPkgLocks[key] == entry {
				delete(s3MetadataPkgLocks, key)
			}
			s3MetadataPkgLocksMu.Unlock()
		})
	}
}

type s3PackageOperation struct {
	kind string
}

type s3PackageWriteContextKey struct{}

// BeginS3PackageWrite excludes heartbeat recovery and unrelated cleanup until
// capture, sealing, publication and failure cleanup have finished. The returned
// context lets the writer's own CleanupTemplate call reuse its guard.
// Cancellation alone must not release the guard while filesystem work runs.
func BeginS3PackageWrite(ctx context.Context, backend, snapshotID string) (context.Context, func(), error) {
	operation, release, err := beginS3PackageOperation(ctx, backend, snapshotID, "write")
	if err != nil || operation == nil {
		return ctx, release, err
	}
	return context.WithValue(ctx, s3PackageWriteContextKey{}, operation), release, nil
}

// BeginS3PackageCleanup excludes writers and heartbeat recovery throughout
// CleanupTemplate. A writer cleaning up its own package keeps its existing
// guard; its deferred release still owns the full operation lifetime.
// Low-level mount, seal and release helpers remain usable by the guard holder.
func BeginS3PackageCleanup(ctx context.Context, backend, snapshotID string) (func(), error) {
	_, release, err := beginS3PackageOperation(ctx, backend, snapshotID, "cleanup")
	return release, err
}

func beginS3PackageOperation(ctx context.Context, backend, snapshotID, kind string) (*s3PackageOperation, func(), error) {
	if !isS3CatalogBackend(backend) {
		return nil, func() {}, nil
	}
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil, nil, fmt.Errorf("s3 metadata snapshot_id is required")
	}
	s3MetadataOpsMu.Lock()
	defer s3MetadataOpsMu.Unlock()
	if active, busy := s3MetadataOperations[id]; busy {
		if kind == "cleanup" && active.kind == "write" && ctx.Value(s3PackageWriteContextKey{}) == active {
			return active, func() {}, nil
		}
		return nil, nil, fmt.Errorf("s3 metadata package %s has an active %s operation; retry later", id, active.kind)
	}
	operation := &s3PackageOperation{kind: kind}
	s3MetadataOperations[id] = operation
	var once sync.Once
	return operation, func() {
		once.Do(func() {
			s3MetadataOpsMu.Lock()
			if s3MetadataOperations[id] == operation {
				delete(s3MetadataOperations, id)
			}
			s3MetadataOpsMu.Unlock()
		})
	}, nil
}

func beginS3MetadataRead(snapshotID string) (func(), error) {
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil, fmt.Errorf("s3 metadata snapshot_id is required")
	}
	s3MetadataOpsMu.Lock()
	if active, busy := s3MetadataOperations[id]; busy {
		s3MetadataOpsMu.Unlock()
		return nil, fmt.Errorf("s3 metadata package %s has an active %s operation; retry later", id, active.kind)
	}
	operation := &s3PackageOperation{kind: "read"}
	s3MetadataOperations[id] = operation
	s3MetadataOpsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s3MetadataOpsMu.Lock()
			if s3MetadataOperations[id] == operation {
				delete(s3MetadataOperations, id)
			}
			s3MetadataOpsMu.Unlock()
		})
	}, nil
}

func tryBeginS3MetadataRecovery(snapshotID string) (func(), bool) {
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return func() {}, false
	}
	s3MetadataOpsMu.Lock()
	if active, busy := s3MetadataOperations[id]; busy {
		s3MetadataOpsMu.Unlock()
		CubeLog.Debugf("skip s3 metadata recovery for %s: active %s operation", id, active.kind)
		return nil, false
	}
	operation := &s3PackageOperation{kind: "recovery"}
	s3MetadataOperations[id] = operation
	s3MetadataOpsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s3MetadataOpsMu.Lock()
			if s3MetadataOperations[id] == operation {
				delete(s3MetadataOperations, id)
			}
			s3MetadataOpsMu.Unlock()
		})
	}, true
}

// S3PackageOperationInProgress keeps inventory scans from publishing packages
// while their metadata is being written or removed.
func S3PackageOperationInProgress(snapshotID string) bool {
	s3MetadataOpsMu.Lock()
	defer s3MetadataOpsMu.Unlock()
	active, busy := s3MetadataOperations[strings.TrimSpace(snapshotID)]
	return busy && (active.kind == "write" || active.kind == "cleanup")
}

// ValidateS3PackageMetadata checks staged metadata.json and snapshot JSON before publish.
func ValidateS3PackageMetadata(backend, metaDir string) error {
	return ValidateS3PackageMetadataFor(backend, metaDir, true)
}

// ValidateS3PackageMetadataFor checks staged JSON object files, requiring
// state.json when requireMemory is true.
func ValidateS3PackageMetadataFor(backend, metaDir string, requireMemory bool) error {
	if !isS3CatalogBackend(backend) {
		return nil
	}
	required := []string{"metadata.json", filepath.Join("snapshot", "config.json")}
	if requireMemory {
		required = append(required, filepath.Join("snapshot", "state.json"))
	}
	for _, rel := range required {
		if err := validateJSONObjectFile(filepath.Join(metaDir, rel)); err != nil {
			return fmt.Errorf("validate s3 package %s: %w", rel, err)
		}
	}
	return nil
}

func validateJSONObjectFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symlink", filepath.Base(path))
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if obj == nil {
		return fmt.Errorf("expected JSON object")
	}
	return nil
}

// validateS3MetadataDir checks metaDir is under the S3 root and symlink-free.
func validateS3MetadataDir(metaDir string) (string, error) {
	dir := strings.TrimSpace(metaDir)
	if dir == "" {
		return "", fmt.Errorf("s3 metadata dir is required")
	}
	base := BackendStorageRoot(cow.BackendS3)
	cleaned, err := pathutil.ValidatePathUnderBase(base, dir)
	if err != nil {
		return "", fmt.Errorf("unsafe s3 metadata dir %q: %w", dir, err)
	}
	baseAbs, err := filepath.Abs(filepath.Clean(base))
	if err != nil {
		return "", fmt.Errorf("resolve s3 storage root %q: %w", base, err)
	}
	if cleaned == baseAbs {
		return "", fmt.Errorf("refuse to use s3 storage root %q as metadata dir", dir)
	}
	rel, err := filepath.Rel(baseAbs, cleaned)
	if err != nil {
		return "", fmt.Errorf("resolve relative s3 metadata dir %q: %w", dir, err)
	}
	cur := baseAbs
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, statErr := os.Lstat(cur)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				break
			}
			return "", fmt.Errorf("stat s3 metadata path %s: %w", cur, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("s3 metadata path %s must not traverse symlink %s", cleaned, cur)
		}
	}
	if info, statErr := os.Lstat(cleaned); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("s3 metadata dir %s must not be a symlink", cleaned)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("s3 metadata dir %s is not a directory", cleaned)
		}
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("stat s3 metadata dir %s: %w", cleaned, statErr)
	}
	return cleaned, nil
}

// S3MetadataVolumeName is the writable cubecow volume for one template /
// pause / snapshot package metadata disk (cloned from the base snapshot).
func S3MetadataVolumeName(snapshotID string) string {
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return ""
	}
	return s3MetadataVolumePrefix + id
}

// S3MetadataSnapshotName is the RO sealed snapshot of the package metadata
// volume. Only this name is exported／fetched across nodes.
func S3MetadataSnapshotName(snapshotID string) string {
	name := S3MetadataVolumeName(snapshotID)
	if name == "" {
		return ""
	}
	return name + "-snap"
}

// IsS3MetadataBaseName reports the node-local metadata base volume or its
// RO snapshot. Neither must be exported or fetched; they stay on this Cubelet.
func IsS3MetadataBaseName(name string) bool {
	n := strings.TrimSpace(name)
	return n == S3MetadataBaseVolumeName || n == S3MetadataBaseSnapshotName
}

// S3MetadataCatalogVol is the catalog metadata_vol for an S3 package.
// Before finalize this is the RW work volume; FinalizeS3PackageSnapshots
// rewrites it to S3MetadataSnapshotName for export.
func S3MetadataCatalogVol(backend, snapshotID string) string {
	if !isS3CatalogBackend(backend) {
		return ""
	}
	return S3MetadataVolumeName(snapshotID)
}

// S3MetadataCatalogKind is volume while metadata is still being written;
// FinalizeS3PackageSnapshots switches the catalog entry to snapshot.
func S3MetadataCatalogKind(backend string) string {
	if !isS3CatalogBackend(backend) {
		return ""
	}
	return cowKindVolume
}

func cowObjectPresent(info *cubecow.Volume, err error) (bool, error) {
	if err != nil {
		if isCowSemantic(err, cubecow.SemNotFound) {
			return false, nil
		}
		return false, err
	}
	return info != nil, nil
}

func requireS3Cow() (*S3Cow, error) {
	s3CowOverrideMu.Lock()
	override := s3CowOverride
	s3CowOverrideMu.Unlock()
	if override != nil {
		return override, nil
	}
	if localStorage == nil || localStorage.s3CowManager == nil {
		return nil, ErrS3NotReady
	}
	store, ok := localStorage.s3CowManager.(*S3Cow)
	if !ok || store == nil {
		return nil, fmt.Errorf("s3 cow store is not *S3Cow")
	}
	return store, nil
}

// EnsureS3MetadataReady verifies host mkfs.ext4 -d support and creates (or
// reconciles) the node-local 8MiB metadata base. Nothing else is done at
// startup: every package disk is derived and mounted by the request that reads
// it, and a restarted Cubelet has no way to tell a leftover from a disk a live
// sandbox is running on.
func EnsureS3MetadataReady(ctx context.Context) error {
	if err := checkMkfsExt4PopulateSupport(); err != nil {
		return err
	}
	return EnsureS3MetadataBase(ctx)
}

// EnsureS3MetadataBase creates the 8MiB base volume and mkfs.ext4's it on
// first use, then snapshots it and deactivates the volume (no further host
// IO). Restart of an older Cubelet that left the base activated is reconciled
// on this path. Missing volumes are recreated.
func EnsureS3MetadataBase(ctx context.Context) error {
	store, err := requireS3Cow()
	if err != nil {
		return err
	}

	s3MetadataBaseMu.Lock()
	defer s3MetadataBaseMu.Unlock()

	base, err := loadS3MetadataBaseState()
	if err != nil {
		return err
	}
	name := strings.TrimSpace(base.Name)
	if name == "" {
		name = S3MetadataBaseVolumeName
	}
	if name != S3MetadataBaseVolumeName {
		CubeLog.Warnf("s3 metadata base using persisted name %q", name)
	}

	info, infoErr := store.GetVolumeInfo(ctx, name)
	if isCowSemantic(infoErr, cubecow.ErrClosed) {
		CubeLog.Warnf("s3 metadata base skipped: s3 cubecow engine is closed")
		return nil
	}
	exists, err := cowObjectPresent(info, infoErr)
	if err != nil {
		return fmt.Errorf("lookup s3 metadata base %s: %w", name, err)
	}
	if exists {
		base.Name = name
		base.SizeBytes = s3MetadataBaseSizeBytes
		if info != nil && info.SizeBytes > 0 {
			base.SizeBytes = info.SizeBytes
		}
		base.Formatted = true
		if err := ensureS3MetadataBaseSnapshotLocked(ctx, store, &base); err != nil {
			return err
		}
		if err := saveS3MetadataBaseState(base); err != nil {
			return err
		}
		// Idempotent: leftover activate from older Cubelets is torn down here.
		if err := deactivateS3Object(ctx, store, name, cowKindVolume); err != nil {
			CubeLog.Warnf("deactivate s3 metadata base %s: %v", name, err)
		}
		if err := deactivateS3Object(ctx, store, base.SnapshotName, cowKindSnapshot); err != nil {
			CubeLog.Warnf("deactivate s3 metadata base snap %s: %v", base.SnapshotName, err)
		}
		CubeLog.Infof("s3 metadata base %s already present; skip mkfs", name)
		return nil
	}

	devPath, created, err := store.createOrResolveVolumePath(ctx, name, s3MetadataBaseSizeBytes)
	if err != nil {
		return fmt.Errorf("create s3 metadata base %s: %w", name, err)
	}
	devPath, err = requireS3DevicePath(name, "CreateVolume", devPath)
	if err != nil {
		_ = store.DeleteByKind(ctx, name, cowKindVolume)
		return err
	}
	if created || !base.Formatted {
		if err := formatS3MetadataBaseDevice(devPath); err != nil {
			_ = store.DeleteByKind(ctx, name, cowKindVolume)
			return fmt.Errorf("format s3 metadata base %s at %s: %w", name, devPath, err)
		}
	}
	base = s3MetadataBaseRecord{
		Name:      name,
		SizeBytes: s3MetadataBaseSizeBytes,
		Formatted: true,
	}
	if err := ensureS3MetadataBaseSnapshotLocked(ctx, store, &base); err != nil {
		return err
	}
	if err := saveS3MetadataBaseState(base); err != nil {
		return err
	}
	if err := deactivateS3Object(ctx, store, name, cowKindVolume); err != nil {
		CubeLog.Warnf("deactivate s3 metadata base %s: %v", name, err)
	}
	if err := deactivateS3Object(ctx, store, base.SnapshotName, cowKindSnapshot); err != nil {
		CubeLog.Warnf("deactivate s3 metadata base snap %s: %v", base.SnapshotName, err)
	}
	CubeLog.Infof("s3 metadata base %s ready size=%d formatted=%v created=%v snap=%s", name, s3MetadataBaseSizeBytes, true, created, base.SnapshotName)
	return nil
}

func loadS3MetadataBaseState() (s3MetadataBaseRecord, error) {
	s3MetadataMu.Lock()
	defer s3MetadataMu.Unlock()
	state, err := loadS3MetadataState()
	if err != nil {
		return s3MetadataBaseRecord{}, err
	}
	return state.Base, nil
}

func saveS3MetadataBaseState(base s3MetadataBaseRecord) error {
	s3MetadataMu.Lock()
	defer s3MetadataMu.Unlock()
	state, err := loadS3MetadataState()
	if err != nil {
		return err
	}
	state.Base = base
	return saveS3MetadataState(state)
}

func ensureS3MetadataBaseSnapshotLocked(ctx context.Context, store *S3Cow, base *s3MetadataBaseRecord) error {
	if store == nil || base == nil {
		return fmt.Errorf("s3 metadata base snapshot requires store and base record")
	}
	volName := strings.TrimSpace(base.Name)
	if volName == "" {
		volName = S3MetadataBaseVolumeName
		base.Name = volName
	}
	snapName := strings.TrimSpace(base.SnapshotName)
	if snapName == "" {
		snapName = S3MetadataBaseSnapshotName
	}
	info, infoErr := store.GetVolumeInfo(ctx, snapName)
	exists, err := cowObjectPresent(info, infoErr)
	if err != nil {
		return fmt.Errorf("lookup s3 metadata base snapshot %s: %w", snapName, err)
	}
	if !exists {
		if _, err := store.engine.CreateSnapshotFromVolume(volName, snapName, false); err != nil {
			if !isCowSemantic(err, cubecow.SemAlreadyExists) {
				return fmt.Errorf("create s3 metadata base snapshot %s from %s: %w", snapName, volName, err)
			}
		}
	}
	base.SnapshotName = snapName
	return nil
}

// packS3MetadataVolume encodes dir onto the metadata disk without mounting it.
// Idempotent: a retry reformats the volume.
func (m *S3Cow) packS3MetadataVolume(ctx context.Context, volName, dir string) error {
	volName = strings.TrimSpace(volName)
	dir = strings.TrimSpace(dir)
	if volName == "" || dir == "" {
		return fmt.Errorf("s3 metadata volume name and source dir are required")
	}
	if IsS3MetadataBaseName(volName) {
		return fmt.Errorf("refusing to pack onto node-local s3 metadata base")
	}
	cleanDir, err := validateS3MetadataDir(dir)
	if err != nil {
		return err
	}
	info, err := os.Lstat(cleanDir)
	if err != nil {
		return fmt.Errorf("stat s3 metadata source dir %s: %w", cleanDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("s3 metadata source dir %s is not a directory", cleanDir)
	}
	dev, _, err := m.createOrResolveVolumePath(ctx, volName, s3MetadataBaseSizeBytes)
	if err != nil {
		return err
	}
	if dev, err = requireS3DevicePath(volName, "CreateVolume", dev); err != nil {
		return err
	}
	if err := packS3MetadataDevice(cleanDir, dev); err != nil {
		_ = deactivateS3Object(ctx, m, volName, cowKindVolume)
		return err
	}
	return nil
}

// CloneS3MetadataFromParent creates the child package／sandbox metadata disk
// as a snapshot of the parent's metadata volume (template / snapshot /
// pause). If the parent volume is missing, falls back to cloning the
// node-local base. Pause resume uses this with childID=sandboxID so the
// pause package can be deleted afterwards.
func CloneS3MetadataFromParent(ctx context.Context, backend, parentID, childID, mountPath string) error {
	if !isS3CatalogBackend(backend) {
		return nil
	}
	parentID = strings.TrimSpace(parentID)
	childID = strings.TrimSpace(childID)
	mountPath = strings.TrimSpace(mountPath)
	if childID == "" || mountPath == "" {
		return fmt.Errorf("s3 metadata child id and mount path are required")
	}
	if err := EnsureS3MetadataBase(ctx); err != nil {
		return err
	}
	store, err := requireS3Cow()
	if err != nil {
		return err
	}
	if store == nil {
		return fmt.Errorf("s3 cow store is not initialized")
	}

	unlockPkg := lockS3MetadataPackage(childID)
	defer unlockPkg()

	source := ""
	if parentID != "" && parentID != childID {
		for _, candidate := range []string{S3MetadataSnapshotName(parentID), S3MetadataVolumeName(parentID)} {
			if candidate == "" {
				continue
			}
			info, infoErr := store.GetVolumeInfo(ctx, candidate)
			exists, err := cowObjectPresent(info, infoErr)
			if err != nil {
				return fmt.Errorf("lookup parent s3 metadata %s: %w", candidate, err)
			}
			if exists {
				source = candidate
				break
			}
		}
	}
	vol, err := store.deriveMetadataSnapshotLocked(ctx, childID, source)
	if err != nil {
		return err
	}
	if err := mountS3MetadataLocked(childID, vol.FilePath, mountPath); err != nil {
		return err
	}
	return persistDerived(childID, vol.VolumeName, mountPath)
}

// MountS3MetadataAt mounts the package metadata disk at mountPath.
// IO always goes through a RW volume (s3-meta-<id>). If only the sealed
// snap remains, it is cloned to that volume first — never activate／mount
// the package snap for metadata IO. After Fetch, import_lvol may already
// be a volume under the snap name; that name is used only when cloning
// into s3-meta-<id> is not possible.
func MountS3MetadataAt(ctx context.Context, backend, snapshotID, mountPath string) error {
	return mountS3MetadataAt(ctx, backend, snapshotID, mountPath, false)
}

// MountS3MetadataForRecovery skips packages being written or cleaned up.
// The check and mount share the same operation guard as BeginS3PackageWrite.
func MountS3MetadataForRecovery(ctx context.Context, backend, snapshotID, mountPath string) error {
	return mountS3MetadataAt(ctx, backend, snapshotID, mountPath, true)
}

// WithMountedS3Metadata mounts a sealed S3 package's metadata disk temporarily,
// invokes fn while holding the per-package lock and read operation guard, and
// releases the temporary mount via defer. When this call cloned s3-meta-<id>
// from the sealed snapshot, the temporary RW clone is deleted while leaving the
// sealed snapshot intact; if s3-meta-<id> already existed (e.g. an unsealed
// package), it is only unmounted so its only metadata copy is never destroyed.
// Non-S3 backends invoke fn directly without mounting or releasing anything.
func WithMountedS3Metadata(ctx context.Context, backend, snapshotID, mountPath string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if !isS3CatalogBackend(backend) {
		return fn()
	}
	id := strings.TrimSpace(snapshotID)
	mountPath = strings.TrimSpace(mountPath)
	if id == "" || mountPath == "" {
		return fmt.Errorf("s3 metadata snapshot_id and mount path are required")
	}
	store, err := requireS3Cow()
	if err != nil {
		return err
	}
	if store == nil {
		return fn()
	}

	unlockPkg := lockS3MetadataPackage(id)
	defer unlockPkg()

	releaseRead, err := beginS3MetadataRead(id)
	if err != nil {
		return err
	}
	defer releaseRead()

	var mounted, createdClone bool
	defer func() {
		if createdClone {
			if relErr := releaseS3MetadataVolumeLockedForPkg(ctx, id, false); relErr != nil {
				CubeLog.Warnf("release temporary s3 metadata volume for %s after read: %v", id, relErr)
			}
			return
		}
		if mounted {
			if umountErr := unmountS3MetadataPathIfMounted(mountPath); umountErr != nil {
				CubeLog.Warnf("unmount temporary s3 metadata path %s for %s after read: %v", mountPath, id, umountErr)
			}
		}
	}()

	mounted, createdClone, err = mountS3MetadataLockedForPkg(ctx, store, id, mountPath)
	if err != nil {
		return err
	}
	return fn()
}

func mountS3MetadataAt(ctx context.Context, backend, snapshotID, mountPath string, recovery bool) error {
	if !isS3CatalogBackend(backend) {
		return nil
	}
	id := strings.TrimSpace(snapshotID)
	mountPath = strings.TrimSpace(mountPath)
	if id == "" || mountPath == "" {
		return fmt.Errorf("s3 metadata snapshot_id and mount path are required")
	}
	store, err := requireS3Cow()
	if err != nil {
		return err
	}
	if store == nil {
		return nil
	}

	if recovery {
		releaseRecovery, ok := tryBeginS3MetadataRecovery(id)
		if !ok {
			return nil
		}
		defer releaseRecovery()
	}

	unlockPkg := lockS3MetadataPackage(id)
	defer unlockPkg()

	_, _, err = mountS3MetadataLockedForPkg(ctx, store, id, mountPath)
	return err
}

func mountS3MetadataLockedForPkg(ctx context.Context, store *S3Cow, id, mountPath string) (mounted bool, createdClone bool, err error) {
	name, createdClone, err := store.ensureS3MetadataRWVolumeLocked(ctx, id)
	if err != nil {
		return false, false, err
	}
	if name == "" {
		return false, false, nil
	}
	devPath, err := store.ResolveDevPath(ctx, name, cowKindVolume)
	if err != nil {
		return false, createdClone, fmt.Errorf("resolve s3 metadata volume %s: %w", name, err)
	}
	if err := mountS3MetadataLocked(id, devPath, mountPath); err != nil {
		return false, createdClone, err
	}
	if err := persistDerived(id, name, mountPath); err != nil {
		return true, createdClone, err
	}
	return true, createdClone, nil
}

// RollbackMetadataOwnerID names the metadata copy a rollback reads after the
// sandbox performing it, not after the snapshot it comes from. Two sandboxes
// rolling back to the same snapshot therefore get a disk each instead of
// fighting over one, and destroy knows which one to reclaim.
func RollbackMetadataOwnerID(sandboxID string) string {
	id := strings.TrimSpace(sandboxID)
	if id == "" {
		return ""
	}
	return id + rollbackMetadataOwnerSuffix
}

// MaterializeRollbackSnapshotMetadata produces a plain metadata directory for
// the shim from the sealed disk. XFS returns an empty path (no-op).
func MaterializeRollbackSnapshotMetadata(ctx context.Context, backend, snapshotID, sandboxID string) (string, error) {
	if !isS3CatalogBackend(backend) {
		return "", nil
	}
	snapshotID = strings.TrimSpace(snapshotID)
	sandboxID = strings.TrimSpace(sandboxID)
	if snapshotID == "" || sandboxID == "" {
		return "", fmt.Errorf("rollback metadata snapshot_id and sandbox_id are required")
	}
	if err := pathutil.ValidateSafeID(sandboxID); err != nil {
		return "", fmt.Errorf("invalid rollback metadata sandbox_id: %w", err)
	}
	// Drop any stale metadata copy/mount from an interrupted rollback.
	if err := ReleaseRollbackSnapshotMetadata(ctx, backend, sandboxID); err != nil {
		return "", err
	}
	owner := RollbackMetadataOwnerID(sandboxID)
	dst := rollbackMetadataMountPath(sandboxID)
	if dst == "" {
		return "", fmt.Errorf("rollback metadata path for sandbox %s is empty", sandboxID)
	}
	mnt := rollbackMetadataTempMountPath(dst)
	if err := CloneS3MetadataFromParent(ctx, backend, snapshotID, owner, mnt); err != nil {
		_ = ReleaseS3MetadataDerivedVolume(ctx, backend, owner)
		_ = os.RemoveAll(mnt) // NOCC:Path Traversal()
		return "", err
	}
	copyErr := os.CopyFS(filepath.Join(dst, "snapshot"), os.DirFS(filepath.Join(mnt, "snapshot")))
	relErr := ReleaseS3MetadataDerivedVolume(ctx, backend, owner)
	rmErr := os.RemoveAll(mnt) // NOCC:Path Traversal()
	var validateErr error
	if copyErr == nil {
		validateErr = validateRollbackSnapshotDir(dst)
	}
	if err := errors.Join(copyErr, validateErr); err != nil {
		_ = os.RemoveAll(dst) // NOCC:Path Traversal()
		return "", errors.Join(err, relErr, rmErr)
	}
	// A clone-release failure is not fatal; the deferred release retries it.
	if relErr != nil || rmErr != nil {
		CubeLog.Warnf("rollback metadata %s materialized; releasing derived clone: %v", dst, errors.Join(relErr, rmErr))
	}
	return dst, nil
}

func validateRollbackSnapshotDir(dst string) error {
	for _, name := range []string{"config.json", "state.json"} {
		rel := filepath.Join("snapshot", name)
		if err := validateJSONObjectFile(filepath.Join(dst, rel)); err != nil {
			return fmt.Errorf("validate materialized rollback %s: %w", rel, err)
		}
	}
	return nil
}

// ReleaseRollbackSnapshotMetadata removes this sandbox's materialized copy;
// the package's sealed snapshot is left intact.
func ReleaseRollbackSnapshotMetadata(ctx context.Context, backend, sandboxID string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil
	}
	if err := pathutil.ValidateSafeID(sandboxID); err != nil {
		return fmt.Errorf("invalid rollback metadata sandbox_id: %w", err)
	}
	owner := RollbackMetadataOwnerID(sandboxID)
	if owner == "" {
		return nil
	}
	if isS3CatalogBackend(backend) {
		if dst := rollbackMetadataMountPath(sandboxID); dst != "" {
			// Unmount first to clean up mounts left by crashed/older Cubelets.
			unlockPkg := lockS3MetadataPackage(owner)
			umountErr := errors.Join(
				unmountS3MetadataPathIfMounted(rollbackMetadataTempMountPath(dst)),
				unmountS3MetadataPathIfMounted(dst),
			)
			unlockPkg()
			if umountErr != nil {
				return umountErr
			}
		}
	}
	if err := ReleaseS3MetadataDerivedVolume(ctx, backend, owner); err != nil {
		return err
	}
	if !isS3CatalogBackend(backend) {
		return nil
	}
	if dst := rollbackMetadataMountPath(sandboxID); dst != "" {
		mnt := rollbackMetadataTempMountPath(dst)
		if err := os.RemoveAll(mnt); err != nil && !os.IsNotExist(err) { // NOCC:Path Traversal()
			return fmt.Errorf("remove rollback metadata temp mount %s: %w", mnt, err)
		}
		if err := os.RemoveAll(dst); err != nil && !os.IsNotExist(err) { // NOCC:Path Traversal()
			return fmt.Errorf("remove rollback metadata dir %s: %w", dst, err)
		}
	}
	return nil
}

func rollbackMetadataMountPath(sandboxID string) string {
	id := strings.TrimSpace(sandboxID)
	if id == "" || pathutil.ValidateSafeID(id) != nil {
		return ""
	}
	home := SnapshotHome(cow.BackendS3, SnapshotKindNormal, id)
	if home == "" {
		return ""
	}
	return filepath.Join(home, rollbackMetadataDirName)
}

func rollbackMetadataTempMountPath(dst string) string {
	return dst + ".mnt"
}

// UnmountPackageMetadata unmounts a package's metadata disk without deleting it.
func UnmountPackageMetadata(backend, snapshotID, metaDir string) error {
	if !isS3CatalogBackend(backend) {
		return nil
	}
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil
	}
	if err := pathutil.ValidateSafeID(id); err != nil {
		return fmt.Errorf("invalid s3 metadata snapshot_id: %w", err)
	}
	unlockPkg := lockS3MetadataPackage(id)
	defer unlockPkg()
	var unmountErr error
	if dir := strings.TrimSpace(metaDir); dir != "" {
		unmountErr = errors.Join(unmountErr, unmountS3MetadataPathIfMounted(dir))
	}
	if mountPath := getS3MetadataMount(id); mountPath != "" {
		unmountErr = errors.Join(unmountErr, unmountS3MetadataPathIfMounted(mountPath))
	}
	return unmountErr
}

// ReleaseS3MetadataVolume unmounts and deletes the derived metadata volume
// together with the package's sealed metadata snapshot. Use it when the
// package itself is going away. The node-local base is never deleted.
func ReleaseS3MetadataVolume(ctx context.Context, backend, snapshotID string) error {
	return releaseS3MetadataVolume(ctx, backend, snapshotID, true)
}

// ReleaseS3MetadataDerivedVolume unmounts and deletes only the RW clone that
// was made to read a package's metadata, leaving the sealed snapshot in place.
// Callers that merely borrow a package (rollback) must use this: the sealed
// snap belongs to the snapshot, not to the operation reading it.
func ReleaseS3MetadataDerivedVolume(ctx context.Context, backend, snapshotID string) error {
	return releaseS3MetadataVolume(ctx, backend, snapshotID, false)
}

func releaseS3MetadataVolume(ctx context.Context, backend, snapshotID string, dropPackageSnapshot bool) error {
	if !isS3CatalogBackend(backend) {
		return nil
	}
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil
	}
	name := S3MetadataVolumeName(id)
	if IsS3MetadataBaseName(name) {
		return nil
	}

	unlockPkg := lockS3MetadataPackage(id)
	defer unlockPkg()
	return releaseS3MetadataVolumeLockedForPkg(ctx, id, dropPackageSnapshot)
}

func releaseS3MetadataVolumeLockedForPkg(ctx context.Context, id string, dropPackageSnapshot bool) error {
	name := S3MetadataVolumeName(id)
	if IsS3MetadataBaseName(name) {
		return nil
	}

	var umountErr error
	if p := getS3MetadataMount(id); p != "" {
		umountErr = unmountS3MetadataPathIfMounted(p)
	}
	if p := getDerivedMountPath(id); p != "" {
		if err := unmountS3MetadataPathIfMounted(p); err != nil {
			umountErr = errors.Join(umountErr, err)
		}
	}
	for _, kind := range []string{SnapshotKindPause, SnapshotKindNormal} {
		meta := SnapshotMetaDir(cow.BackendS3, kind, id)
		if err := unmountS3MetadataPathIfMounted(meta); err != nil {
			umountErr = errors.Join(umountErr, err)
		}
	}

	store, err := requireS3Cow()
	if err != nil {
		return errors.Join(umountErr, err)
	}
	if store != nil {
		if err := store.DeleteByKind(ctx, name, cowKindVolume); err != nil {
			warnVolumeDeleteDeferred(ctx, name, cowKindVolume, err)
		}
		if snap := S3MetadataSnapshotName(id); snap != "" && dropPackageSnapshot {
			if err := store.DeleteByKind(ctx, snap, cowKindSnapshot); err != nil {
				umountErr = errors.Join(umountErr, fmt.Errorf("delete s3 metadata snapshot %s: %w", snap, err))
			}
		}
	}
	s3MetadataMu.Lock()
	delete(s3MetadataMounts, id)
	dropErr := dropDerivedLocked(id)
	s3MetadataMu.Unlock()
	if dropErr != nil {
		umountErr = errors.Join(umountErr, dropErr)
	}
	return umountErr
}

func (m *S3Cow) deriveMetadataSnapshotLocked(ctx context.Context, snapshotID, sourceName string) (*cowVolume, error) {
	source := strings.TrimSpace(sourceName)
	if source == "" {
		source = S3MetadataBaseSnapshotName
		if base, err := loadS3MetadataBaseState(); err == nil {
			if snap := strings.TrimSpace(base.SnapshotName); snap != "" {
				source = snap
			}
		}
	}
	volumeName := S3MetadataVolumeName(snapshotID)
	if IsS3MetadataBaseName(volumeName) {
		return nil, fmt.Errorf("refusing to derive s3 metadata onto the node-local base")
	}
	devPath, err := m.createOrResolveVolumeFromSnapshot(ctx, source, volumeName)
	if err != nil {
		return nil, fmt.Errorf("derive s3 metadata volume %s from %s: %w", volumeName, source, err)
	}
	return newCowVolume(volumeName, cowKindVolume, 0, devPath), nil
}

// ensureS3MetadataRWVolumeLocked returns the cubecow name that should be
// mounted for package metadata IO, and reports whether this call created a new
// RW clone from the sealed snapshot. Prefer s3-meta-<id> (volume). When only
// the sealed snap exists, clone it into that volume. Caller must hold
// lockS3MetadataPackage(packageID).
func (m *S3Cow) ensureS3MetadataRWVolumeLocked(ctx context.Context, packageID string) (string, bool, error) {
	id := strings.TrimSpace(packageID)
	if id == "" {
		return "", false, fmt.Errorf("s3 metadata package id is required")
	}
	volName := S3MetadataVolumeName(id)
	if IsS3MetadataBaseName(volName) {
		return "", false, fmt.Errorf("refusing to use node-local s3 metadata base as package disk")
	}
	volInfo, volErr := m.GetVolumeInfo(ctx, volName)
	volExists, err := cowObjectPresent(volInfo, volErr)
	if err != nil {
		return "", false, fmt.Errorf("lookup s3 metadata volume %s: %w", volName, err)
	}
	if volExists {
		return volName, false, nil
	}

	snapName := S3MetadataSnapshotName(id)
	if snapName == "" || IsS3MetadataBaseName(snapName) {
		return "", false, nil
	}
	snapInfo, snapErr := m.GetVolumeInfo(ctx, snapName)
	snapExists, err := cowObjectPresent(snapInfo, snapErr)
	if err != nil {
		return "", false, fmt.Errorf("lookup s3 metadata snap %s: %w", snapName, err)
	}
	if !snapExists {
		return "", false, nil
	}

	// Sealed package snap → private RW volume for mount／sandbox IO.
	if _, err := m.createOrResolveVolumeFromSnapshot(ctx, snapName, volName); err != nil {
		// Fetch import_lvol may already materialize a RW volume under the
		// snap name; use it directly when cloning is not possible.
		if isCowSemantic(err, cubecow.SemInvalidArgument) || isCowSemantic(err, cubecow.SemPreconditionFailed) {
			return snapName, false, nil
		}
		return "", false, fmt.Errorf("clone s3 metadata %s from %s: %w", volName, snapName, err)
	}
	return volName, true, nil
}

func getS3MetadataMount(snapshotID string) string {
	s3MetadataMu.Lock()
	defer s3MetadataMu.Unlock()
	return s3MetadataMounts[snapshotID]
}

func setS3MetadataMount(snapshotID, mountPath string) {
	s3MetadataMu.Lock()
	s3MetadataMounts[snapshotID] = filepath.Clean(mountPath)
	s3MetadataMu.Unlock()
}

func getDerivedMountPath(snapshotID string) string {
	s3MetadataMu.Lock()
	defer s3MetadataMu.Unlock()
	state, err := loadS3MetadataState()
	if err != nil || state == nil || state.Derived == nil {
		return ""
	}
	if rec, ok := state.Derived[snapshotID]; ok {
		return strings.TrimSpace(rec.MountPath)
	}
	return ""
}

func mountS3MetadataLocked(snapshotID, devicePath, mountPath string) error {
	if err := pathutil.ValidateNoTraversal(mountPath); err != nil {
		return fmt.Errorf("invalid s3 metadata mount path: %w", err)
	}
	if err := os.MkdirAll(mountPath, 0o755); err != nil {
		return fmt.Errorf("mkdir s3 metadata mount %s: %w", mountPath, err)
	}
	canonical, err := coremount.CanonicalizePath(mountPath)
	if err != nil {
		return fmt.Errorf("resolve s3 metadata mount %s: %w", mountPath, err)
	}
	mountPath = canonical
	prev := getS3MetadataMount(snapshotID)
	if prev != "" {
		if resolved, err := coremount.CanonicalizePath(prev); err == nil {
			prev = resolved
		}
	}
	if prev != "" && filepath.Clean(prev) != mountPath {
		if err := unmountS3MetadataPathIfMounted(prev); err != nil {
			return err
		}
	}
	if s3MetadataIsMounted(mountPath) {
		src := s3MetadataMountSource(mountPath)
		if src == "" {
			return fmt.Errorf("cannot identify mounted s3 metadata source at %s; refusing to unmount", mountPath)
		}
		want := filepath.Clean(strings.TrimSpace(devicePath))
		if resolved, err := filepath.EvalSymlinks(src); err == nil {
			src = resolved
		}
		if resolved, err := filepath.EvalSymlinks(want); err == nil {
			want = resolved
		}
		if src == want {
			setS3MetadataMount(snapshotID, mountPath)
			return nil
		}
		// Path busy with a different device — never treat as success.
		if err := unmountS3MetadataPathIfMounted(mountPath); err != nil {
			return fmt.Errorf("s3 metadata mount %s busy (%s), umount for %s: %w", mountPath, src, want, err)
		}
	}
	if err := mountS3MetadataDevice(devicePath, mountPath); err != nil {
		return err
	}
	setS3MetadataMount(snapshotID, mountPath)
	return nil
}

func unmountS3MetadataPathIfMounted(mountPath string) error {
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" || filepath.Clean(mountPath) == "." {
		return nil
	}
	if resolved, err := coremount.CanonicalizePath(mountPath); err == nil {
		mountPath = resolved
	}
	if !s3MetadataIsMounted(mountPath) {
		return nil
	}
	if err := unmountS3MetadataPath(mountPath); err != nil {
		return fmt.Errorf("umount s3 metadata %s: %w", mountPath, err)
	}
	s3MetadataMu.Lock()
	for id, p := range s3MetadataMounts {
		if filepath.Clean(p) == filepath.Clean(mountPath) {
			delete(s3MetadataMounts, id)
		}
	}
	s3MetadataMu.Unlock()
	return nil
}

func persistDerived(snapshotID, volName, mountPath string) error {
	s3MetadataMu.Lock()
	defer s3MetadataMu.Unlock()
	return persistDerivedLocked(snapshotID, volName, mountPath)
}

func persistDerivedLocked(snapshotID, volName, mountPath string) error {
	state, err := loadS3MetadataState()
	if err != nil {
		return err
	}
	if state.Derived == nil {
		state.Derived = map[string]s3MetadataDerivedRecord{}
	}
	state.Derived[snapshotID] = s3MetadataDerivedRecord{
		SnapshotID: snapshotID,
		VolName:    volName,
		MountPath:  filepath.Clean(mountPath),
	}
	return saveS3MetadataState(state)
}

func dropDerived(snapshotID string) error {
	s3MetadataMu.Lock()
	defer s3MetadataMu.Unlock()
	return dropDerivedLocked(snapshotID)
}

func dropDerivedLocked(snapshotID string) error {
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil
	}
	state, err := loadS3MetadataState()
	if err != nil {
		return err
	}
	if state.Derived == nil {
		return nil
	}
	delete(state.Derived, id)
	return saveS3MetadataState(state)
}

func deactivateS3Object(ctx context.Context, store cow.Store, name, kind string) error {
	name = strings.TrimSpace(name)
	if store == nil || name == "" {
		return nil
	}
	err := store.DeactivateByKind(ctx, name, kind)
	if err == nil || isCowSemantic(err, cubecow.SemNotFound) {
		return nil
	}
	return err
}

func loadS3MetadataState() (*s3MetadataState, error) {
	state := &s3MetadataState{Derived: map[string]s3MetadataDerivedRecord{}}
	raw, err := readS3MetadataKV()
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return state, nil
	}
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, fmt.Errorf("decode s3 metadata state: %w", err)
	}
	if state.Derived == nil {
		state.Derived = map[string]s3MetadataDerivedRecord{}
	}
	return state, nil
}

func saveS3MetadataState(state *s3MetadataState) error {
	if state == nil {
		return nil
	}
	body, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeS3MetadataKV(body)
}

func readS3MetadataKV() ([]byte, error) {
	if testS3MetadataKV != nil {
		return testS3MetadataKV.Get()
	}
	if localStorage == nil || localStorage.db == nil {
		return nil, nil
	}
	b, err := localStorage.db.Get(s3MetadataBucket, s3MetadataStateKey)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return b, nil
}

func writeS3MetadataKV(body []byte) error {
	if testS3MetadataKV != nil {
		return testS3MetadataKV.Set(body)
	}
	if localStorage == nil || localStorage.db == nil {
		return nil
	}
	return localStorage.db.Set(s3MetadataBucket, s3MetadataStateKey, body)
}

func formatS3MetadataBaseDeviceImpl(devicePath string) error {
	devicePath = strings.TrimSpace(devicePath)
	if devicePath == "" {
		return errS3EmptyDevicePath(S3MetadataBaseVolumeName, "CreateVolume")
	}
	// Use 4096-byte blocks: s3lvol NVMe devices typically expose 4K
	// physical/logical sectors, and mkfs.ext4 -b 1024 fails with
	// "Invalid argument while setting blocksize; too small for device".
	cmds := [][]string{
		{"mkfs.ext4", "-F", "-O", "^has_journal", "-b", "4096", devicePath},
	}
	for _, cmd := range cmds {
		if _, stderr, err := utils.ExecV(cmd, cmdTimeout); err != nil {
			return fmt.Errorf("mkfs.ext4 s3 metadata base failed:%s", stderr)
		}
	}
	return nil
}

func mkfsExt4PopulateArgs(dir, dev string, dryRun bool) []string {
	cmd := []string{"mkfs.ext4"}
	if dryRun {
		cmd = append(cmd, "-n")
	}
	return append(cmd, "-F", "-O", "^has_journal", "-b", "4096", "-d", dir, dev)
}

func packS3MetadataDeviceImpl(dir, dev string) error {
	dir = strings.TrimSpace(dir)
	dev = strings.TrimSpace(dev)
	if dir == "" {
		return fmt.Errorf("s3 metadata source dir is required")
	}
	if dev == "" {
		return errS3EmptyDevicePath("metadata", "CreateVolume")
	}
	cmd := mkfsExt4PopulateArgs(dir, dev, false)
	if _, stderr, err := execS3MetadataPack(cmd, cmdTimeout); err != nil {
		packErr := fmt.Errorf("mkfs.ext4 -d %s %s: %w", dir, dev, err)
		if msg := strings.TrimSpace(stderr); msg != "" {
			return fmt.Errorf("%w: %s", packErr, msg)
		}
		return packErr
	}
	return nil
}

func s3ProbeTempParent() string {
	if localStorage == nil || localStorage.config == nil {
		return ""
	}
	if strings.TrimSpace(localStorage.config.DataPath) == "" &&
		strings.TrimSpace(localStorage.config.RootPath) == "" {
		return ""
	}
	parent := CubeletStorageWorkPath()
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return ""
	}
	return parent
}

// checkMkfsExt4PopulateSupportImpl probes mkfs.ext4 -d support once per process
// so S3 init fails fast on unsupported hosts.
func checkMkfsExt4PopulateSupportImpl() error {
	if mkfsExt4PopulateSupported.Load() {
		return nil
	}
	tmpDir, err := os.MkdirTemp(s3ProbeTempParent(), "cubelet-mkfs-ext4-probe-*")
	if err != nil {
		return fmt.Errorf("probe mkfs.ext4 -d support: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir) // NOCC:Path Traversal()

	rootDir := filepath.Join(tmpDir, "root")
	if err := os.Mkdir(rootDir, 0o755); err != nil {
		return fmt.Errorf("probe mkfs.ext4 -d support: create root dir: %w", err)
	}
	imgPath := filepath.Join(tmpDir, "probe.img")
	f, err := os.OpenFile(imgPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("probe mkfs.ext4 -d support: create probe image: %w", err)
	}
	truncErr := f.Truncate(s3MetadataBaseSizeBytes)
	closeErr := f.Close()
	if err := errors.Join(truncErr, closeErr); err != nil {
		return fmt.Errorf("probe mkfs.ext4 -d support: size probe image: %w", err)
	}
	cmd := mkfsExt4PopulateArgs(rootDir, imgPath, true)
	if _, stderr, err := execS3MetadataPack(cmd, cmdTimeout); err != nil {
		probeErr := fmt.Errorf("mkfs.ext4 -d is not supported or unavailable: %w", err)
		if msg := strings.TrimSpace(stderr); msg != "" {
			return fmt.Errorf("%w: %s", probeErr, msg)
		}
		return probeErr
	}
	mkfsExt4PopulateSupported.Store(true)
	return nil
}

func mountS3MetadataDeviceImpl(devicePath, mountPath string) error {
	devicePath = strings.TrimSpace(devicePath)
	if devicePath == "" {
		return errS3EmptyDevicePath("metadata", "ActivateVolume")
	}
	// The type is fixed: formatS3MetadataBaseDeviceImpl makes every metadata
	// disk ext4, and package disks are clones of that base. Naming it skips
	// mount's own filesystem probe, which reads the device from user space
	// while udev is still probing the same freshly attached namespace. On a
	// storage target backed by a busy disk those reads, each widened by the
	// device's readahead, were most of a mount that outran cmdTimeout.
	start := time.Now()
	_, stderr, err := execS3MetadataMount([]string{"mount", "-t", "ext4", devicePath, mountPath}, cmdTimeout)
	if err != nil {
		// stderr alone is empty when the command is killed at its deadline,
		// which is exactly when the cause matters most. Keep the exec error
		// (exit status or signal) and how long the mount ran against its
		// budget, so a timeout and a refused mount read differently.
		mountErr := fmt.Errorf("mount s3 metadata %s at %s failed after %s (timeout %s): %w",
			devicePath, mountPath, time.Since(start).Round(time.Millisecond), cmdTimeout, err)
		if msg := strings.TrimSpace(stderr); msg != "" {
			return fmt.Errorf("%w: %s", mountErr, msg)
		}
		return mountErr
	}
	return nil
}

func unmountS3MetadataPathImpl(mountPath string) error {
	if _, stderr, err := utils.ExecV([]string{"umount", mountPath}, cmdTimeout); err != nil {
		if _, _, lazyErr := utils.ExecV([]string{"umount", "-l", mountPath}, cmdTimeout); lazyErr != nil {
			return fmt.Errorf("umount s3 metadata %s failed:%s", mountPath, stderr)
		}
	}
	return nil
}

func s3MetadataIsMountedImpl(mountPath string) bool {
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" || filepath.Clean(mountPath) == "." {
		return false
	}
	if s3MetadataMountSource(mountPath) != "" {
		return true
	}
	return s3MetadataIsMountedByDev(mountPath)
}

// s3MetadataMountSourceImpl resolves aliases before looking up the kernel mount.
func s3MetadataMountSourceImpl(mountPath string) string {
	if strings.TrimSpace(mountPath) == "" {
		return ""
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	return s3MetadataMountSourceFrom(f, mountPath)
}

func s3MetadataMountSourceFrom(reader io.Reader, mountPath string) string {
	mountPath = strings.TrimSpace(mountPath)
	if mountPath == "" || filepath.Clean(mountPath) == "." {
		return ""
	}
	mountPath, err := coremount.CanonicalizePath(strings.TrimSpace(mountPath))
	if err != nil {
		return ""
	}
	mounts, err := mountinfo.GetMountsFromReader(reader, mountinfo.SingleEntryFilter(mountPath))
	if err != nil || len(mounts) == 0 {
		return ""
	}
	return filepath.Clean(mounts[0].Source)
}

func s3MetadataIsMountedByDev(mountPath string) bool {
	var st, parent unix.Stat_t
	if err := unix.Stat(mountPath, &st); err != nil {
		return false
	}
	if err := unix.Stat(filepath.Dir(mountPath), &parent); err != nil {
		return false
	}
	return st.Dev != parent.Dev
}
