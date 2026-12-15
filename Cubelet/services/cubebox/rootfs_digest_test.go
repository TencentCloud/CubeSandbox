// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func ext4Container(imageID string) *cubebox.ContainerConfig {
	return &cubebox.ContainerConfig{
		Image: &cubeimages.ImageSpec{Image: imageID, StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()},
	}
}

func dockerContainer(imageID string) *cubebox.ContainerConfig {
	return &cubebox.ContainerConfig{
		Image: &cubeimages.ImageSpec{Image: imageID, StorageMedia: cubeimages.ImageStorageMediaType_docker.String()},
	}
}

func withErofsRecord(t *testing.T, instanceType, id, digest string) {
	t.Helper()
	path := pmem.GetRawImageFilePath(instanceType, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))
}

func TestRootfsManifestDigestsOnlyExt4MediaContainers(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-1", "sha256:"+repeatByte("a"))

	digests, err := rootfsManifestDigests("cubebox", []*cubebox.ContainerConfig{
		dockerContainer("docker-1"),
		ext4Container("erofs-1"),
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": "sha256:" + repeatByte("a")}, digests)
}

func TestRootfsManifestDigestsDedupsImageIDs(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-1", "sha256:"+repeatByte("a"))

	digests, err := rootfsManifestDigests("cubebox", []*cubebox.ContainerConfig{
		ext4Container("erofs-1"),
		ext4Container("erofs-1"),
	})
	require.NoError(t, err)
	require.Len(t, digests, 1)
}

func TestRootfsManifestDigestsSkipsUnsafeIDs(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)

	digests, err := rootfsManifestDigests("cubebox", []*cubebox.ContainerConfig{
		ext4Container("../escape"),
		ext4Container(""),
	})
	require.NoError(t, err)
	require.Empty(t, digests)
}

// An EROFS image without a recorded digest is an error: a snapshot taken on
// it could never be checked.
func TestRootfsManifestDigestsErofsWithoutDigestIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-1", "") // recorded erofs, no digest.

	_, err := rootfsManifestDigests("cubebox", []*cubebox.ContainerConfig{ext4Container("erofs-1")})
	require.Error(t, err)
}

// ext4 images (no record at all) are simply left out, not an error.
func TestRootfsManifestDigestsExt4ImagesAreOmitted(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)

	digests, err := rootfsManifestDigests("cubebox", []*cubebox.ContainerConfig{ext4Container("plain-ext4")})
	require.NoError(t, err)
	require.Empty(t, digests)
}

func TestSandboxRootfsManifestDigestsNilSandbox(t *testing.T) {
	digests, err := sandboxRootfsManifestDigests(nil)
	require.NoError(t, err)
	require.Nil(t, digests)
}

func repeatByte(s string) string {
	out := make([]byte, 0, 64)
	for len(out) < 64 {
		out = append(out, s...)
	}
	return string(out[:64])
}

// initTestPmemPathsForDigestTest mirrors ext4image's initTestPmemPaths,
// duplicated here because the pmem package-level paths are process-global
// and this package has no existing test helper for it.
func initTestPmemPathsForDigestTest(t *testing.T, baseDir string) {
	t.Helper()
	paths, err := pmem.ResolvePaths(baseDir, "", "")
	require.NoError(t, err)
	previous := pmem.CurrentPaths()
	pmem.InitPaths(paths)
	t.Cleanup(func() { pmem.InitPaths(previous) })
}

// erofsMagicBytes is a 4096 byte image carrying the EROFS superblock magic
// at offset 1024, the way a real composite image's superblock would, but
// with no format record next to it.
func erofsMagicBytes() []byte {
	b := make([]byte, 4096)
	binary.LittleEndian.PutUint32(b[1024:], 0xE0F5E1E2)
	return b
}

func ext4Bytes() []byte {
	b := make([]byte, 4096)
	for i := range b {
		b[i] = 0x42
	}
	return b
}

func writeImageAt(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

// sandboxWithContainer builds a running sandbox with one container, letting
// the test set CubeRootfsInfo.PmemFile and/or Config directly, the way
// prepareContainerFiles and makeContainerConfigToSave populate them.
func sandboxWithContainer(t *testing.T, id string, pmemFile string, cfg *cubebox.ContainerConfig) *cubeboxstore.CubeBox {
	t.Helper()
	sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{})
	c := sb.FirstContainer()
	c.Config = cfg
	if pmemFile != "" {
		c.CubeRootfsInfo = &virtiofs.CubeRootfsInfo{PmemFile: pmemFile}
	}
	return sb
}

