// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// ErrConvertSameBackend is returned when a package is asked to convert onto
// the backend it already uses.
var ErrConvertSameBackend = errors.New("source and target storage backend are the same")

// ErrConvertUnsupportedBackend rejects every direction except xfs → cubestor
// and juicefs → cubestor.
var ErrConvertUnsupportedBackend = errors.New("only xfs and juicefs can be converted to cubestor")

// convertOps is the volume I/O used by ConvertPackage. Tests replace it.
type convertOps interface {
	readDevice(ctx context.Context, backend, name, kind string) (io.ReadCloser, uint64, error)
	createVolume(ctx context.Context, backend, name string, size uint64) (string, error)
	sealSnapshot(ctx context.Context, backend, volumeName, snapshotName string) error
	publish(ctx context.Context, backend, name string) error
	deleteObject(ctx context.Context, backend, name, kind string) error
}

type realConvertOps struct{}

var packageConvertOps convertOps = realConvertOps{}

func (realConvertOps) readDevice(ctx context.Context, backend, name, kind string) (io.ReadCloser, uint64, error) {
	store, err := localStorage.storeForBackend(backend)
	if err != nil {
		return nil, 0, err
	}
	path, err := store.ResolveDevPath(ctx, name, kind)
	if err != nil {
		return nil, 0, err
	}
	size, err := store.GetSizeBytes(ctx, name)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	return f, size, nil
}

func (realConvertOps) createVolume(ctx context.Context, backend, name string, size uint64) (string, error) {
	store, err := localStorage.storeForBackend(backend)
	if err != nil {
		return "", err
	}
	switch typed := store.(type) {
	case *XfsCow:
		return typed.createTemplateVolumePath(name, size)
	case *HybridStore:
		vol, err := typed.create(ctx, name, size, cowKindVolume)
		if err != nil {
			return "", err
		}
		if vol == nil || strings.TrimSpace(vol.FilePath) == "" {
			return "", fmt.Errorf("cubestor volume %s has no device path", name)
		}
		return vol.FilePath, nil
	default:
		return "", fmt.Errorf("backend %s cannot create a raw volume", backend)
	}
}

func (realConvertOps) sealSnapshot(ctx context.Context, backend, volumeName, snapshotName string) error {
	store, err := localStorage.storeForBackend(backend)
	if err != nil {
		return err
	}
	xfs, ok := store.(*XfsCow)
	if !ok {
		return nil
	}
	_, err = xfs.createTemplateSnapshotPath(volumeName, snapshotName)
	return err
}

func (realConvertOps) publish(ctx context.Context, backend, name string) error {
	store, err := localStorage.storeForBackend(backend)
	if err != nil {
		return err
	}
	hs, ok := store.(*HybridStore)
	if !ok {
		return nil
	}
	if err := hs.deactivateLocked(ctx, name); err != nil {
		return err
	}
	if err := hs.publishVolume(ctx, name); err != nil {
		return err
	}
	return hs.markShared(ctx, name)
}

func (realConvertOps) deleteObject(ctx context.Context, backend, name, kind string) error {
	store, err := localStorage.storeForBackend(backend)
	if err != nil {
		return err
	}
	if strings.TrimSpace(kind) == "" {
		kind = cowKindVolume
	}
	return store.DeleteByKind(ctx, name, kind)
}

// ConvertPackage copies one template or user-snapshot package onto another
// CoW backend and writes a new catalog under targetID. The source catalog
// and its volumes are left in place. Pause packages are rejected.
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
	if sourceID == targetID {
		return nil, errors.New("target_id must differ from source_id")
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

	home := SnapshotHome(dstBackend, SnapshotKindNormal, targetID)
	if err := EnsureSnapshotPackage(dstBackend, home); err != nil {
		return nil, err
	}
	meta := SnapshotMetaDir(dstBackend, SnapshotKindNormal, targetID)
	if err := copyMetaFiles(src.MetaDir, meta); err != nil {
		_ = os.RemoveAll(home)
		return nil, err
	}

	rootfsKind, err := importObject(ctx, srcBackend, src.RootfsVol, catalogKindOrSnapshot(src.RootfsKind), dstBackend, cowTemplateRootfsName(targetID))
	if err != nil {
		_ = os.RemoveAll(home)
		return nil, fmt.Errorf("convert rootfs: %w", err)
	}
	memoryName := ""
	memoryKind := ""
	if strings.TrimSpace(src.MemoryVol) != "" {
		memoryName = cowTemplateMemoryName(targetID)
		memoryKind, err = importObject(ctx, srcBackend, src.MemoryVol, catalogKindOrSnapshot(src.MemoryKind), dstBackend, memoryName)
		if err != nil {
			_ = packageConvertOps.deleteObject(ctx, dstBackend, cowTemplateRootfsName(targetID), rootfsKind)
			_ = os.RemoveAll(home)
			return nil, fmt.Errorf("convert memory: %w", err)
		}
	}

	entry := &SnapshotCatalogEntry{
		SnapshotID:        targetID,
		InstanceType:      src.InstanceType,
		SpecDir:           src.SpecDir,
		SnapshotPath:      home,
		MetaDir:           meta,
		RootfsVol:         cowTemplateRootfsName(targetID),
		RootfsKind:        rootfsKind,
		MemoryVol:         memoryName,
		MemoryKind:        memoryKind,
		RootfsSizeBytes:   src.RootfsSizeBytes,
		ComponentVersions: cloneStringMap(src.ComponentVersions),
		EnvdInitHash:      src.EnvdInitHash,
		Kind:              src.Kind,
		Backend:           dstBackend,
	}
	if entry.Kind == "" {
		if strings.HasPrefix(targetID, "tpl-") {
			entry.Kind = CatalogKindTemplate
		} else {
			entry.Kind = CatalogKindRuntimeSnapshot
		}
	}
	if err := WriteSnapshotCatalogFor(dstBackend, entry); err != nil {
		discardConvertedPackage(ctx, dstBackend, entry, home)
		return nil, err
	}
	if err := EnsureShimSpecDirLink(home, entry.SpecDir); err != nil {
		discardConvertedPackage(ctx, dstBackend, entry, home)
		return nil, err
	}
	// Template packages are written straight onto the shared root. Snapshot
	// packages are captured locally and become visible to other nodes only
	// after this publish.
	if isCubestorBackend(dstBackend) {
		if err := publishCubestorMetadata(ctx, targetID); err != nil {
			discardConvertedPackage(ctx, dstBackend, entry, home)
			return nil, err
		}
	}
	return entry, nil
}

