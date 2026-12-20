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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

type fakeConvertOps struct {
	dir          string
	resolved     []string
	imported     []string
	importSrcs   map[string]string
	createdTypes map[string]string
	deleted      []string

	resolveErr map[string]error
	importErr  map[string]error
	deleteErr  map[string]error
	readSize   map[string]uint64
	onImport   func(ctx context.Context, srcPath, dstName, volumeType string) error
}

func (f *fakeConvertOps) resolveSource(_ context.Context, _, name, _ string) (string, uint64, error) {
	f.resolved = append(f.resolved, name)
	if err, ok := f.resolveErr[name]; ok {
		return "", 0, err
	}
	size := uint64(4096)
	if override, ok := f.readSize[name]; ok {
		size = override
	}
	return filepath.Join(f.dir, "src-"+name), size, nil
}

func (f *fakeConvertOps) importVolume(ctx context.Context, srcPath, dstName, volumeType string) error {
	f.imported = append(f.imported, dstName)
	if f.importSrcs == nil {
		f.importSrcs = make(map[string]string)
	}
	f.importSrcs[dstName] = srcPath
	if f.createdTypes == nil {
		f.createdTypes = make(map[string]string)
	}
	f.createdTypes[dstName] = volumeType
	if f.onImport != nil {
		if err := f.onImport(ctx, srcPath, dstName, volumeType); err != nil {
			return err
		}
	}
	if err, ok := f.importErr[dstName]; ok {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(f.dir, dstName), []byte("virtual_size 4096\nflags full\n"), 0o644)
}

func (f *fakeConvertOps) deleteObject(ctx context.Context, name, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.deleted = append(f.deleted, name)
	if err, ok := f.deleteErr[name]; ok {
		return err
	}
	_ = os.Remove(filepath.Join(f.dir, name))
	return nil
}

// newConvertTestEnv wires localStorage, catalog roots, and a fake ops into the
// convert path and restores every global on cleanup.
func newConvertTestEnv(t *testing.T) (*fakeConvertOps, string) {
	t.Helper()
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
	localStorage.cubestorManager = &HybridStore{
		run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			bare := cubestorTestArgs(args)
			require.Equal(t, []string{"info", "--name"}, bare[:2])
			out, err := os.ReadFile(filepath.Join(ops.dir, bare[2]))
			if errors.Is(err, os.ErrNotExist) {
				// Absent volumes reach Cubelet as structured JSON errors.
				return cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: "+bare[2]+" not found"), errors.New("exit status 1")
			}
			return out, err
		},
	}
	t.Cleanup(func() {
		localStorage = prevStore
		packageConvertOps = prevOps
		SetSnapshotCatalogRootsFor(cow.BackendXFS, prevX...)
		SetSnapshotCatalogRootsFor(cow.BackendCubestor, prevC...)
		snapshotCatalogMu.Lock()
		for _, ns := range snapshotCatalogs {
			clear(ns.index)
		}
		snapshotCatalogMu.Unlock()
	})
	SetSnapshotCatalogRootsFor(cow.BackendXFS, SnapshotKindRoot(cow.BackendXFS, SnapshotKindNormal))
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, filepath.Join(CubestorSharedRoot(), SnapshotKindNormal))
	return ops, root
}

// seedConvertSource writes a source catalog with one rootfs and optional memory
// volume, plus a metadata file that must survive the conversion.
func seedConvertSource(t *testing.T, sourceID string, withMemory bool) {
	t.Helper()
	home := SnapshotHome(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendXFS, home))
	meta := SnapshotMetaDir(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, os.WriteFile(filepath.Join(meta, "note.txt"), []byte("keep-me"), 0o644))
	entry := &SnapshotCatalogEntry{
		SnapshotID:        sourceID,
		SnapshotPath:      home,
		MetaDir:           meta,
		RootfsVol:         "src-rootfs",
		RootfsKind:        cowKindSnapshot,
		RootfsSizeBytes:   4096,
		SpecDir:           "2C2048M",
		ComponentVersions: map[string]string{"cube-agent": "v1"},
		Kind:              CatalogKindTemplate,
		Backend:           cow.BackendXFS,
	}
	if withMemory {
		entry.MemoryVol = "src-memory"
		entry.MemoryKind = cowKindSnapshot
	}
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendXFS, entry))
}

