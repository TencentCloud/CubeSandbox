// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func setupCubestorMetadataTest(t *testing.T) {
	t.Helper()
	old := localStorage
	localStorage = &local{config: &Config{DataPath: t.TempDir()}}
	oldRoots := snapshotCatalogRootsSnapshot(cow.BackendCubestor)
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, catalogKindRoots(cow.BackendCubestor)...)
	t.Cleanup(func() { localStorage = old; SetSnapshotCatalogRootsFor(cow.BackendCubestor, oldRoots...) })
}

func TestCubestorMetadataPublicationAndFallback(t *testing.T) {
	setupCubestorMetadataTest(t)
	ctx := context.Background()
	id := "snap-metadata-test"
	home := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, id)
	require.True(t, isStrictSubpathOf(home, CubestorLocalStorageRoot()))
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, home))
	meta := filepath.Join(home, SnapshotMetadataDir)
	require.NoError(t, os.WriteFile(filepath.Join(meta, "metadata.json"), []byte("state"), 0644))
	require.NoError(t, EnsureShimSpecDirLink(home, "2C2000M"))
	entry := &SnapshotCatalogEntry{SnapshotID: id, SnapshotPath: home, RootfsVol: "rootfs", Kind: CatalogKindRuntimeSnapshot}
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendCubestor, entry))
	require.Equal(t, 1, entry.CubestorMetadataVersion)
	ready, err := cubestorMetadataPublished(ctx, id)
	require.NoError(t, err)
	require.False(t, ready)
	// Cancellation cannot make a partial shared package discoverable.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, publishCubestorMetadata(canceled, id), context.Canceled)
	require.NoFileExists(t, filepath.Join(cubestorRemoteHome(entry), SnapshotMetadataDir, snapshotCatalogFileName))
	require.NoError(t, publishCubestorMetadata(ctx, id))
	require.NoError(t, publishCubestorMetadata(ctx, id)) // retry is idempotent
	ready, err = cubestorMetadataPublished(ctx, id)
	require.NoError(t, err)
	require.True(t, ready)
	found, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	require.NoError(t, err)
	require.Equal(t, home, found.SnapshotPath)
	// Shared catalog is usable by older nodes which do not rebase paths.
	body, err := os.ReadFile(filepath.Join(cubestorRemoteHome(entry), SnapshotMetadataDir, snapshotCatalogFileName))
	require.NoError(t, err)
	var remote SnapshotCatalogEntry
	require.NoError(t, json.Unmarshal(body, &remote))
	require.Equal(t, cubestorRemoteHome(entry), remote.SnapshotPath)
	// Evict only the local metadata cache: a cached catalog must not mask fallback.
	require.NoError(t, os.RemoveAll(home))
	found, err = GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	require.NoError(t, err)
	require.Equal(t, remote.SnapshotPath, found.SnapshotPath)
	got, err := os.ReadFile(filepath.Join(found.SnapshotPath, "2C2000M", "metadata.json"))
	require.NoError(t, err)
	require.Equal(t, "state", string(got))
	// A restart cannot report remote ready if the metadata marker is missing.
	require.NoError(t, os.Remove(filepath.Join(remote.SnapshotPath, cubestorMetadataMarker)))
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)
	_, err = GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	require.ErrorIs(t, err, ErrSnapshotCatalogNotFound)
	require.NoError(t, RemoveCubestorSnapshotMetadata(id))
	require.NoDirExists(t, remote.SnapshotPath)
}

func TestCubestorLookupUsesLiveRootsWhenRegisteredRootsMiss(t *testing.T) {
	setupCubestorMetadataTest(t)
	ctx := context.Background()
	id := "snap-stale-roots"
	home := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, id)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, home))
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendCubestor, &SnapshotCatalogEntry{
		SnapshotID: id, SnapshotPath: home, RootfsVol: "rootfs", Kind: CatalogKindRuntimeSnapshot,
	}))
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, t.TempDir())

	found, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	require.NoError(t, err)
	require.Equal(t, id, found.SnapshotID)
	require.Equal(t, home, found.SnapshotPath)
}

