// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
)

func testRootfsDigests() map[string]string {
	return map[string]string{"erofs-tpl-1": "sha256:" + strings.Repeat("a", 64)}
}

// sandboxWithImage builds a running sandbox whose only container maps
// imageID as its rootfs (ext4 storage media).
func sandboxWithImage(t *testing.T, id, imageID string) *cubeboxstore.CubeBox {
	t.Helper()
	sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{})
	sb.FirstContainer().Config = ext4Container(imageID)
	return sb
}

// captureOrFail captures sb's rootfs and fails the test if capture itself
// errors; the catalog builder tests want a successful capture as their
// input, with capture failures tested separately.
func captureOrFail(t *testing.T, sb *cubeboxstore.CubeBox) sandboxRootfs {
	t.Helper()
	rootfs, err := captureSandboxRootfs(sb)
	require.NoError(t, err)
	return rootfs
}

// --- captureSandboxRootfs / sandboxRootfs ---

func TestCaptureSandboxRootfsErofsWithDigest(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + strings.Repeat("a", 64)
	withErofsRecord(t, "cubebox", "erofs-1", digest)
	sb := sandboxWithImage(t, "sb-capture-erofs", "erofs-1")

	rootfs, err := captureSandboxRootfs(sb)
	require.NoError(t, err)
	digests, err := rootfs.catalogDigests()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, digests)
}

func TestCaptureSandboxRootfsErofsWithoutDigestIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-1", "") // recorded erofs, no digest.
	sb := sandboxWithImage(t, "sb-capture-nodigest", "erofs-1")

	_, err := captureSandboxRootfs(sb)
	require.Error(t, err)
}

func TestCaptureSandboxRootfsAnnotatedErofsNoImageFoundIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	sb := newCubeboxWithStatusForTest("sb-capture-annotated", cubeboxstore.Status{})
	sb.Annotations = map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}

	_, err := captureSandboxRootfs(sb)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sb-capture-annotated")
}

func TestSandboxRootfsCatalogDigestsUncapturedIsError(t *testing.T) {
	var rootfs sandboxRootfs // zero value: never captured.
	_, err := rootfs.catalogDigests()
	require.Error(t, err)
}

func TestSandboxRootfsNeedsCatalog(t *testing.T) {
	var zero sandboxRootfs
	require.True(t, zero.needsCatalog(), "an uncaptured rootfs must be treated as needing a catalog")

	ext4, err := captureSandboxRootfs(sandboxWithImage(t, "sb-needscatalog-ext4", "plain-ext4-no-record"))
	require.NoError(t, err)
	require.False(t, ext4.needsCatalog())

	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-needscatalog", "sha256:"+strings.Repeat("a", 64))
	erofs, err := captureSandboxRootfs(sandboxWithImage(t, "sb-needscatalog-erofs", "erofs-needscatalog"))
	require.NoError(t, err)
	require.True(t, erofs.needsCatalog())
}

// --- buildPauseSnapshotCatalogEntry ---

func TestBuildPauseSnapshotCatalogEntryCarriesRootfsDigests(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + strings.Repeat("a", 64)
	withErofsRecord(t, "cubebox", "erofs-1", digest)
	sb := sandboxWithImage(t, "sb-pause-digest", "erofs-1")
	rootfs := captureOrFail(t, sb)

	entry, err := buildPauseSnapshotCatalogEntry(sb, "jfs", "snap-pause-digest0000000000001", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "p-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "p-mem", Kind: storage.CowKindSnapshot},
		rootfs,
	)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, entry.RootfsManifestDigests)
}

func TestBuildPauseSnapshotCatalogEntryUncapturedRootfsIsError(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	sb := sandboxWithImage(t, "sb-pause-uncaptured", "erofs-1")

	entry, err := buildPauseSnapshotCatalogEntry(sb, "jfs", "snap-pause-uncaptured00000001", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "p-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "p-mem", Kind: storage.CowKindSnapshot},
		sandboxRootfs{}, // never captured.
	)
	require.Error(t, err)
	require.Nil(t, entry)
}

func TestBuildPauseSnapshotCatalogEntryExt4OnlyYieldsNoDigests(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	sb := sandboxWithImage(t, "sb-pause-ext4", "plain-ext4")
	rootfs := captureOrFail(t, sb)

	entry, err := buildPauseSnapshotCatalogEntry(sb, "jfs", "snap-pause-ext40000000000001", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "p-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "p-mem", Kind: storage.CowKindSnapshot},
		rootfs,
	)
	require.NoError(t, err)
	require.Empty(t, entry.RootfsManifestDigests)
}

// --- buildTemplateSnapshotCatalogEntry ---

