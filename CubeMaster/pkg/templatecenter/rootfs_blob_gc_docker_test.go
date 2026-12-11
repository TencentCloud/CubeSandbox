// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

func toManifestBlob(diffID, objectKey, sha string) rootfsmanifest.Blob {
	return rootfsmanifest.Blob{DiffID: diffID, SHA256: sha, Size: 4096, CompressedSize: 1, ObjectKey: objectKey}
}

func TestRootfsBlobLeaseAbandonReleaseReclaimMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testRootfsBlobLeaseAbandonReleaseReclaim(t, db)
}

func TestRootfsBlobLeaseAbandonReleaseReclaimPostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testRootfsBlobLeaseAbandonReleaseReclaim(t, db)
}

// testRootfsBlobLeaseAbandonReleaseReclaim exercises the main paths of the
// blob registry and GC state machine against the real migrated schema: the
// OnConflict DoNothing in AbandonRootfsBlobs, the FOR UPDATE locking reads in
// LeaseRootfsLayerBlobs/claim/release, and the LEFT JOIN + Distinct + Pluck
// queries in releaseOrphanedRootfsArtifactBlobs/releaseRootfsArtifactBlobsTx
// must all produce the same result on both dialects.
func testRootfsBlobLeaseAbandonReleaseReclaim(t *testing.T, db *gorm.DB) {
	ctx := context.Background()
	now := time.Now()

	// Lease: available, missing.
	diffAvailable := sha64('a')
	diffMissing := sha64('b')
	availableObjectKey, err := rootfsmanifest.LayerObjectKey(testConverterID, diffAvailable, sha64('e'))
	require.NoError(t, err)
	missingObjectKey, err := rootfsmanifest.LayerObjectKey(testConverterID, diffMissing, sha64('f'))
	require.NoError(t, err)
	require.NoError(t, db.Create(&models.RootfsBlob{
		BlobKey: LayerBlobKey(testConverterID, diffAvailable), Role: "layer", ConverterID: testConverterID,
		DiffID: diffAvailable, SHA256: sha64('e'), SizeBytes: 4096, CompressedSizeBytes: 2048,
		ObjectKey: availableObjectKey, Status: RootfsBlobStatusAvailable,
	}).Error)
	leases, err := LeaseRootfsLayerBlobs(ctx, db, testConverterID, []string{diffAvailable, diffMissing}, 0, now)
	require.NoError(t, err)
	require.Equal(t, RootfsBlobLeaseAvailable, leases[0].Status)
	require.Equal(t, RootfsBlobLeaseMissing, leases[1].Status)

	// Abandon: OnConflict DoNothing must keep the existing row untouched and
	// still insert the previously-missing one.
	err = AbandonRootfsBlobs(ctx, db, "art-docker-1", testConverterID, []AbandonedRootfsBlob{
		{Role: "layer", Blob: toManifestBlob(diffAvailable, availableObjectKey, sha64('e'))},
		{Role: "layer", Blob: toManifestBlob(diffMissing, missingObjectKey, sha64('f'))},
	}, now)
	require.NoError(t, err)
	var afterAbandon models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", LayerBlobKey(testConverterID, diffAvailable)).First(&afterAbandon).Error)
	require.Equal(t, RootfsBlobStatusAvailable, afterAbandon.Status, "an existing row must not be touched by abandon")
	var newRow models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", LayerBlobKey(testConverterID, diffMissing)).First(&newRow).Error)
	require.Equal(t, RootfsBlobStatusDeletePending, newRow.Status)

	// Release: link two artifacts to the shared "available" blob, release one,
	// the blob stays AVAILABLE (LEFT JOIN / Distinct / Pluck in
	// releaseRootfsArtifactBlobsTx and releaseOrphanedRootfsArtifactBlobs).
	sharedKey := LayerBlobKey(testConverterID, diffAvailable)
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{ArtifactID: "art-docker-1", BlobIndex: 0, Role: "layer", BlobKey: sharedKey}).Error)
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{ArtifactID: "art-docker-2", BlobIndex: 0, Role: "layer", BlobKey: sharedKey}).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return releaseRootfsArtifactBlobsTx(tx, "art-docker-1", now)
	}))
	require.NoError(t, db.Where("blob_key = ?", sharedKey).First(&afterAbandon).Error)
	require.Equal(t, RootfsBlobStatusAvailable, afterAbandon.Status, "art-docker-2 still links it")

	// Now release the last linker: the blob must move to DELETE_PENDING.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return releaseRootfsArtifactBlobsTx(tx, "art-docker-2", now)
	}))
	require.NoError(t, db.Where("blob_key = ?", sharedKey).First(&afterAbandon).Error)
	require.Equal(t, RootfsBlobStatusDeletePending, afterAbandon.Status)

	// releaseOrphanedRootfsArtifactBlobs: a link whose artifact row never
	// existed must be released too.
	require.NoError(t, db.Create(&models.RootfsBlob{BlobKey: "meta/orphan-docker", Status: RootfsBlobStatusAvailable}).Error)
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{ArtifactID: "art-orphan-docker", BlobIndex: 0, Role: "meta", BlobKey: "meta/orphan-docker"}).Error)
	released, err := releaseOrphanedRootfsArtifactBlobs(ctx, db, now, rootfsBlobGCMaxPerPass)
	require.NoError(t, err)
	require.Equal(t, 1, released)
	var orphanRow models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", "meta/orphan-docker").First(&orphanRow).Error)
	require.Equal(t, RootfsBlobStatusDeletePending, orphanRow.Status)

	// Reclaim: a DELETE_PENDING blob past grace with no lease gets claimed,
	// "deleted" by the stub, and its row removed.
	pastGrace := now.Add(-25 * time.Hour)
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", "meta/orphan-docker").
		Updates(map[string]any{"delete_pending_at": pastGrace}).Error)
	var calls []string
	n, err := reclaimRootfsBlobs(ctx, db, now, 24*time.Hour, rootfsBlobGCMaxPerPass, stubRootfsDeleter(&calls, nil))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{""}, calls, "orphan-docker has no ObjectKey set in this fixture, matching the empty string stored")
	var count int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", "meta/orphan-docker").Count(&count).Error)
	require.Zero(t, count)
}

