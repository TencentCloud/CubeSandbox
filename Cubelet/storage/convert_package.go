// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// ErrConvertSameBackend is returned when a package is asked to convert onto
// the backend it already uses.
var ErrConvertSameBackend = errors.New("source and target storage backend are the same")

// ErrConvertUnsupportedBackend rejects every direction except xfs → cubestor
// and juicefs → cubestor.
var ErrConvertUnsupportedBackend = errors.New("only xfs and juicefs can be converted to cubestor")

// ErrConvertInProgress reports that the same target ID is already being
// converted on this Cubelet. Callers must not start a second copy.
var ErrConvertInProgress = errors.New("conversion for this target id is already in progress")

// convertCleanupTimeout bounds cleanup of a failed or canceled conversion.
const convertCleanupTimeout = 60 * time.Second

// convertOps is the volume I/O used by ConvertPackage. Tests replace it.
type convertOps interface {
	resolveSource(ctx context.Context, backend, name, kind string) (path string, size uint64, err error)
	importVolume(ctx context.Context, srcPath, dstName, volumeType string) error
	deleteObject(ctx context.Context, name, kind string) error
}

type realConvertOps struct{}

var packageConvertOps convertOps = realConvertOps{}

func (realConvertOps) resolveSource(ctx context.Context, backend, name, kind string) (string, uint64, error) {
	store, err := localStorage.storeForBackend(backend)
	if err != nil {
		return "", 0, err
	}
	path, err := store.ResolveDevPath(ctx, name, kind)
	if err != nil {
		return "", 0, err
	}
	size, err := store.GetSizeBytes(ctx, name)
	if err != nil {
		return "", 0, err
	}
	return path, size, nil
}

func (realConvertOps) importVolume(ctx context.Context, srcPath, dstName, volumeType string) error {
	hs, err := requireHybridStore()
	if err != nil {
		return err
	}
	return hs.ImportVolume(ctx, srcPath, dstName, volumeType)
}

func (realConvertOps) deleteObject(ctx context.Context, name, kind string) error {
	hs, err := requireHybridStore()
	if err != nil {
		return err
	}
	return hs.DeleteByKind(ctx, name, kind)
}

// convertTargets tracks in-flight target IDs on this Cubelet.
var (
	convertTargetsMu sync.Mutex
	convertTargets   = map[string]struct{}{}
)

func acquireConvertTargetLock(targetID string) (func(), error) {
	convertTargetsMu.Lock()
	defer convertTargetsMu.Unlock()
	if _, busy := convertTargets[targetID]; busy {
		return nil, fmt.Errorf("%w: %s", ErrConvertInProgress, targetID)
	}
	convertTargets[targetID] = struct{}{}
	return func() {
		convertTargetsMu.Lock()
		delete(convertTargets, targetID)
		convertTargetsMu.Unlock()
	}, nil
}