func TestBuildTemplateSnapshotCatalogEntryCarriesRootfsDigests(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + strings.Repeat("a", 64)
	withErofsRecord(t, "cubebox", "erofs-1", digest)
	cb := sandboxWithImage(t, "sb-tpl-digest", "erofs-1")
	rootfs := captureOrFail(t, cb)

	entry, err := buildTemplateSnapshotCatalogEntry("tpl-1", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "tpl-rootfs", Kind: storage.CowKindSnapshot, SizeBytes: 4096},
		&storage.CowSnapshotObject{Name: "tpl-mem", Kind: storage.CowKindSnapshot},
		map[string]string{"cube-agent": "v0.8.0"},
		"envd-hash-1",
		rootfs,
	)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, entry.RootfsManifestDigests)
	require.Equal(t, "tpl-1", entry.SnapshotID)
	require.Equal(t, storage.CatalogKindTemplate, entry.Kind)
	require.Equal(t, "envd-hash-1", entry.EnvdInitHash)
	require.Equal(t, storage.TemplateBuildRootfsName("tpl-1"), entry.BuildRootfsVol)
}

func TestBuildTemplateSnapshotCatalogEntryUncapturedRootfsIsError(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))

	entry, err := buildTemplateSnapshotCatalogEntry("tpl-uncaptured", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "tpl-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "tpl-mem", Kind: storage.CowKindSnapshot},
		nil, "",
		sandboxRootfs{}, // never captured.
	)
	require.Error(t, err)
	require.Nil(t, entry)
}

func TestBuildTemplateSnapshotCatalogEntryExt4OnlyYieldsNoDigests(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	cb := sandboxWithImage(t, "sb-tpl-ext4", "plain-ext4")
	rootfs := captureOrFail(t, cb)

	entry, err := buildTemplateSnapshotCatalogEntry("tpl-ext4", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "tpl-rootfs", Kind: storage.CowKindSnapshot},
		&storage.CowSnapshotObject{Name: "tpl-mem", Kind: storage.CowKindSnapshot},
		nil, "",
		rootfs,
	)
	require.NoError(t, err)
	require.Empty(t, entry.RootfsManifestDigests)
}

// --- buildRuntimeSnapshotCatalogEntry ---

func TestBuildRuntimeSnapshotCatalogEntryCarriesRootfsDigests(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + strings.Repeat("a", 64)
	withErofsRecord(t, "cubebox", "erofs-1", digest)
	sb := sandboxWithImage(t, "sb-runtime-digest", "erofs-1")
	rootfs := captureOrFail(t, sb)

	t.Run("with memory", func(t *testing.T) {
		payload := snapshotPayload{
			rootfs: &storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot},
			memory: &storage.CowSnapshotObject{Name: "rt-mem", Kind: storage.CowKindSnapshot},
		}
		entry, err := buildRuntimeSnapshotCatalogEntry(sb, "xfs", "snap-1", "2C2000M",
			snapshotWorkLayout{Home: home, MetaDir: metaDir},
			&storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot, SizeBytes: 8192},
			payload, rootfs,
		)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"erofs-1": digest}, entry.RootfsManifestDigests)
		require.Equal(t, storage.CatalogKindRuntimeSnapshot, entry.Kind)
		require.Equal(t, "rt-mem", entry.MemoryVol)
		require.Equal(t, storage.CowKindSnapshot, entry.MemoryKind)
	})

	t.Run("without memory", func(t *testing.T) {
		payload := snapshotPayload{rootfs: &storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot}}
		entry, err := buildRuntimeSnapshotCatalogEntry(sb, "xfs", "snap-2", "2C2000M",
			snapshotWorkLayout{Home: home, MetaDir: metaDir},
			&storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot, SizeBytes: 8192},
			payload, rootfs,
		)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"erofs-1": digest}, entry.RootfsManifestDigests,
			"a filesystem-only snapshot still carries its rootfs digests")
		require.Empty(t, entry.MemoryVol)
		require.Empty(t, entry.MemoryKind)
	})
}

func TestBuildRuntimeSnapshotCatalogEntryUncapturedRootfsIsError(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	sb := sandboxWithImage(t, "sb-runtime-uncaptured", "erofs-1")
	payload := snapshotPayload{rootfs: &storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot}}

	entry, err := buildRuntimeSnapshotCatalogEntry(sb, "xfs", "snap-uncaptured", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot},
		payload, sandboxRootfs{}, // never captured.
	)
	require.Error(t, err)
	require.Nil(t, entry)
}

func TestBuildRuntimeSnapshotCatalogEntryExt4OnlyYieldsNoDigests(t *testing.T) {
	home := t.TempDir()
	metaDir := filepath.Join(home, "metadata")
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	sb := sandboxWithImage(t, "sb-runtime-ext4", "plain-ext4")
	rootfs := captureOrFail(t, sb)
	payload := snapshotPayload{rootfs: &storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot}}

	entry, err := buildRuntimeSnapshotCatalogEntry(sb, "xfs", "snap-ext4", "2C2000M",
		snapshotWorkLayout{Home: home, MetaDir: metaDir},
		&storage.CowSnapshotObject{Name: "rt-rootfs", Kind: storage.CowKindSnapshot},
		payload, rootfs,
	)
	require.NoError(t, err)
	require.Empty(t, entry.RootfsManifestDigests)
}

