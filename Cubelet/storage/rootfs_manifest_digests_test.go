// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// rootfs_manifest_digests round-trips through WriteSnapshotCatalogFor /
// ReadSnapshotCatalogAt, and an absent map stays absent (omitempty) rather
// than round-tripping as an empty, non-nil map.
func TestSnapshotCatalogRootfsManifestDigestsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	digests := map[string]string{
		"erofs-1": "sha256:" + repeatCatalogDigest("a"),
		"erofs-2": "sha256:" + repeatCatalogDigest("b"),
	}
	entry := &SnapshotCatalogEntry{
		SnapshotID:            "snap-1",
		SnapshotPath:          dir,
		MetaDir:               dir,
		RootfsManifestDigests: digests,
	}
	require.NoError(t, WriteSnapshotCatalogFor("xfs", entry))

	got, err := ReadSnapshotCatalogAt(dir)
	require.NoError(t, err)
	require.Equal(t, digests, got.RootfsManifestDigests)
}

func TestSnapshotCatalogWithoutRootfsManifestDigestsRoundTripsEmpty(t *testing.T) {
	dir := t.TempDir()
	entry := &SnapshotCatalogEntry{SnapshotID: "snap-1", SnapshotPath: dir, MetaDir: dir}
	require.NoError(t, WriteSnapshotCatalogFor("xfs", entry))

	got, err := ReadSnapshotCatalogAt(dir)
	require.NoError(t, err)
	require.Empty(t, got.RootfsManifestDigests)
}

// cloneCatalogEntry deep-copies RootfsManifestDigests: mutating the clone's
// map must not affect the original.
func TestCloneCatalogEntryDeepCopiesRootfsManifestDigests(t *testing.T) {
	original := &SnapshotCatalogEntry{
		SnapshotID:            "snap-1",
		RootfsManifestDigests: map[string]string{"erofs-1": "sha256:" + repeatCatalogDigest("a")},
	}
	clone := cloneCatalogEntry(original)
	require.NotNil(t, clone)
	require.Equal(t, original.RootfsManifestDigests, clone.RootfsManifestDigests)

	clone.RootfsManifestDigests["erofs-1"] = "sha256:" + repeatCatalogDigest("c")
	clone.RootfsManifestDigests["erofs-2"] = "sha256:" + repeatCatalogDigest("d")
	require.Equal(t, "sha256:"+repeatCatalogDigest("a"), original.RootfsManifestDigests["erofs-1"],
		"mutating the clone's map must not change the original")
	require.NotContains(t, original.RootfsManifestDigests, "erofs-2")
}

func TestCloneCatalogEntryNilMapStaysNil(t *testing.T) {
	clone := cloneCatalogEntry(&SnapshotCatalogEntry{SnapshotID: "snap-1"})
	require.Nil(t, clone.RootfsManifestDigests)
}

func repeatCatalogDigest(s string) string {
	out := make([]byte, 0, 64)
	for len(out) < 64 {
		out = append(out, s...)
	}
	return string(out[:64])
}