func TestConvertPackageCopiesCatalogAndKeepsNewID(t *testing.T) {
	ops, _ := newConvertTestEnv(t)

	sourceID := "tpl-source000000000000001"
	seedConvertSource(t, sourceID, true)

	targetID := "tpl-target000000000000001"
	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, got.SnapshotID)
	require.Equal(t, cow.BackendCubestor, got.Backend)
	require.Equal(t, cowTemplateRootfsName(targetID), got.RootfsVol)
	require.Equal(t, cowKindVolume, got.RootfsKind)
	require.Equal(t, cowTemplateMemoryName(targetID), got.MemoryVol)
	require.Equal(t, cowKindVolume, got.MemoryKind)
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
	require.Equal(t, []string{"src-rootfs", "src-memory"}, ops.resolved)
	require.Equal(t, []string{cowTemplateRootfsName(targetID), cowTemplateMemoryName(targetID)}, ops.imported)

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
}

func TestConvertPackageRejectsConcurrentSameTarget(t *testing.T) {
	targetID := "tpl-concurrent00000000001"
	release, err := acquireConvertTargetLock(targetID)
	require.NoError(t, err)
	defer release()

	_, err = acquireConvertTargetLock(targetID)
	require.ErrorIs(t, err, ErrConvertInProgress)

	otherID := "tpl-concurrent00000000002"
	releaseOther, err := acquireConvertTargetLock(otherID)
	require.NoError(t, err, "a different target ID must not be blocked")
	releaseOther()
}

func TestCopyRegularFileHonorsContextCancellation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := copyRegularFile(ctx, src, dst)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCopyMetaFilesRejectsMissingSourceDir(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "meta")
	require.Error(t, copyMetaFiles(context.Background(), "", dst))
	require.Error(t, copyMetaFiles(context.Background(), filepath.Join(t.TempDir(), "does-not-exist"), dst))

	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o644))
	require.Error(t, copyMetaFiles(context.Background(), notADir, dst))
}

func TestConvertPackageRetryCleansPreviousAttempt(t *testing.T) {
	ops, _ := newConvertTestEnv(t)

	sourceID := "tpl-retry-source000000001"
	seedConvertSource(t, sourceID, false)

	targetID := "tpl-retry-target000000001"
	stageHome := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID) + ".converting"
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, stageHome))
	require.NoError(t, os.WriteFile(filepath.Join(stageHome, SnapshotMetadataDir, "partial.txt"), []byte("partial"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ops.dir, cowTemplateRootfsName(targetID)), []byte("stale"), 0o644))

	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, got.SnapshotID)
	require.NoFileExists(t, filepath.Join(stageHome, SnapshotMetadataDir, "partial.txt"),
		"retry must remove the previous attempt's staging directory")
	require.Contains(t, ops.deleted, cowTemplateRootfsName(targetID),
		"retry must delete the previous attempt's volume before importing")
	require.NoFileExists(t, filepath.Join(got.MetaDir, "partial.txt"))
}

func TestConvertPackageFallsBackToImportedRootfsSize(t *testing.T) {
	_, _ = newConvertTestEnv(t)

	sourceID := "snap-nosize00000000000001"
	home := SnapshotHome(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendXFS, home))
	meta := SnapshotMetaDir(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendXFS, &SnapshotCatalogEntry{
		SnapshotID:   sourceID,
		SnapshotPath: home,
		MetaDir:      meta,
		RootfsVol:    "src-rootfs",
		RootfsKind:   cowKindSnapshot,
		SpecDir:      "2C2048M",
		Kind:         CatalogKindRuntimeSnapshot,
		Backend:      cow.BackendXFS,
	}))

	targetID := "snap-targetsize0000000001"
	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, uint64(4096), got.RootfsSizeBytes)
	require.Empty(t, got.MemoryVol)
	require.NoError(t, RemoveCubestorSnapshotMetadata(targetID))
}