// ConvertPackage copies one xfs or juicefs template or user-snapshot package
// onto cubestor under targetID via `cubestorcli import`. The source catalog
// and volumes are left intact. Pause packages are rejected.
func ConvertPackage(ctx context.Context, sourceBackend, sourceID, targetBackend, targetID string) (*SnapshotCatalogEntry, error) {
	srcBackend, dstBackend, err := convertiblePair(sourceBackend, targetBackend)
	if err != nil {
		return nil, err
	}
	sourceID = strings.TrimSpace(sourceID)
	targetID = strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return nil, errors.New("source_id and target_id are required")
	}
	if err := pathutil.ValidateSafeID(sourceID); err != nil {
		return nil, fmt.Errorf("invalid source_id: %w", err)
	}
	if err := pathutil.ValidateSafeID(targetID); err != nil {
		return nil, fmt.Errorf("invalid target_id: %w", err)
	}
	if sourceID == targetID {
		return nil, errors.New("target_id must differ from source_id")
	}
	release, err := acquireConvertTargetLock(targetID)
	if err != nil {
		return nil, err
	}
	defer release()

	// Reuse a previous attempt's complete, published cubestor package.
	existing, err := GetLocalSnapshotFor(ctx, dstBackend, targetID)
	if err != nil && !errors.Is(err, ErrSnapshotCatalogNotFound) {
		return nil, err
	}
	if existing != nil {
		complete, err := convertedPackageComplete(ctx, existing)
		if err != nil {
			return nil, fmt.Errorf("check converted package %s: %w", targetID, err)
		}
		if complete {
			return existing, nil
		}
	}

	src, err := GetLocalSnapshotFor(ctx, srcBackend, sourceID)
	if err != nil {
		return nil, err
	}
	if src.Kind == CatalogKindPauseSnapshot {
		return nil, errors.New("pause snapshots cannot be converted")
	}
	if strings.TrimSpace(src.RootfsVol) == "" {
		return nil, errors.New("source catalog has no rootfs volume")
	}

	// Clean any incomplete leftovers of this target ID before restarting.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), convertCleanupTimeout)
	err = discardConvertedTarget(cleanupCtx, targetID, existing != nil)
	cancelCleanup()
	if err != nil {
		return nil, fmt.Errorf("clean previous conversion of %s: %w", targetID, err)
	}

	home := SnapshotHome(dstBackend, SnapshotKindNormal, targetID)
	stageHome := home + ".converting"
	if err := EnsureSnapshotPackage(dstBackend, stageHome); err != nil {
		return nil, err
	}
	meta := filepath.Join(stageHome, SnapshotMetadataDir)
	if err := copyMetaFiles(ctx, src.MetaDir, meta); err != nil {
		_ = os.RemoveAll(stageHome)
		return nil, err
	}

	kind := normalizedConvertKind(src.Kind, targetID)
	volumeType := CubestorVolumeTypeSnapshot
	if kind == CatalogKindTemplate {
		volumeType = CubestorVolumeTypeTemplate
	}

	// Only roll back volumes created by this attempt.
	var imported []string
	renamed, published := false, false
	defer func() {
		if !published {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), convertCleanupTimeout)
			defer cancel()
			_ = removeConvertedObjects(cleanupCtx, targetID, renamed, imported...)
		}
	}()
	rootfsName := cowTemplateRootfsName(targetID)
	rootfsSize, err := importObject(ctx, srcBackend, src.RootfsVol, catalogKindOrSnapshot(src.RootfsKind), rootfsName, volumeType, &imported)
	if err != nil {
		return nil, fmt.Errorf("convert rootfs: %w", err)
	}

	memoryName := ""
	memoryKind := ""
	if strings.TrimSpace(src.MemoryVol) != "" {
		memoryName = cowTemplateMemoryName(targetID)
		if _, err := importObject(ctx, srcBackend, src.MemoryVol, catalogKindOrSnapshot(src.MemoryKind), memoryName, volumeType, &imported); err != nil {
			return nil, fmt.Errorf("convert memory: %w", err)
		}
		memoryKind = cowKindVolume
	}

	rootfsSizeBytes := src.RootfsSizeBytes
	if rootfsSizeBytes == 0 {
		rootfsSizeBytes = rootfsSize
	}
	entry := &SnapshotCatalogEntry{
		SnapshotID:        targetID,
		InstanceType:      src.InstanceType,
		SpecDir:           src.SpecDir,
		SnapshotPath:      home,
		MetaDir:           filepath.Join(home, SnapshotMetadataDir),
		RootfsVol:         rootfsName,
		RootfsKind:        cowKindVolume,
		MemoryVol:         memoryName,
		MemoryKind:        memoryKind,
		RootfsSizeBytes:   rootfsSizeBytes,
		ComponentVersions: maps.Clone(src.ComponentVersions),
		EnvdInitHash:      src.EnvdInitHash,
		Kind:              kind,
		Backend:           dstBackend,
	}

	if err := EnsureShimSpecDirLink(stageHome, entry.SpecDir); err != nil {
		return nil, err
	}
	if err := persistSnapshotCatalogFile(dstBackend, entry, meta, stageHome); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(stageHome, home); err != nil {
		return nil, fmt.Errorf("publish converted package %s: %w", targetID, err)
	}
	renamed = true
	cacheSnapshotCatalog(dstBackend, entry)
	if err := publishCubestorMetadata(ctx, targetID); err != nil {
		return nil, err
	}
	published = true
	return entry, nil
}

func normalizedConvertKind(kind, targetID string) string {
	if kind != "" {
		return kind
	}
	if strings.HasPrefix(targetID, "tpl-") {
		return CatalogKindTemplate
	}
	return CatalogKindRuntimeSnapshot
}

