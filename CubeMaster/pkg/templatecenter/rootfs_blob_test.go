// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newRootfsBlobTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "rootfs-blob.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.RootfsBlob{}, &models.RootfsArtifactBlob{}, &models.RootfsArtifact{}))
	return db
}

func createRootfsBlobRow(t *testing.T, db *gorm.DB, row models.RootfsBlob) {
	t.Helper()
	require.NoError(t, db.Create(&row).Error)
}

func getRootfsBlobRow(t *testing.T, db *gorm.DB, blobKey string) models.RootfsBlob {
	t.Helper()
	var row models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", blobKey).First(&row).Error)
	return row
}

func linkRootfsArtifactBlob(t *testing.T, db *gorm.DB, artifactID string, index int, role, blobKey string) {
	t.Helper()
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{
		ArtifactID: artifactID, BlobIndex: index, Role: role, BlobKey: blobKey,
	}).Error)
}

const testConverterID = "erofs-utils-1.9.4-abc123"

func TestLeaseRootfsLayerBlobsValidation(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	validDiff := sha64('a')

	_, err := LeaseRootfsLayerBlobs(ctx, db, "../escape", []string{validDiff}, 0, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "malformed converter id")

	_, err = LeaseRootfsLayerBlobs(ctx, db, testConverterID, nil, 0, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "zero diff ids")

	tooMany := make([]string, 513)
	for i := range tooMany {
		tooMany[i] = validDiff
	}
	_, err = LeaseRootfsLayerBlobs(ctx, db, testConverterID, tooMany, 0, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "more than 512 diff ids")

	_, err = LeaseRootfsLayerBlobs(ctx, db, testConverterID, []string{"not-a-digest"}, 0, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "malformed diff id")
}

func TestLeaseRootfsLayerBlobsOutcomes(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()

	diffAvailable := sha64('a')
	diffMissing := sha64('b')
	diffDeleting := sha64('c')
	diffPending := sha64('d')

	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diffAvailable), Role: "layer", ConverterID: testConverterID,
		DiffID: diffAvailable, SHA256: sha64('e'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: "erofs/layers/" + testConverterID + "/x", Status: RootfsBlobStatusAvailable,
	})
	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diffDeleting), Role: "layer", ConverterID: testConverterID,
		DiffID: diffDeleting, SHA256: sha64('f'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: "erofs/layers/" + testConverterID + "/y", Status: RootfsBlobStatusDeleting,
	})
	pendingAt := now.Add(-time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diffPending), Role: "layer", ConverterID: testConverterID,
		DiffID: diffPending, SHA256: sha64('0'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: "erofs/layers/" + testConverterID + "/z", Status: RootfsBlobStatusDeletePending,
		DeletePendingAt: &pendingAt, DeleteAttempts: 3,
	})

	leases, err := LeaseRootfsLayerBlobs(ctx, db, testConverterID,
		[]string{diffAvailable, diffMissing, diffDeleting, diffPending}, time.Hour, now)
	require.NoError(t, err)
	require.Len(t, leases, 4)

	require.Equal(t, RootfsBlobLeaseAvailable, leases[0].Status)
	require.False(t, leases[0].Revived)
	require.Equal(t, "erofs/layers/"+testConverterID+"/x", leases[0].Blob.ObjectKey)
	require.WithinDuration(t, now.Add(time.Hour), leases[0].LeaseUntil, time.Second)

	require.Equal(t, RootfsBlobLeaseMissing, leases[1].Status)
	require.Zero(t, leases[1].Blob)

	require.Equal(t, RootfsBlobLeaseDeleting, leases[2].Status)
	require.Zero(t, leases[2].Blob, "a DELETING blob's data must not be handed out")

	require.Equal(t, RootfsBlobLeaseAvailable, leases[3].Status)
	require.True(t, leases[3].Revived, "a DELETE_PENDING blob is revived by the lease")
	row := getRootfsBlobRow(t, db, LayerBlobKey(testConverterID, diffPending))
	require.Equal(t, RootfsBlobStatusAvailable, row.Status)
	require.Nil(t, row.DeletePendingAt)
	require.Equal(t, 0, row.DeleteAttempts)
}

func TestLeaseRootfsLayerBlobsNeverShortensLease(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	diff := sha64('a')
	farFuture := now.Add(10 * time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diff), Role: "layer", ConverterID: testConverterID,
		DiffID: diff, SHA256: sha64('e'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: "erofs/layers/" + testConverterID + "/x", Status: RootfsBlobStatusAvailable,
		LeaseUntil: &farFuture,
	})

	leases, err := LeaseRootfsLayerBlobs(ctx, db, testConverterID, []string{diff}, time.Minute, now)
	require.NoError(t, err)
	require.WithinDuration(t, farFuture, leases[0].LeaseUntil, time.Second, "a shorter renewal must not shorten an existing lease")

	row := getRootfsBlobRow(t, db, LayerBlobKey(testConverterID, diff))
	require.WithinDuration(t, farFuture, *row.LeaseUntil, time.Second)
}

