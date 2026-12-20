// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// Not parallel: SetSnapshotCatalogRootsFor is process-global, so two of
// these running at once read each other's roots (or a Cleanup that already
// cleared them).
func TestSnapshotCatalogNamespacesAreIsolated(t *testing.T) {
	xfsRoot := t.TempDir()
	cubestorRoot := t.TempDir()
	SetSnapshotCatalogRootsFor(cow.BackendXFS, xfsRoot)
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, cubestorRoot)
	t.Cleanup(func() {
		SetSnapshotCatalogRootsFor(cow.BackendXFS)
		SetSnapshotCatalogRootsFor(cow.BackendCubestor)
	})

	xfsEntry := &SnapshotCatalogEntry{
		SnapshotID:   "snap-xfs",
		SnapshotPath: filepath.Join(xfsRoot, "snap-xfs"),
		RootfsVol:    "xfs-rootfs",
		MemoryVol:    "xfs-mem",
	}
	cubestorEntry := &SnapshotCatalogEntry{
		SnapshotID:   "snap-cubestor",
		SnapshotPath: filepath.Join(cubestorRoot, "snap-cubestor"),
		RootfsVol:    "cubestor-rootfs",
		MemoryVol:    "cubestor-mem",
	}
	if err := WriteSnapshotCatalogFor(cow.BackendXFS, xfsEntry); err != nil {
		t.Fatal(err)
	}
	if err := WriteSnapshotCatalogFor(cow.BackendCubestor, cubestorEntry); err != nil {
		t.Fatal(err)
	}

	if _, err := GetLocalSnapshotFor(context.Background(), cow.BackendXFS, "snap-cubestor"); err == nil {
		t.Fatal("xfs namespace must not see cubestor catalog")
	}
	if _, err := GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, "snap-xfs"); err == nil {
		t.Fatal("cubestor namespace must not see xfs catalog")
	}
	got, err := GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, "snap-cubestor")
	if err != nil {
		t.Fatal(err)
	}
	if got.RootfsVol != "cubestor-rootfs" {
		t.Fatalf("cubestor catalog rootfs=%q", got.RootfsVol)
	}
	if got.Backend != cow.BackendCubestor {
		t.Fatalf("cubestor catalog backend=%q, want cubestor", got.Backend)
	}
}

func TestCubestorCatalogLivesUnderMetadata(t *testing.T) {
	cubestorRoot := t.TempDir()
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, cubestorRoot)
	t.Cleanup(func() {
		SetSnapshotCatalogRootsFor(cow.BackendCubestor)
	})

	home := filepath.Join(cubestorRoot, "snap-cubestor")
	if err := WriteSnapshotCatalogFor(cow.BackendCubestor, &SnapshotCatalogEntry{
		SnapshotID:   "snap-cubestor",
		SnapshotPath: home,
		RootfsVol:    "cubestor-rootfs",
		MemoryVol:    "cubestor-mem",
	}); err != nil {
		t.Fatal(err)
	}
	catalogPath := filepath.Join(home, SnapshotMetadataDir, snapshotCatalogFileName)
	if _, err := os.Stat(catalogPath); err != nil {
		t.Fatalf("expected catalog at %s: %v", catalogPath, err)
	}
	if _, err := os.Stat(filepath.Join(home, snapshotCatalogFileName)); err == nil {
		t.Fatal("cubestor catalog must not sit at snapshot home root")
	}

	SetSnapshotCatalogRootsFor(cow.BackendCubestor, cubestorRoot)
	got, err := GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, "snap-cubestor")
	if err != nil {
		t.Fatal(err)
	}
	if got.SnapshotPath != home {
		t.Fatalf("snapshot_path=%q want %q", got.SnapshotPath, home)
	}
	if got.MetaDir != filepath.Join(home, SnapshotMetadataDir) {
		t.Fatalf("meta_dir=%q", got.MetaDir)
	}
}

func TestXFSCatalogLivesUnderMetadata(t *testing.T) {
	xfsRoot := t.TempDir()
	SetSnapshotCatalogRootsFor(cow.BackendXFS, xfsRoot)
	t.Cleanup(func() {
		SetSnapshotCatalogRootsFor(cow.BackendXFS)
	})

	home := filepath.Join(xfsRoot, "snap-xfs")
	if err := WriteSnapshotCatalogFor(cow.BackendXFS, &SnapshotCatalogEntry{
		SnapshotID:   "snap-xfs",
		SnapshotPath: home,
		RootfsVol:    "xfs-rootfs",
		MemoryVol:    "xfs-mem",
	}); err != nil {
		t.Fatal(err)
	}
	catalogPath := filepath.Join(home, SnapshotMetadataDir, snapshotCatalogFileName)
	if _, err := os.Stat(catalogPath); err != nil {
		t.Fatalf("expected catalog at %s: %v", catalogPath, err)
	}
	if _, err := os.Stat(filepath.Join(home, snapshotCatalogFileName)); err == nil {
		t.Fatal("xfs catalog must not sit at snapshot home root")
	}
}
