// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
)

func withSnapshotCatalogFns(t *testing.T, read func(string) (*storage.SnapshotCatalogEntry, error),
	local func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error)) {
	t.Helper()
	origRead, origLocal := readSnapshotCatalogFn, getLocalSnapshotFn
	t.Cleanup(func() { readSnapshotCatalogFn, getLocalSnapshotFn = origRead, origLocal })
	readSnapshotCatalogFn = read
	getLocalSnapshotFn = local
}

// writeEROFSImageRecord makes imageID a recorded layered EROFS composite
// with digest: VerifyRootfsManifestDigest also stats the image file, so a
// (tiny) file is created too.
func writeEROFSImageRecord(t *testing.T, p *cubeboxInstancePlugin, imageID, digest string) {
	t.Helper()
	path := p.getImageFilePath(imageID)
	require.NoError(t, os.MkdirAll(pathDir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("erofs-composite"), 0o644))
	require.NoError(t, pmem.WriteRootfsRecord(path, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}))
}

func pathDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "."
}

// An ext4-only request with no catalog anywhere is nil, and the local
// snapshot index is never consulted: there is nothing EROFS-specific to
// verify, and the lookup must not slow an ext4 restore down.
func TestVerifySnapshotRootfsExt4OnlyNoCatalogNeverChecksLocalIndex(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	localCalled := false
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) { return nil, errors.New("no catalog") },
		func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
			localCalled = true
			return nil, errors.New("no local snapshot")
		},
	)
	// ext4-img has no rootfs record at all, which is what an ext4 image
	// looks like (no file need be created: EROFSImages only reads the
	// record, which is absent).

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"ext4-img"})
	require.NoError(t, err)
	require.False(t, localCalled, "an ext4-only request with no package catalog must not fall back to the local snapshot index")
}

// An EROFS image with no catalog anywhere (package nor local) is refused.
func TestVerifySnapshotRootfsErofsNoCatalogAnywhereIsRefused(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	writeEROFSImageRecord(t, p, "erofs-img", "sha256:"+repeat("a"))
	localCalled := false
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) { return nil, errors.New("no catalog") },
		func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
			localCalled = true
			return nil, errors.New("no local snapshot")
		},
	)

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"erofs-img"})
	require.Error(t, err)
	require.True(t, localCalled, "an EROFS request with no package catalog must still fall back to the local snapshot index")
}

// A catalog is found, but it records no digest for a requested EROFS image.
func TestVerifySnapshotRootfsCatalogWithoutDigestForRequestedImageIsRefused(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	writeEROFSImageRecord(t, p, "erofs-img", "sha256:"+repeat("a"))
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) {
			return &storage.SnapshotCatalogEntry{RootfsManifestDigests: map[string]string{}}, nil
		},
		func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
			t.Fatal("must not fall back to the local index once a package catalog was found")
			return nil, nil
		},
	)

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"erofs-img"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "erofs-img")
}

// A catalog digest that disagrees with the local record wraps
// pmem.ErrRootfsManifestMismatch.
func TestVerifySnapshotRootfsMismatchingRecordIsRefused(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	writeEROFSImageRecord(t, p, "erofs-img", "sha256:"+repeat("a"))
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) {
			return &storage.SnapshotCatalogEntry{RootfsManifestDigests: map[string]string{"erofs-img": "sha256:" + repeat("b")}}, nil
		},
		nil,
	)

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"erofs-img"})
	require.Error(t, err)
	require.ErrorIs(t, err, pmem.ErrRootfsManifestMismatch)
}

// A catalog digest that matches the local record restores cleanly.
func TestVerifySnapshotRootfsMatchingRecordSucceeds(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	digest := "sha256:" + repeat("a")
	writeEROFSImageRecord(t, p, "erofs-img", digest)
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) {
			return &storage.SnapshotCatalogEntry{RootfsManifestDigests: map[string]string{"erofs-img": digest}}, nil
		},
		nil,
	)

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"erofs-img"})
	require.NoError(t, err)
}

// A catalog digest for an image the request does not map plays no part in
// this restore.
func TestVerifySnapshotRootfsIgnoresDigestsForUnrequestedImages(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	digest := "sha256:" + repeat("a")
	writeEROFSImageRecord(t, p, "erofs-img", digest)
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) {
			return &storage.SnapshotCatalogEntry{RootfsManifestDigests: map[string]string{
				"erofs-img":       digest,
				"erofs-other-img": "sha256:" + repeat("c"), // not requested, and not even locally recorded.
			}}, nil
		},
		nil,
	)

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"erofs-img"})
	require.NoError(t, err)
}

// readSnapshotCatalogFn failing (or finding nothing) falls back to
// getLocalSnapshotFn, whose result is then used the same way.
func TestVerifySnapshotRootfsFallsBackToLocalSnapshotIndex(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	digest := "sha256:" + repeat("a")
	writeEROFSImageRecord(t, p, "erofs-img", digest)
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) {
			return nil, errors.New("package catalog unreadable")
		},
		func(context.Context, string, string) (*storage.SnapshotCatalogEntry, error) {
			return &storage.SnapshotCatalogEntry{RootfsManifestDigests: map[string]string{"erofs-img": digest}}, nil
		},
	)

	err := p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", []string{"erofs-img"})
	require.NoError(t, err)
}

// No images requested at all is always nil, before any catalog lookup.
func TestVerifySnapshotRootfsNoImagesRequestedIsNilWithoutLookup(t *testing.T) {
	p := newTestCubeboxPlugin(t)
	withSnapshotCatalogFns(t,
		func(string) (*storage.SnapshotCatalogEntry, error) {
			t.Fatal("must not look up a catalog when no images are requested")
			return nil, nil
		},
		nil,
	)
	require.NoError(t, p.verifySnapshotRootfs(context.Background(), "xfs", "snap-1", "/snap/base", nil))
}

func repeat(s string) string {
	out := make([]byte, 0, 64)
	for len(out) < 64 {
		out = append(out, s...)
	}
	return string(out[:64])
}