// --- regression: the silent-empty-digests cluster bug ---
//
// The cluster incident: AppSnapshot destroys its temporary sandbox before
// writing the template catalog; destroying empties the very CubeBox the
// builder used to read digests from again, so it silently found no images
// and wrote a catalog with no rootfs_manifest_digests. The fix captures the
// rootfs once, before anything is destroyed, and the builders refuse an
// uncaptured (zero-value) rootfs instead of reading the (possibly emptied)
// sandbox themselves.
//
// These two capture cases are what used to go silent before capture even
// existed: an EROFS superblock with no format record (never checked at all),
// and a sandbox CubeMaster marked as EROFS whose image could not be found by
// any path.
func TestBuildTemplateSnapshotCatalogEntryMagicWithoutRecordFailsNotSilently(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	path := pmem.GetRawImageFilePath("cubebox", "erofs-magic-only")
	writeImageAt(t, path, erofsMagicBytes()) // superblock magic, no format record.
	cb := sandboxWithImage(t, "sb-tpl-magic-only", "erofs-magic-only")

	_, err := captureSandboxRootfs(cb)
	require.Error(t, err, "an EROFS superblock with no format record must not be treated as ext4 and silently skipped")
}

func TestBuildTemplateSnapshotCatalogEntryAnnotatedErofsNoImageFoundFailsNotSilently(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	cb := newCubeboxWithStatusForTest("sb-tpl-annotated-no-image", cubeboxstore.Status{})
	cb.Annotations = map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}
	// Deliberately no container maps any image at all.

	_, err := captureSandboxRootfs(cb)
	require.Error(t, err, "a sandbox CubeMaster marked as EROFS must fail capture rather than publish a catalog with no digests")
}

// --- round trip through WriteSnapshotCatalogFor / ReadSnapshotCatalogAt ---

func TestSnapshotCatalogEntriesRoundTripRootfsManifestDigests(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + strings.Repeat("a", 64)
	withErofsRecord(t, "cubebox", "erofs-1", digest)
	wantDigests := map[string]string{"erofs-1": digest}

	t.Run("pause", func(t *testing.T) {
		home := t.TempDir()
		sb := sandboxWithImage(t, "sb-pause-rt", "erofs-1")
		rootfs := captureOrFail(t, sb)
		entry, err := buildPauseSnapshotCatalogEntry(sb, "xfs", "snap-pause-1", "2C2000M",
			snapshotWorkLayout{Home: home, MetaDir: home},
			&storage.CowSnapshotObject{Name: "p-rootfs", Kind: storage.CowKindSnapshot},
			&storage.CowSnapshotObject{Name: "p-mem", Kind: storage.CowKindSnapshot},
			rootfs,
		)
		require.NoError(t, err)
		require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
		got, err := storage.ReadSnapshotCatalogAt(home)
		require.NoError(t, err)
		require.Equal(t, wantDigests, got.RootfsManifestDigests)
	})

	t.Run("template", func(t *testing.T) {
		home := t.TempDir()
		cb := sandboxWithImage(t, "sb-tpl-rt", "erofs-1")
		rootfs := captureOrFail(t, cb)
		entry, err := buildTemplateSnapshotCatalogEntry("tpl-rt-1", "2C2000M",
			snapshotWorkLayout{Home: home, MetaDir: home},
			&storage.CowSnapshotObject{Name: "t-rootfs", Kind: storage.CowKindSnapshot},
			&storage.CowSnapshotObject{Name: "t-mem", Kind: storage.CowKindSnapshot},
			nil, "", rootfs,
		)
		require.NoError(t, err)
		require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
		got, err := storage.ReadSnapshotCatalogAt(home)
		require.NoError(t, err)
		require.Equal(t, wantDigests, got.RootfsManifestDigests)
	})

	t.Run("runtime", func(t *testing.T) {
		home := t.TempDir()
		sb := sandboxWithImage(t, "sb-runtime-rt", "erofs-1")
		rootfs := captureOrFail(t, sb)
		payload := snapshotPayload{rootfs: &storage.CowSnapshotObject{Name: "r-rootfs", Kind: storage.CowKindSnapshot}}
		entry, err := buildRuntimeSnapshotCatalogEntry(sb, "xfs", "snap-runtime-1", "2C2000M",
			snapshotWorkLayout{Home: home, MetaDir: home},
			&storage.CowSnapshotObject{Name: "r-rootfs", Kind: storage.CowKindSnapshot},
			payload, rootfs,
		)
		require.NoError(t, err)
		require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
		got, err := storage.ReadSnapshotCatalogAt(home)
		require.NoError(t, err)
		require.Equal(t, wantDigests, got.RootfsManifestDigests)
	})
}