func TestConvertPackageStagesBeforeAtomicRename(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, true)

	finalHome := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)
	stageHome := finalHome + ".converting"
	var sawFinalBeforeRename bool

	ops.onImport = func(context.Context, string, string, string) error {
		if _, err := os.Stat(finalHome); err == nil {
			sawFinalBeforeRename = true
		}
		return nil
	}

	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.False(t, sawFinalBeforeRename, "the final package must not exist before the atomic rename")

	require.Equal(t, finalHome, got.SnapshotPath)
	require.NotContains(t, got.SnapshotPath, ".converting")
	require.NoDirExists(t, stageHome, "staging directory must be gone after the rename")

	require.FileExists(t, filepath.Join(got.MetaDir, snapshotCatalogFileName))
	require.FileExists(t, filepath.Join(got.MetaDir, "note.txt"))
	link, err := os.Readlink(filepath.Join(got.SnapshotPath, "2C2048M"))
	require.NoError(t, err)
	require.Equal(t, SnapshotMetadataDir, link)

	body, err := os.ReadFile(filepath.Join(got.MetaDir, snapshotCatalogFileName))
	require.NoError(t, err)
	require.NotContains(t, string(body), ".converting")
}

func TestConvertPackageStagingIsNotDiscoverable(t *testing.T) {
	_, _ = newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, false)

	stageHome := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID) + ".converting"
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, stageHome))
	require.NoError(t, os.WriteFile(filepath.Join(stageHome, SnapshotMetadataDir, "note.txt"), []byte("partial"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stageHome, SnapshotMetadataDir, snapshotCatalogFileName), []byte("{}"), 0o644))

	_, err := GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, targetID)
	require.ErrorIs(t, err, ErrSnapshotCatalogNotFound,
		"a staging package must never be discoverable as the target ID")
}

func TestConvertPackageFailedCopyLeavesNoVisiblePackage(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, false)
	ops.resolveErr = map[string]error{"src-rootfs": errors.New("device resolve failed")}

	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.ErrorContains(t, err, "device resolve failed")

	finalHome := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)
	require.NoDirExists(t, finalHome, "a failed conversion must not publish a package")
	require.NoDirExists(t, finalHome+".converting", "staging must be cleaned after a failure")
	_, err = GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, targetID)
	require.ErrorIs(t, err, ErrSnapshotCatalogNotFound)
}

func TestConvertPackageShimLinkFailureDiscards(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	home := SnapshotHome(cow.BackendXFS, SnapshotKindNormal, sourceID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendXFS, home))
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendXFS, &SnapshotCatalogEntry{
		SnapshotID:   sourceID,
		SnapshotPath: home,
		MetaDir:      SnapshotMetaDir(cow.BackendXFS, SnapshotKindNormal, sourceID),
		RootfsVol:    "src-rootfs",
		RootfsKind:   cowKindSnapshot,
		SpecDir:      "bad/spec",
		Kind:         CatalogKindTemplate,
		Backend:      cow.BackendXFS,
	}))

	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.Error(t, err)
	require.Contains(t, ops.deleted, cowTemplateRootfsName(targetID),
		"the imported rootfs must be discarded when the package cannot be finalized")
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID))
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)+".converting")
}

func TestConvertPackageCancelsDuringRootfsImport(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-cancel-target000000001"
	seedConvertSource(t, sourceID, false)

	ctx, cancel := context.WithCancel(context.Background())
	ops.onImport = func(_ context.Context, _, dstName, _ string) error {
		if dstName == cowTemplateRootfsName(targetID) {
			cancel()
		}
		return nil
	}

	_, err := ConvertPackage(ctx, "xfs", sourceID, "cubestor", targetID)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, ops.deleted, cowTemplateRootfsName(targetID),
		"partial rootfs volume must be deleted on an independent context after cancel")
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID))
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)+".converting")
}

func TestConvertPackageCancelsDuringMetaCopy(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-cancel-target000000001"
	seedConvertSource(t, sourceID, false)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ConvertPackage(ctx, "xfs", sourceID, "cubestor", targetID)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, ops.resolved, "a canceled conversion must not start resolving source volumes")
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)+".converting")
}