func convertedPackageComplete(ctx context.Context, entry *SnapshotCatalogEntry) (bool, error) {
	if strings.TrimSpace(entry.RootfsVol) == "" || entry.MetaDir == "" || strings.HasSuffix(entry.SnapshotPath, ".converting") {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(entry.MetaDir, snapshotCatalogFileName)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	// Reuse the publisher's shared FULL checks, including memory when present.
	hs, err := requireHybridStore()
	if err != nil {
		return false, err
	}
	names, err := cubestorPackageObjectNames(ctx, entry.SnapshotID)
	if err != nil {
		return false, err
	}
	return hs.getPublisher().alreadyPublished(ctx, entry.SnapshotID, names)
}

func discardConvertedTarget(ctx context.Context, targetID string, hasCatalog bool) error {
	home := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)
	// A matching volume name alone does not identify a previous conversion.
	if !hasCatalog {
		if _, err := os.Stat(home + ".converting"); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return removeConvertedObjects(ctx, targetID, hasCatalog, cowTemplateRootfsName(targetID), cowTemplateMemoryName(targetID))
}

func removeConvertedObjects(ctx context.Context, targetID string, hasCatalog bool, names ...string) error {
	// Keep the catalog or staging directory until every volume is gone.
	for _, name := range names {
		if err := packageConvertOps.deleteObject(ctx, name, cowKindVolume); err != nil {
			return err
		}
	}
	if hasCatalog {
		if err := RemoveCubestorSnapshotMetadata(targetID); err != nil {
			return err
		}
	}
	return os.RemoveAll(SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID) + ".converting")
}

func convertiblePair(sourceBackend, targetBackend string) (string, string, error) {
	src, err := cow.NormalizeBackend(sourceBackend)
	if err != nil {
		return "", "", err
	}
	dst, err := cow.NormalizeBackend(targetBackend)
	if err != nil {
		return "", "", err
	}
	if src == dst {
		return "", "", ErrConvertSameBackend
	}
	if dst == cow.BackendCubestor && (src == cow.BackendXFS || src == cow.BackendJFS) {
		return src, dst, nil
	}
	return "", "", fmt.Errorf("%w: %s -> %s", ErrConvertUnsupportedBackend, src, dst)
}

func catalogKindOrSnapshot(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case cowKindVolume:
		return cowKindVolume
	default:
		return cowKindSnapshot
	}
}

func importObject(ctx context.Context, srcBackend, srcName, srcKind, dstName, volumeType string, imported *[]string) (uint64, error) {
	srcPath, size, err := packageConvertOps.resolveSource(ctx, srcBackend, srcName, srcKind)
	if err != nil {
		return 0, err
	}
	if size == 0 {
		return 0, fmt.Errorf("object %s is empty", srcName)
	}
	err = packageConvertOps.importVolume(ctx, srcPath, dstName, volumeType)
	if err == nil || (ctx.Err() != nil && !errors.Is(err, ErrCowObjectAlreadyExists)) {
		*imported = append(*imported, dstName)
	}
	if err != nil {
		return 0, err
	}
	return size, nil
}

func copyMetaFiles(ctx context.Context, srcDir, dstDir string) error {
	srcDir = strings.TrimSpace(srcDir)
	if srcDir == "" {
		return errors.New("source metadata directory is empty")
	}
	info, err := os.Stat(srcDir)
	if err != nil {
		return fmt.Errorf("stat source metadata dir %s: %w", srcDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("source metadata path %s is not a directory", srcDir)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	return copyDirSkipCatalog(ctx, srcDir, dstDir)
}

func copyDirSkipCatalog(ctx context.Context, srcDir, dstDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Name() == snapshotCatalogFileName {
			continue
		}
		src := filepath.Join(srcDir, entry.Name())
		dst := filepath.Join(dstDir, entry.Name())
		if entry.IsDir() {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			if err := copyDirSkipCatalog(ctx, src, dst); err != nil {
				return err
			}
			continue
		}
		if err := copyRegularFile(ctx, src, dst); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		readN, readErr := in.Read(buf)
		if readN > 0 {
			if _, err := out.Write(buf[:readN]); err != nil {
				_ = out.Close()
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = out.Close()
			return readErr
		}
	}
	return out.Close()
}
