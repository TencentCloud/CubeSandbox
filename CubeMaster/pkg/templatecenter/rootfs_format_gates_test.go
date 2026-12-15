// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

func gateSHA(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return "sha256:" + string(b)
}

// erofsTestManifest builds a small, Validate-passing manifest for gate tests.
func erofsTestManifest(t *testing.T) *rootfsmanifest.Manifest {
	t.Helper()
	meta := rootfsmanifest.Blob{SHA256: gateSHA('a'), Size: 4096, CompressedSize: 1, ObjectKey: "rootfs/blobs/a"}
	layer := rootfsmanifest.Blob{DiffID: gateSHA('c'), SHA256: gateSHA('b'), Size: 4096, CompressedSize: 1, ObjectKey: "rootfs/blobs/b"}
	inject := rootfsmanifest.Blob{SHA256: gateSHA('d'), Size: 4096, CompressedSize: 1, ObjectKey: "rootfs/blobs/d"}
	m, err := rootfsmanifest.New(rootfsmanifest.ConverterID(), meta, []rootfsmanifest.Blob{layer}, inject)
	require.NoError(t, err)
	return m
}

// erofsReadyArtifact builds a RootfsArtifact row that satisfies every gate
// an already-finalized EROFS artifact must satisfy (manifest, both digests,
// a layout-digest Ext4SHA256).
func erofsReadyArtifact(t *testing.T, artifactID string) *models.RootfsArtifact {
	t.Helper()
	m := erofsTestManifest(t)
	raw, err := m.Marshal()
	require.NoError(t, err)
	digest, err := m.Digest()
	require.NoError(t, err)
	layout, err := m.CompositeDigest()
	require.NoError(t, err)
	return &models.RootfsArtifact{
		ArtifactID: artifactID, TemplateSpecFingerprint: artifactID, Status: ArtifactStatusReady,
		RootfsFormat: RootfsFormatEROFS, RootfsManifest: string(raw), RootfsManifestDigest: digest,
		Ext4SHA256: layout, Ext4SizeBytes: m.CompositeSize, DownloadToken: "tok", MasterNodeIP: "http://master:8089",
	}
}

func ext4ReadyArtifact(artifactID string) *models.RootfsArtifact {
	a := readyDistributeArtifact(artifactID)
	a.TemplateSpecFingerprint = artifactID
	return a
}

// --- ensureArtifactDistributable ---------------------------------------

func TestEnsureArtifactDistributableEROFSRequiresManifestAndDigests(t *testing.T) {
	good := erofsReadyArtifact(t, "rfs-erofs-dist-ok")
	require.NoError(t, ensureArtifactDistributable(context.Background(), good))

	cases := map[string]func(a *models.RootfsArtifact){
		"missing manifest":        func(a *models.RootfsArtifact) { a.RootfsManifest = "" },
		"missing manifest digest": func(a *models.RootfsArtifact) { a.RootfsManifestDigest = "" },
		"non-layout-digest sha":   func(a *models.RootfsArtifact) { a.Ext4SHA256 = "deadbeef" },
		"empty sha":               func(a *models.RootfsArtifact) { a.Ext4SHA256 = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			a := erofsReadyArtifact(t, "rfs-erofs-dist-bad")
			mutate(a)
			require.Error(t, ensureArtifactDistributable(context.Background(), a))
		})
	}
}

func TestEnsureArtifactDistributableExt4Unaffected(t *testing.T) {
	// The ext4 gate behavior predates rootfs formats; this is a regression
	// guard that the erofs branch did not change it. The servability
	// probe itself is a separate, already-covered concern; stub it so this
	// test isolates ensureArtifactDistributable's own row-level checks.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(verifyArtifactServability, func(context.Context, *models.RootfsArtifact) error { return nil })

	good := ext4ReadyArtifact("rfs-ext4-dist-ok")
	require.NoError(t, ensureArtifactDistributable(context.Background(), good))

	missingSHA := ext4ReadyArtifact("rfs-ext4-dist-bad")
	missingSHA.Ext4SHA256 = ""
	require.Error(t, ensureArtifactDistributable(context.Background(), missingSHA))
}