func TestConvertPackageCleanupRunsAfterCancellation(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-cancel-target000000001"
	seedConvertSource(t, sourceID, true)

	ctx, cancel := context.WithCancel(context.Background())
	ops.onImport = func(_ context.Context, _, dstName, _ string) error {
		if dstName == cowTemplateMemoryName(targetID) {
			cancel()
		}
		return nil
	}

	_, err := ConvertPackage(ctx, "xfs", sourceID, "cubestor", targetID)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, ops.deleted, cowTemplateRootfsName(targetID),
		"cleanup must run even though the request context is canceled")
	require.Contains(t, ops.deleted, cowTemplateMemoryName(targetID))
}

func TestConvertPackageLockReleasedAfterFailure(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, false)
	ops.resolveErr = map[string]error{"src-rootfs": errors.New("boom")}

	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.Error(t, err)

	ops.resolveErr = nil
	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, got.SnapshotID)
}

func TestConvertPackageReusesCompletedPackage(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, true)

	first, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, []string{"src-rootfs", "src-memory"}, ops.resolved)

	ops.resolved = nil
	ops.imported = nil
	ops.deleted = nil

	second, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, second.SnapshotID)
	require.Empty(t, ops.resolved, "a complete package must not be resolved again")
	require.Empty(t, ops.imported, "a complete package must not be imported again")
	require.Empty(t, ops.deleted, "a complete package must not be deleted")
	require.Equal(t, first.RootfsVol, second.RootfsVol)
}

func TestConvertPackageRechecksSharedVolumes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		withMemory    bool
		missingMemory bool
		rootfsInfo    string
		wantImports   int
		wantErr       string
	}{
		{name: "missing memory", withMemory: true, missingMemory: true, wantImports: 2},
		{name: "incomplete rootfs", rootfsInfo: "virtual_size 4096\nflags clean\n", wantImports: 1},
		{name: "complete rootfs only"},
		{name: "info failed", withMemory: true, rootfsInfo: "invalid info", wantErr: "virtual_size missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops, _ := newConvertTestEnv(t)
			seedConvertSource(t, "tpl-src", tc.withMemory)
			convert := func() (*SnapshotCatalogEntry, error) {
				return ConvertPackage(context.Background(), "xfs", "tpl-src", "cubestor", "tpl-dst")
			}
			entry, err := convert()
			require.NoError(t, err)
			ops.deleted, ops.imported = nil, nil
			if tc.missingMemory {
				require.NoError(t, os.Remove(filepath.Join(ops.dir, entry.MemoryVol)))
			}
			if tc.rootfsInfo != "" {
				require.NoError(t, os.WriteFile(filepath.Join(ops.dir, entry.RootfsVol), []byte(tc.rootfsInfo), 0o644))
			}
			_, err = convert()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, ops.imported, tc.wantImports)
			if tc.wantImports == 0 {
				require.Empty(t, ops.deleted)
			}
			if tc.withMemory {
				require.FileExists(t, filepath.Join(ops.dir, entry.MemoryVol))
			}
		})
	}
}

func TestConvertPackageRetryAfterImportFailure(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, false)

	ops.importErr = map[string]error{cowTemplateRootfsName(targetID): errors.New("import failed")}
	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.ErrorContains(t, err, "import failed")
	require.Empty(t, ops.deleted, "a failed import does not establish ownership")
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID))

	ops.importErr = nil
	ops.resolved = nil
	got, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.NoError(t, err)
	require.Equal(t, targetID, got.SnapshotID)
	require.Equal(t, []string{"src-rootfs"}, ops.resolved)
}

func TestConvertPackageMemoryFailureDeletesRootfs(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, true)
	ops.resolveErr = map[string]error{"src-memory": errors.New("memory resolve failed")}

	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.ErrorContains(t, err, "memory resolve failed")
	require.Contains(t, ops.deleted, cowTemplateRootfsName(targetID))
	require.NoDirExists(t, SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, targetID)+".converting")
}