func TestCatalogStatErrorIsNotAMiss(t *testing.T) {
	root := t.TempDir()
	id := "snap-stat-error"
	// A file where the snapshot directory should be makes the catalog path
	// fail with ENOTDIR, which filepath.Glob would swallow as "not found".
	require.NoError(t, os.WriteFile(filepath.Join(root, id), []byte("x"), 0o644))
	old := snapshotCatalogRootsSnapshot(cow.BackendCubestor)
	SetSnapshotCatalogRootsFor(cow.BackendCubestor, root)
	t.Cleanup(func() { SetSnapshotCatalogRootsFor(cow.BackendCubestor, old...) })
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)

	_, err := GetLocalSnapshotFor(context.Background(), cow.BackendCubestor, id)
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrSnapshotCatalogNotFound))
}

func TestCubestorLegacyMetadataAndStaging(t *testing.T) {
	setupCubestorMetadataTest(t)
	ctx := context.Background()
	id := "snap-legacy"
	home := filepath.Join(CubestorSharedRoot(), SnapshotKindNormal, id)
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendCubestor, &SnapshotCatalogEntry{SnapshotID: id, SnapshotPath: home, RootfsVol: "rootfs"}))
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)
	entry, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	require.NoError(t, err)
	require.Equal(t, home, entry.SnapshotPath)
	ready, err := cubestorMetadataPublished(ctx, id)
	require.NoError(t, err)
	require.True(t, ready)
	require.NoError(t, publishCubestorMetadata(ctx, id))
	// Discovery ignores unfinished local/staging catalogs, including legacy ones.
	require.NoError(t, os.Rename(home, home+".tmp"))
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)
	entries, err := ListLocalSnapshotsFor(ctx, cow.BackendCubestor)
	require.NoError(t, err)
	require.Empty(t, entries)
	_, err = GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	require.True(t, errors.Is(err, ErrSnapshotCatalogNotFound))
}

func TestRemoveCubestorLocalPauseMetadataPreservesSharedAndNormal(t *testing.T) {
	setupCubestorMetadataTest(t)
	ctx := context.Background()

	pauseID := "snap-pause-local-gc"
	localPauseHome := SnapshotHome(cow.BackendCubestor, SnapshotKindPause, pauseID)
	require.True(t, isStrictSubpathOf(localPauseHome, CubestorLocalStorageRoot()))
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, localPauseHome))
	require.NoError(t, os.WriteFile(filepath.Join(localPauseHome, SnapshotMetadataDir, "metadata.json"), []byte("pause-state"), 0644))
	pauseEntry := &SnapshotCatalogEntry{
		SnapshotID:   pauseID,
		SnapshotPath: localPauseHome,
		RootfsVol:    "tpl-" + pauseID + "-rootfs",
		MemoryVol:    "tpl-" + pauseID + "-memory",
		Kind:         CatalogKindPauseSnapshot,
	}
	require.NoError(t, WriteSnapshotCatalogFor(cow.BackendCubestor, pauseEntry))
	require.NoError(t, publishCubestorMetadata(ctx, pauseID))
	remotePauseHome := cubestorRemoteHome(pauseEntry)
	require.DirExists(t, remotePauseHome)

	normalID := "snap-normal-keep"
	localNormalHome := SnapshotHome(cow.BackendCubestor, SnapshotKindNormal, normalID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, localNormalHome))

	tplID := "tpl-shared-keep"
	sharedTplHome := SnapshotHome(cow.BackendCubestor, SnapshotKindPause, tplID)
	require.NoError(t, EnsureSnapshotPackage(cow.BackendCubestor, sharedTplHome))

	require.NoError(t, RemoveCubestorLocalPauseMetadata(ctx, pauseID))
	require.NoDirExists(t, localPauseHome)
	require.DirExists(t, remotePauseHome)

	// In-memory catalog cache must be cleared so subsequent lookup falls back to shared.
	found, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, pauseID)
	require.NoError(t, err)
	require.Equal(t, remotePauseHome, found.SnapshotPath)

	// Idempotent when local dir is already gone.
	require.NoError(t, RemoveCubestorLocalPauseMetadata(ctx, pauseID))
	require.DirExists(t, remotePauseHome)

	// Never touches normal snapshots or shared tpl-* directories.
	require.NoError(t, RemoveCubestorLocalPauseMetadata(ctx, normalID))
	require.DirExists(t, localNormalHome)
	require.NoError(t, RemoveCubestorLocalPauseMetadata(ctx, tplID))
	require.DirExists(t, sharedTplHome)

	require.Error(t, RemoveCubestorLocalPauseMetadata(ctx, "../escape"))
}