func TestRootfsBlobConcurrentClaimDeletesObjectOnceMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testRootfsBlobConcurrentClaimDeletesObjectOnce(t, db)
}

func TestRootfsBlobConcurrentClaimDeletesObjectOncePostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testRootfsBlobConcurrentClaimDeletesObjectOnce(t, db)
}

// testRootfsBlobConcurrentClaimDeletesObjectOnce proves the row lock in
// claimRootfsBlobForDelete makes two CubeMaster instances racing the same
// reclaim pass converge on exactly one object delete: the loser's claim
// re-reads the row (now DELETING or gone) and finds nothing left to do.
func testRootfsBlobConcurrentClaimDeletesObjectOnce(t *testing.T, db *gorm.DB) {
	ctx := context.Background()
	now := time.Now()
	pastGrace := now.Add(-25 * time.Hour)
	const key = "meta/race-docker"
	require.NoError(t, db.Create(&models.RootfsBlob{
		BlobKey: key, ObjectKey: "erofs/artifacts/race/meta.erofs.zst",
		Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace,
	}).Error)

	var deleteCalls atomic.Int64
	deleter := func(_ context.Context, _ string) error {
		deleteCalls.Add(1)
		return nil
	}

	var wg sync.WaitGroup
	results := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n, err := reclaimRootfsBlobs(ctx, db, now, 24*time.Hour, rootfsBlobGCMaxPerPass, deleter)
			require.NoError(t, err)
			results[i] = n
		}(i)
	}
	wg.Wait()

	require.Equal(t, int64(1), deleteCalls.Load(), "the object must be deleted exactly once across both racing instances")
	require.Equal(t, 1, results[0]+results[1], "exactly one goroutine must report the row deleted")
	var count int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", key).Count(&count).Error)
	require.Zero(t, count)
}