func TestConvertPackageDoesNotTouchSource(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, true)

	srcMeta := SnapshotMetaDir(cow.BackendXFS, SnapshotKindNormal, sourceID)

	ops.resolveErr = map[string]error{"src-memory": errors.New("boom")}
	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.Error(t, err)

	require.NotContains(t, ops.deleted, "src-rootfs", "source volumes must never be deleted")
	require.NotContains(t, ops.deleted, "src-memory", "source volumes must never be deleted")
	require.FileExists(t, filepath.Join(srcMeta, snapshotCatalogFileName), "source catalog must survive")
	require.FileExists(t, filepath.Join(srcMeta, "note.txt"), "source metadata must survive")

	src, err := GetLocalSnapshotFor(context.Background(), cow.BackendXFS, sourceID)
	require.NoError(t, err)
	require.Equal(t, "src-rootfs", src.RootfsVol)
}

func TestConvertPackageEmptySourceRootfsRejected(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	sourceID := "tpl-stage-source000000001"
	targetID := "tpl-stage-target0000000001"
	seedConvertSource(t, sourceID, false)
	ops.readSize = map[string]uint64{"src-rootfs": 0}

	_, err := ConvertPackage(context.Background(), "xfs", sourceID, "cubestor", targetID)
	require.ErrorContains(t, err, "empty")
	require.Empty(t, ops.imported, "no destination volume may be imported for an empty source")
}

func TestConvertPackageRejectsUnsafeIDs(t *testing.T) {
	_, root := newConvertTestEnv(t)
	sentinel := filepath.Join(root, "keep-me")
	require.NoError(t, os.WriteFile(sentinel, []byte("ok"), 0o644))

	for _, bad := range []string{"../escape", "a/b", "..", "tpl-ok/../../x"} {
		_, err := ConvertPackage(context.Background(), "xfs", "tpl-src", "cubestor", bad)
		require.Error(t, err, "target_id=%q must be rejected", bad)
		_, err = ConvertPackage(context.Background(), "xfs", bad, "cubestor", "tpl-dst")
		require.Error(t, err, "source_id=%q must be rejected", bad)
	}
	require.FileExists(t, sentinel)
}

func TestConvertPackageUsesTemplateAndSnapshotVolumeTypes(t *testing.T) {
	ops, _ := newConvertTestEnv(t)

	tplSrc := "tpl-type-src000000000001"
	tplDst := "tpl-type-dst000000000001"
	seedConvertSource(t, tplSrc, false)
	_, err := ConvertPackage(context.Background(), "xfs", tplSrc, "cubestor", tplDst)
	require.NoError(t, err)
	require.Equal(t, CubestorVolumeTypeTemplate, ops.createdTypes[cowTemplateRootfsName(tplDst)])

	snapSrc := "snap-type-src00000000001"
	snapDst := "snap-type-dst00000000001"
	srcHome := SnapshotHome(cow.BackendXFS, SnapshotKindNormal, snapSrc)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendXFS, srcHome))
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendXFS, &SnapshotCatalogEntry{
		SnapshotID:   snapSrc,
		InstanceType: "cubebox",
		SnapshotPath: srcHome,
		MetaDir:      filepath.Join(srcHome, SnapshotMetadataDir),
		RootfsVol:    "snap-rootfs",
		RootfsKind:   cowKindSnapshot,
		Kind:         CatalogKindRuntimeSnapshot,
		Backend:      cow.BackendXFS,
	}))
	_, err = ConvertPackage(context.Background(), "xfs", snapSrc, "cubestor", snapDst)
	require.NoError(t, err)
	require.Equal(t, CubestorVolumeTypeSnapshot, ops.createdTypes[cowTemplateRootfsName(snapDst)])
}