func TestLeaseRootfsLayerBlobsTTLBounds(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	diffZero := sha64('a')
	diffOver := sha64('b')
	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diffZero), Role: "layer", ConverterID: testConverterID,
		DiffID: diffZero, SHA256: sha64('e'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: "erofs/layers/" + testConverterID + "/x", Status: RootfsBlobStatusAvailable,
	})
	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diffOver), Role: "layer", ConverterID: testConverterID,
		DiffID: diffOver, SHA256: sha64('f'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: "erofs/layers/" + testConverterID + "/y", Status: RootfsBlobStatusAvailable,
	})

	leases, err := LeaseRootfsLayerBlobs(ctx, db, testConverterID, []string{diffZero}, 0, now)
	require.NoError(t, err)
	require.WithinDuration(t, now.Add(DefaultRootfsBlobLeaseTTL), leases[0].LeaseUntil, time.Second)

	leases, err = LeaseRootfsLayerBlobs(ctx, db, testConverterID, []string{diffOver}, 100*time.Hour, now)
	require.NoError(t, err)
	require.WithinDuration(t, now.Add(MaxRootfsBlobLeaseTTL), leases[0].LeaseUntil, time.Second)
}

func TestAbandonRootfsBlobsValidation(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()

	err := AbandonRootfsBlobs(ctx, db, "", testConverterID, nil, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "empty artifact id")

	err = AbandonRootfsBlobs(ctx, db, "art-1", "", nil, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "empty converter id")

	err = AbandonRootfsBlobs(ctx, db, "art-1", testConverterID,
		[]AbandonedRootfsBlob{{Role: rootfsmanifest.Role("bogus"), Blob: rootfsmanifest.Blob{SHA256: sha64('a')}}}, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "unknown role")

	metaKey, keyErr := rootfsmanifest.ArtifactObjectKey("art-1", rootfsmanifest.RoleMeta, sha64('a'))
	require.NoError(t, keyErr)
	err = AbandonRootfsBlobs(ctx, db, "art-1", testConverterID,
		[]AbandonedRootfsBlob{{Role: rootfsmanifest.RoleMeta, Blob: rootfsmanifest.Blob{SHA256: sha64('a'), ObjectKey: metaKey + "-wrong"}}}, now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "object key does not match role/id/sha")

	for _, sizes := range [][2]int64{{0, 1}, {4096, 0}, {-1, 1}, {4096, -1}} {
		err = AbandonRootfsBlobs(ctx, db, "art-1", testConverterID, []AbandonedRootfsBlob{{
			Role: rootfsmanifest.RoleMeta,
			Blob: rootfsmanifest.Blob{SHA256: sha64('a'), Size: sizes[0], CompressedSize: sizes[1], ObjectKey: metaKey},
		}}, now)
		require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest, "size %d, compressed size %d", sizes[0], sizes[1])
	}
	var count int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Count(&count).Error)
	require.Zero(t, count, "a rejected request records nothing")
}

// One abandon request names at most MaxRootfsBlobBatch blobs, the same bound
// as a lease.
func TestAbandonRootfsBlobsBatchCap(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	const artifactID = "art-abandon-cap"

	layers := func(n int) []AbandonedRootfsBlob {
		out := make([]AbandonedRootfsBlob, n)
		for i := range out {
			diffID := fmt.Sprintf("sha256:%064x", i)
			key, err := rootfsmanifest.LayerObjectKey(testConverterID, diffID, sha64('d'))
			require.NoError(t, err)
			out[i] = AbandonedRootfsBlob{Role: rootfsmanifest.RoleLayer, Blob: rootfsmanifest.Blob{
				DiffID: diffID, SHA256: sha64('d'), Size: 4096, CompressedSize: 1, ObjectKey: key,
			}}
		}
		return out
	}

	err := AbandonRootfsBlobs(ctx, db, artifactID, testConverterID, layers(MaxRootfsBlobBatch+1), now)
	require.ErrorIs(t, err, ErrInvalidRootfsBlobRequest)
	var count int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Count(&count).Error)
	require.Zero(t, count)

	require.NoError(t, AbandonRootfsBlobs(ctx, db, artifactID, testConverterID, layers(MaxRootfsBlobBatch), now))
	require.NoError(t, db.Model(&models.RootfsBlob{}).Count(&count).Error)
	require.EqualValues(t, MaxRootfsBlobBatch, count)
}

