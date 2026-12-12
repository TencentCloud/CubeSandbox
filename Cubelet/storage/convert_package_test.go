// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

type fakeConvertOps struct {
	dir       string
	reads     []string
	created   []string
	sealed    []string
	published []string
	deleted   []string
}

func (f *fakeConvertOps) readDevice(_ context.Context, _, name, _ string) (io.ReadCloser, uint64, error) {
	f.reads = append(f.reads, name)
	return io.NopCloser(io.LimitReader(neverEnding('x'), 8)), 8, nil
}

func (f *fakeConvertOps) createVolume(_ context.Context, _, name string, size uint64) (string, error) {
	f.created = append(f.created, name)
	path := filepath.Join(f.dir, name)
	file, err := os.Create(path)
	if err != nil {
		return "", err
	}
	if err := file.Truncate(int64(size)); err != nil {
		_ = file.Close()
		return "", err
	}
	return path, file.Close()
}

func (f *fakeConvertOps) sealSnapshot(_ context.Context, _, volumeName, snapshotName string) error {
	f.sealed = append(f.sealed, volumeName+"->"+snapshotName)
	path := filepath.Join(f.dir, snapshotName)
	return os.WriteFile(path, []byte("sealed"), 0o644)
}

func (f *fakeConvertOps) publish(_ context.Context, _, name string) error {
	f.published = append(f.published, name)
	return nil
}

func (f *fakeConvertOps) deleteObject(_ context.Context, _, name, _ string) error {
	f.deleted = append(f.deleted, name)
	_ = os.Remove(filepath.Join(f.dir, name))
	return nil
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestConvertPackageCopiesCatalogAndKeepsNewID(t *testing.T) {
	root := t.TempDir()
	cfg := &Config{StorageBackend: "cubecow", RootPath: root, DataPath: root}
	cfg.Cow.Cubestor.SharedDir = filepath.Join(root, "shared")
	prevStore := localStorage
	prevOps := packageConvertOps
	prevX := snapshotCatalogRootsSnapshot(cow.BackendXFS)
	prevC := snapshotCatalogRootsSnapshot(cow.BackendCubestor)
	localStorage = &local{config: cfg}
	ops := &fakeConvertOps{dir: t.TempDir()}
	packageConvertOps = ops
	t.Cleanup(func() {
		localStorage = prevStore
		packageConvertOps = prevOps
		SetSnapshotCatalogRootsFor(cow.BackendXFS, prevX...)
		SetSnapshotCatalogRootsFor(cow.BackendCubestor, prevC...)
	})

	SetSnapshotCatalogRootsFor(cow.BackendXFS, SnapshotKindRoot(cow.BackendXFS, SnapshotKindNormal))
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, filepath.Join(CubestorSharedRoot(), SnapshotKindNormal))

	sourceID := "tpl-source000000000000001"
	home := SnapshotHome(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendXFS, home))
	meta := SnapshotMetaDir(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, os.WriteFile(filepath.Join(meta, "note.txt"), []byte("keep-me"), 0o644))
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendXFS, &SnapshotCatalogEntry{
		SnapshotID:        sourceID,
		SnapshotPath:      home,
		MetaDir:           meta,
		RootfsVol:         "src-rootfs",
		RootfsKind:        cowKindSnapshot,
		MemoryVol:         "src-memory",
		MemoryKind:        cowKindSnapshot,
		RootfsSizeBytes:   4096,
		SpecDir:           "2C2048M",
		ComponentVersions: map[string]string{"cube-agent": "v1"},
		Kind:              CatalogKindTemplate,
		Backend:           cow.BackendXFS,
	}))

	targetID := "tpl-target000000000000001"
	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, got.SnapshotID)
	require.Equal(t, cow.BackendCubestor, got.Backend)
	require.Equal(t, cowTemplateRootfsName(targetID), got.RootfsVol)
	require.Equal(t, cowKindSnapshot, got.RootfsKind)
	require.Equal(t, "2C2048M", got.SpecDir)
	require.Equal(t, "v1", got.ComponentVersions["cube-agent"])

	note, err := os.ReadFile(filepath.Join(got.MetaDir, "note.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep-me", string(note))
	_, err = os.Stat(filepath.Join(got.MetaDir, snapshotCatalogFileName))
	require.NoError(t, err)

	loaded, err := GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, loaded.SnapshotID)
	link, err := os.Readlink(filepath.Join(got.SnapshotPath, "2C2048M"))
	require.NoError(t, err)
	require.Equal(t, SnapshotMetadataDir, link)
	require.NotContains(t, ops.reads, targetID)
	require.Equal(t, []string{"src-rootfs", "src-memory"}, ops.reads)
	require.Equal(t, []string{cowTemplateRootfsName(targetID), cowTemplateMemoryName(targetID)}, ops.published)

	pauseID := "snap-pause0000000000000001"
	pauseHome := SnapshotHome(cow.BackendXFS, SnapshotKindNormal, pauseID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendXFS, pauseHome))
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendXFS, &SnapshotCatalogEntry{
		SnapshotID:   pauseID,
		SnapshotPath: pauseHome,
		MetaDir:      SnapshotMetaDir(cow.BackendXFS, SnapshotKindNormal, pauseID),
		RootfsVol:    "pause-rootfs",
		RootfsKind:   cowKindSnapshot,
		Kind:         CatalogKindPauseSnapshot,
		Backend:      cow.BackendXFS,
	}))
	_, err = ConvertPackage(context.Background(), "xfs", pauseID, "cubestor", "snap-target00000000000001")
	require.Error(t, err)
	require.Contains(t, err.Error(), "pause")
}

func TestConvertPackageRejectsSameBackendAndPause(t *testing.T) {
	_, err := ConvertPackage(context.Background(), "xfs", "tpl-a", "cow", "tpl-b")
	require.ErrorIs(t, err, ErrConvertSameBackend)
	_, err = ConvertPackage(context.Background(), "xfs", "tpl-a", "jfs", "tpl-b")
	require.ErrorIs(t, err, ErrConvertUnsupportedBackend)
	_, err = ConvertPackage(context.Background(), "cubestor", "tpl-a", "xfs", "tpl-b")
	require.ErrorIs(t, err, ErrConvertUnsupportedBackend)
	_, err = ConvertPackage(context.Background(), "s3", "tpl-a", "cubestor", "tpl-b")
	require.ErrorIs(t, err, ErrConvertUnsupportedBackend)
}
