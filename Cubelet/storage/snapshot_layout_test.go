// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

func TestCubeletStorageWorkPathStripsPluginDir(t *testing.T) {
	t.Parallel()
	pluginDir := fmt.Sprintf("%v.%v", constants.InternalPlugin, constants.StorageID)
	got := stripStoragePluginDataDir("/data/cubelet/storage/" + pluginDir)
	if got != "/data/cubelet/storage" {
		t.Fatalf("got %q", got)
	}
	if got := stripStoragePluginDataDir("/data/cubelet/storage"); got != "/data/cubelet/storage" {
		t.Fatalf("plain data_path=%q", got)
	}
}

func TestSnapshotKindRoots(t *testing.T) {
	t.Parallel()
	work := CubeletStorageWorkPath()
	if SnapshotKindRoot("xfs", SnapshotKindNormal) != filepath.Join(work, "xfs", SnapshotKindNormal) {
		t.Fatalf("xfs snapshots=%q", SnapshotKindRoot("xfs", SnapshotKindNormal))
	}
	if XFSObjectsDir() != filepath.Join(work, "xfs", SnapshotObjectsDir) {
		t.Fatalf("xfs objects=%q", XFSObjectsDir())
	}
}

func TestEnsureXFSSnapshotPackageMetadataOnly(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "snap-1")
	if err := EnsureSnapshotPackage("xfs", home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, SnapshotMetadataDir)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != SnapshotMetadataDir {
		t.Fatalf("xfs package dirs=%v, want only %q", entries, SnapshotMetadataDir)
	}
}

func TestEnsureShimSpecDirLink(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "snap-1")
	if err := EnsureSnapshotPackage("xfs", home); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, SnapshotMetadataDir, "metadata.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureShimSpecDirLink(home, "2C2000M"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(home, "2C2000M", "metadata.json"))
	if err != nil {
		t.Fatalf("shim path: %v", err)
	}
	if string(got) != "{}" {
		t.Fatalf("metadata via link=%q", got)
	}
	if err := EnsureShimSpecDirLink(home, "2C2000M"); err != nil {
		t.Fatalf("idempotent: %v", err)
	}
}

func TestVerifyShimSpecDirLinkDoesNotMutateDirectory(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "snap-shared")
	if err := EnsureSnapshotPackage("xfs", home); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, SnapshotMetadataDir, "metadata.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyShimSpecDirLink(home, "2C2000M"); err == nil {
		t.Fatal("expected error when spec link is missing")
	}
	if _, err := os.Lstat(filepath.Join(home, "2C2000M")); !os.IsNotExist(err) {
		t.Fatalf("VerifyShimSpecDirLink must not create symlink, lstat err=%v", err)
	}
	if err := EnsureShimSpecDirLink(home, "2C2000M"); err != nil {
		t.Fatal(err)
	}
	if err := VerifyShimSpecDirLink(home, "2C2000M"); err != nil {
		t.Fatalf("VerifyShimSpecDirLink failed on valid symlink: %v", err)
	}
}

func TestIsSharedSnapshotPath(t *testing.T) {
	t.Parallel()
	cubestorShared := filepath.Join(CubestorSharedRoot(), SnapshotKindPause, "snap-1")
	if !IsSharedSnapshotPath(cubestorShared) {
		t.Fatalf("expected %q to be detected as shared", cubestorShared)
	}
	localPath := filepath.Join(t.TempDir(), "snapshots", "snap-1")
	if IsSharedSnapshotPath(localPath) {
		t.Fatalf("expected %q not to be detected as shared", localPath)
	}
}