func TestAbandonRootfsBlobsInsertsNewAsDeletePending(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	const artifactID = "art-abandon"
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, sha64('a'))
	require.NoError(t, err)
	injectKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleInject, sha64('b'))
	require.NoError(t, err)
	layerKey, err := rootfsmanifest.LayerObjectKey(testConverterID, sha64('c'), sha64('d'))
	require.NoError(t, err)

	err = AbandonRootfsBlobs(ctx, db, artifactID, testConverterID, []AbandonedRootfsBlob{
		{Role: rootfsmanifest.RoleMeta, Blob: rootfsmanifest.Blob{SHA256: sha64('a'), Size: 4096, CompressedSize: 1, ObjectKey: metaKey}},
		{Role: rootfsmanifest.RoleInject, Blob: rootfsmanifest.Blob{SHA256: sha64('b'), Size: 4096, CompressedSize: 1, ObjectKey: injectKey}},
		{Role: rootfsmanifest.RoleLayer, Blob: rootfsmanifest.Blob{DiffID: sha64('c'), SHA256: sha64('d'), Size: 4096, CompressedSize: 1, ObjectKey: layerKey}},
	}, now)
	require.NoError(t, err)

	for _, key := range []string{MetaBlobKey(artifactID), InjectBlobKey(artifactID), LayerBlobKey(testConverterID, sha64('c'))} {
		row := getRootfsBlobRow(t, db, key)
		require.Equal(t, RootfsBlobStatusDeletePending, row.Status)
		require.NotNil(t, row.DeletePendingAt)
		require.WithinDuration(t, now, *row.DeletePendingAt, time.Second)
	}
}

func TestAbandonRootfsBlobsLeavesExistingRowsUntouched(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	const artifactID = "art-abandon-existing"
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, sha64('a'))
	require.NoError(t, err)
	createRootfsBlobRow(t, db, models.RootfsBlob{
		BlobKey: MetaBlobKey(artifactID), Role: "meta", SHA256: sha64('a'), SizeBytes: 4096,
		CompressedSizeBytes: 1, ObjectKey: metaKey, Status: RootfsBlobStatusAvailable,
	})

	err = AbandonRootfsBlobs(ctx, db, artifactID, testConverterID, []AbandonedRootfsBlob{
		{Role: rootfsmanifest.RoleMeta, Blob: rootfsmanifest.Blob{SHA256: sha64('a'), Size: 4096, CompressedSize: 1, ObjectKey: metaKey}},
	}, now)
	require.NoError(t, err)

	row := getRootfsBlobRow(t, db, MetaBlobKey(artifactID))
	require.Equal(t, RootfsBlobStatusAvailable, row.Status, "a blob another registration owns must not be touched")
}

func TestAbandonRootfsBlobsDedupesWithinOneRequest(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	ctx := context.Background()
	now := time.Now()
	const artifactID = "art-abandon-dup"
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, sha64('a'))
	require.NoError(t, err)

	err = AbandonRootfsBlobs(ctx, db, artifactID, testConverterID, []AbandonedRootfsBlob{
		{Role: rootfsmanifest.RoleMeta, Blob: rootfsmanifest.Blob{SHA256: sha64('a'), Size: 4096, CompressedSize: 1, ObjectKey: metaKey}},
		{Role: rootfsmanifest.RoleMeta, Blob: rootfsmanifest.Blob{SHA256: sha64('a'), Size: 4096, CompressedSize: 1, ObjectKey: metaKey}},
	}, now)
	require.NoError(t, err)

	var count int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", MetaBlobKey(artifactID)).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestReleaseRootfsArtifactBlobsTxOnlyReleasesUnlinkedAvailableBlobs(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	now := time.Now()
	const sharedKey = "layer/conv/shared"
	const privateKey = "meta/art-release-1"
	const pendingKey = "meta/art-release-2"
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: sharedKey, Status: RootfsBlobStatusAvailable})
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: privateKey, Status: RootfsBlobStatusAvailable})
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: pendingKey, Status: RootfsBlobStatusDeletePending, DeletePendingAt: &now})

	linkRootfsArtifactBlob(t, db, "art-release-1", 0, "layer", sharedKey)
	linkRootfsArtifactBlob(t, db, "art-release-1", 1, "meta", privateKey)
	linkRootfsArtifactBlob(t, db, "art-release-2", 0, "layer", sharedKey)
	linkRootfsArtifactBlob(t, db, "art-release-2", 1, "meta", pendingKey)

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return releaseRootfsArtifactBlobsTx(tx, "art-release-1", now)
	}))

	require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, sharedKey).Status, "still linked by art-release-2")
	released := getRootfsBlobRow(t, db, privateKey)
	require.Equal(t, RootfsBlobStatusDeletePending, released.Status)
	require.NotNil(t, released.DeletePendingAt)
	// A blob already DELETE_PENDING (not AVAILABLE) must not be touched by release.
	require.Equal(t, RootfsBlobStatusDeletePending, getRootfsBlobRow(t, db, pendingKey).Status)

	var linkCount int64
	require.NoError(t, db.Model(&models.RootfsArtifactBlob{}).Where("artifact_id = ?", "art-release-1").Count(&linkCount).Error)
	require.Zero(t, linkCount, "release drops the artifact's own links")

	// Now release the second (and last) linker of the shared blob.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return releaseRootfsArtifactBlobsTx(tx, "art-release-2", now)
	}))
	require.Equal(t, RootfsBlobStatusDeletePending, getRootfsBlobRow(t, db, sharedKey).Status, "no artifact links it anymore")
}

func TestReleaseRootfsArtifactBlobsTxNoLinksIsNoop(t *testing.T) {
	db := newRootfsBlobTestDB(t)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return releaseRootfsArtifactBlobsTx(tx, "art-no-links", time.Now())
	}))
}

func sha64(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return "sha256:" + string(b)
}