func discardConvertedPackage(ctx context.Context, backend string, entry *SnapshotCatalogEntry, home string) {
	if entry != nil {
		if entry.RootfsVol != "" {
			_ = packageConvertOps.deleteObject(ctx, backend, entry.RootfsVol, catalogKindOrSnapshot(entry.RootfsKind))
		}
		if entry.MemoryVol != "" {
			_ = packageConvertOps.deleteObject(ctx, backend, entry.MemoryVol, catalogKindOrSnapshot(entry.MemoryKind))
		}
	}
	if strings.TrimSpace(home) != "" {
		_ = os.RemoveAll(home)
	}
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

func importObject(ctx context.Context, srcBackend, srcName, srcKind, dstBackend, dstName string) (string, error) {
	reader, size, err := packageConvertOps.readDevice(ctx, srcBackend, srcName, srcKind)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	if size == 0 {
		return "", fmt.Errorf("object %s is empty", srcName)
	}

	dstNorm, err := cow.NormalizeBackend(dstBackend)
	if err != nil {
		return "", err
	}
	seal := cow.IsReflinkBackend(dstNorm) && srcKind == cowKindSnapshot
	writeName := dstName
	if seal {
		writeName = dstName + "-import"
	}
	path, err := packageConvertOps.createVolume(ctx, dstBackend, writeName, size)
	if err != nil {
		return "", err
	}
	if err := writeDevice(path, reader, size); err != nil {
		_ = packageConvertOps.deleteObject(ctx, dstBackend, writeName, cowKindVolume)
		return "", err
	}
	finalKind := srcKind
	if seal {
		if err := packageConvertOps.sealSnapshot(ctx, dstBackend, writeName, dstName); err != nil {
			_ = packageConvertOps.deleteObject(ctx, dstBackend, writeName, cowKindVolume)
			return "", err
		}
		if err := packageConvertOps.deleteObject(ctx, dstBackend, writeName, cowKindVolume); err != nil {
			CubeLog.Warnf("convert: scratch volume %s delete failed: %v", writeName, err)
		}
		finalKind = cowKindSnapshot
	}
	if err := packageConvertOps.publish(ctx, dstBackend, dstName); err != nil {
		_ = packageConvertOps.deleteObject(ctx, dstBackend, dstName, finalKind)
		return "", err
	}
	return finalKind, nil
}

func writeDevice(path string, src io.Reader, n uint64) error {
	if n > uint64(math.MaxInt64) {
		return fmt.Errorf("object size %d is too large to copy", n)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	written, err := io.CopyBuffer(f, io.LimitReader(src, int64(n)), buf)
	if err != nil {
		_ = f.Close()
		return err
	}
	if uint64(written) != n {
		_ = f.Close()
		return fmt.Errorf("short copy of %s: wrote %d of %d", path, written, n)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func copyMetaFiles(srcDir, dstDir string) error {
	srcDir = strings.TrimSpace(srcDir)
	if srcDir == "" {
		return nil
	}
	info, err := os.Stat(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	return copyDirSkipCatalog(srcDir, dstDir)
}

func copyDirSkipCatalog(srcDir, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == snapshotCatalogFileName {
			continue
		}
		src := filepath.Join(srcDir, entry.Name())
		dst := filepath.Join(dstDir, entry.Name())
		if entry.IsDir() {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			if err := copyDirSkipCatalog(src, dst); err != nil {
				return err
			}
			continue
		}
		if err := copyRegularFile(src, dst); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