// --- resolveMissingArtifact ---------------------------------------------

func TestResolveMissingArtifactEROFSReturnsNone(t *testing.T) {
	a := erofsReadyArtifact(t, "rfs-erofs-missing")
	// Even a row that looks totally broken for ext4 purposes (no ext4 path,
	// no object store ownership) must not trigger ext4-style resurrection.
	got := resolveMissingArtifact(context.Background(), a)
	require.Equal(t, artifactMissingVerdictNone, got)
}

// --- validateReusableRootfsArtifactFile (redo path) ---------------------

func TestValidateReusableRootfsArtifactFileEROFS(t *testing.T) {
	good := erofsReadyArtifact(t, "rfs-erofs-reuse-ok")
	require.NoError(t, validateReusableRootfsArtifactFile(good))

	badManifest := erofsReadyArtifact(t, "rfs-erofs-reuse-bad-manifest")
	badManifest.RootfsManifest = "{not-json"
	require.Error(t, validateReusableRootfsArtifactFile(badManifest))

	noDigest := erofsReadyArtifact(t, "rfs-erofs-reuse-no-digest")
	noDigest.RootfsManifestDigest = ""
	require.Error(t, validateReusableRootfsArtifactFile(noDigest))

	noLayout := erofsReadyArtifact(t, "rfs-erofs-reuse-no-layout")
	noLayout.Ext4SHA256 = "not-a-layout-digest"
	require.Error(t, validateReusableRootfsArtifactFile(noLayout))

	require.ErrorIs(t, validateReusableRootfsArtifactFile(nil), gorm.ErrRecordNotFound)
}

// --- download handlers: EROFS must not be served as a raw ext4 file ----

func TestGetRootfsArtifactForRedirectRejectsEROFS(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()
	erofs := erofsReadyArtifact(t, "rfs-erofs-redirect")
	require.NoError(t, db.Create(erofs).Error)

	_, err := GetRootfsArtifactForRedirect(ctx, erofs.ArtifactID, erofs.DownloadToken)
	require.ErrorIs(t, err, errRootfsArtifactNotExt4)
}

func TestGetRootfsArtifactForRedirectAcceptsExt4(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()
	ext4 := ext4ReadyArtifact("rfs-ext4-redirect")
	require.NoError(t, db.Create(ext4).Error)

	got, err := GetRootfsArtifactForRedirect(ctx, ext4.ArtifactID, ext4.DownloadToken)
	require.NoError(t, err)
	require.Equal(t, ext4.ArtifactID, got.ArtifactID)
}

func TestGetRootfsArtifactForRedirectRejectsWrongToken(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()
	ext4 := ext4ReadyArtifact("rfs-ext4-redirect-wrong-token")
	require.NoError(t, db.Create(ext4).Error)

	_, err := GetRootfsArtifactForRedirect(ctx, ext4.ArtifactID, "wrong-token")
	require.Error(t, err)
}

func TestOpenRootfsArtifactRejectsEROFS(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()
	erofs := erofsReadyArtifact(t, "rfs-erofs-open")
	require.NoError(t, db.Create(erofs).Error)

	_, _, err := OpenRootfsArtifact(ctx, erofs.ArtifactID, erofs.DownloadToken)
	require.ErrorIs(t, err, errRootfsArtifactNotExt4)
}

// --- MigrateTemplateArtifactToTC -----------------------------------------

func TestMigrateTemplateArtifactToTCRejectsEROFS(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()
	erofs := erofsReadyArtifact(t, "rfs-erofs-migrate")
	require.NoError(t, db.Create(erofs).Error)
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-erofs-migrate", RootfsArtifactID: erofs.ArtifactID, Status: StatusReady,
	}).Error)

	_, err := MigrateTemplateArtifactToTC(ctx, "tpl-erofs-migrate")
	require.ErrorIs(t, err, ErrTemplateArtifactMigrationUnsupported)
	require.True(t, strings.Contains(err.Error(), erofs.ArtifactID))
}