func TestHybridStoreImportVolumeInvokesCubestorCLI(t *testing.T) {
	var gotArgs []string
	store := &HybridStore{
		cubestorCLIPath: "cubestorcli",
		sharedDir:       "/shared",
		localDir:        "/local",
		verifyCRC:       true,
		run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			gotArgs = append([]string(nil), args...)
			return nil, nil
		},
	}

	err := store.ImportVolume(context.Background(), "/xfs/volumes/src/src", "tpl-dst-rootfs", CubestorVolumeTypeTemplate)
	require.NoError(t, err)
	require.Equal(t, []string{
		"--quiet", "--error-format=json", "import",
		"--file", "/xfs/volumes/src/src",
		"--name", "tpl-dst-rootfs",
		"--type", CubestorVolumeTypeTemplate,
		"--verify",
		"--dir", "/shared",
		"--local-dir", "/local",
	}, gotArgs)

	store.run = func(context.Context, string, ...string) ([]byte, error) {
		return cubestorTestJSONError(cubestorErrVolumeAlreadyExists, "import", "/shared/tpl-dst-rootfs already exists"), errors.New("exit status 1")
	}
	err = store.ImportVolume(context.Background(), "/xfs/volumes/src/src", "tpl-dst-rootfs", CubestorVolumeTypeTemplate)
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.True(t, isCubestorImportConflictError(err))

	store.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("cubestorcli: already exists"), errors.New("exit status 1")
	}
	err = store.ImportVolume(context.Background(), "/xfs/volumes/src/src", "tpl-dst-rootfs", CubestorVolumeTypeTemplate)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrCowObjectAlreadyExists)
}

func TestConvertPackagePreservesConflictingVolume(t *testing.T) {
	for _, name := range []string{cowTemplateRootfsName("tpl-dst"), cowTemplateMemoryName("tpl-dst")} {
		t.Run(name, func(t *testing.T) {
			ops, _ := newConvertTestEnv(t)
			seedConvertSource(t, "tpl-src", true)
			path := filepath.Join(ops.dir, name)
			require.NoError(t, os.WriteFile(path, []byte("existing"), 0o600))
			ops.importErr = map[string]error{name: ErrCowObjectAlreadyExists}
			_, err := ConvertPackage(context.Background(), "xfs", "tpl-src", "cubestor", "tpl-dst")
			require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
			require.NotContains(t, ops.deleted, name)
			require.FileExists(t, path)
		})
	}
}

func TestConvertPackagePreservesConflictingVolumeWhenCanceled(t *testing.T) {
	rootfsName := cowTemplateRootfsName("tpl-dst")
	memoryName := cowTemplateMemoryName("tpl-dst")
	for _, name := range []string{rootfsName, memoryName} {
		t.Run(name, func(t *testing.T) {
			ops, _ := newConvertTestEnv(t)
			seedConvertSource(t, "tpl-src", true)
			path := filepath.Join(ops.dir, name)
			require.NoError(t, os.WriteFile(path, []byte("existing"), 0o600))

			ctx, cancel := context.WithCancel(context.Background())
			ops.onImport = func(_ context.Context, _, dstName, _ string) error {
				if dstName == name {
					cancel()
					return fmt.Errorf("%w: name=%s kind=%s", ErrCowObjectAlreadyExists, dstName, cowKindVolume)
				}
				return nil
			}

			_, err := ConvertPackage(ctx, "xfs", "tpl-src", "cubestor", "tpl-dst")
			require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
			require.NotContains(t, ops.deleted, name)
			require.FileExists(t, path)
			if name == memoryName {
				require.Contains(t, ops.deleted, rootfsName, "rootfs created by this attempt must still roll back")
			}
		})
	}
}

func TestConvertPackageRetriesFailedCleanup(t *testing.T) {
	ops, _ := newConvertTestEnv(t)
	seedConvertSource(t, "tpl-src", true)
	const target = "tpl-dst"
	stage := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, target) + ".converting"
	require.NoError(t, os.MkdirAll(stage, 0755))
	name := cowTemplateRootfsName(target)
	path := filepath.Join(ops.dir, name)
	require.NoError(t, os.WriteFile(path, []byte("partial"), 0600))
	ops.deleteErr = map[string]error{name: errors.New("temporary outage")}
	_, err := ConvertPackage(context.Background(), "xfs", "tpl-src", "cubestor", target)
	require.ErrorContains(t, err, "temporary outage")
	require.DirExists(t, stage)
	ops.deleteErr = nil
	ops.onImport = func(_ context.Context, _, dst, _ string) error {
		require.NoFileExists(t, filepath.Join(ops.dir, dst))
		return nil
	}
	_, err = ConvertPackage(context.Background(), "xfs", "tpl-src", "cubestor", target)
	require.NoError(t, err)
	require.NoDirExists(t, stage)
}