// --- sandboxRootfsManifestDigests: image discovery ---

func TestSandboxRootfsManifestDigestsPmemFileOnly(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + repeatByte("a")
	path := pmem.GetRawImageFilePath("cubebox", "erofs-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))

	sb := sandboxWithContainer(t, "sb-pmemfile-only", path, nil) // no Config at all.
	digests, err := sandboxRootfsManifestDigests(sb)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, digests)
}

func TestSandboxRootfsManifestDigestsConfigOnly(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + repeatByte("a")
	path := pmem.GetRawImageFilePath("cubebox", "erofs-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))

	sb := sandboxWithContainer(t, "sb-config-only", "", ext4Container("erofs-1")) // no CubeRootfsInfo at all.
	digests, err := sandboxRootfsManifestDigests(sb)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, digests)
}

func TestSandboxRootfsManifestDigestsPmemFileAndConfigSamePathYieldOneEntry(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + repeatByte("a")
	path := pmem.GetRawImageFilePath("cubebox", "erofs-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))

	sb := sandboxWithContainer(t, "sb-both-paths", path, ext4Container("erofs-1"))
	digests, err := sandboxRootfsManifestDigests(sb)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, digests)
	require.Len(t, digests, 1)
}

func TestSandboxRootfsManifestDigestsRecordErofsWithoutDigestIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	path := pmem.GetRawImageFilePath("cubebox", "erofs-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs})) // no digest.

	sb := sandboxWithContainer(t, "sb-record-no-digest", path, nil)
	_, err := sandboxRootfsManifestDigests(sb)
	require.Error(t, err)
}

// The "never silent" rule: a superblock carrying the EROFS magic with no
// format record is still treated as EROFS and, having no digest, is an
// error -- not silently skipped as if it were ext4.
func TestSandboxRootfsManifestDigestsMagicWithoutRecordIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	path := pmem.GetRawImageFilePath("cubebox", "erofs-1")
	writeImageAt(t, path, erofsMagicBytes()) // no record at all.

	sb := sandboxWithContainer(t, "sb-magic-no-record", path, nil)
	_, err := sandboxRootfsManifestDigests(sb)
	require.Error(t, err)
	require.Contains(t, err.Error(), path)
}

func TestSandboxRootfsManifestDigestsExt4ImageNoRecordNoMagicIsNotAnError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	path := pmem.GetRawImageFilePath("cubebox", "ext4-1")
	writeImageAt(t, path, ext4Bytes())

	sb := sandboxWithContainer(t, "sb-ext4", path, nil)
	digests, err := sandboxRootfsManifestDigests(sb)
	require.NoError(t, err)
	require.Empty(t, digests)
}

// --- sandboxRootfsManifestDigests: the sandbox-level EROFS declaration ---

func TestSandboxRootfsManifestDigestsAnnotatedErofsNoImageFoundIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	sb := sandboxWithContainer(t, "sb-annotated-no-image", "", nil)
	sb.Annotations = map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}

	_, err := sandboxRootfsManifestDigests(sb)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sb-annotated-no-image")
}

func TestSandboxRootfsManifestDigestsAnnotatedErofsWithDigestIsOK(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	digest := "sha256:" + repeatByte("a")
	path := pmem.GetRawImageFilePath("cubebox", "erofs-1")
	writeImageAt(t, path, erofsMagicBytes())
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))

	sb := sandboxWithContainer(t, "sb-annotated-ok", path, nil)
	sb.Annotations = map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}
	digests, err := sandboxRootfsManifestDigests(sb)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"erofs-1": digest}, digests)
}

// A container image spec (not the sandbox) carrying the erofs format
// annotation, with no image file anywhere to prove a digest, is also an
// error: the declaration can come from either place.
func TestSandboxRootfsManifestDigestsContainerAnnotatedErofsNoImageFoundIsError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	cfg := &cubebox.ContainerConfig{
		Image: &cubeimages.ImageSpec{
			Image:        "erofs-missing",
			StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(),
			Annotations:  map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"},
		},
	}
	sb := sandboxWithContainer(t, "sb-container-annotated", "", cfg)
	// Deliberately do not write any image file at this path.

	_, err := sandboxRootfsManifestDigests(sb)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sb-container-annotated")
}
