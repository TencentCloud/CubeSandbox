// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newRootfsBlobGCTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "rootfs-blob-gc.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.RootfsBlob{}, &models.RootfsArtifactBlob{}, &models.RootfsArtifact{}))
	return db
}

func TestRootfsBlobGCGraceFromEnv(t *testing.T) {
	t.Setenv(envRootfsBlobGCGrace, "")
	require.Equal(t, DefaultRootfsBlobGCGrace, rootfsBlobGCGrace())

	t.Setenv(envRootfsBlobGCGrace, "2h")
	require.Equal(t, 2*time.Hour, rootfsBlobGCGrace())

	t.Setenv(envRootfsBlobGCGrace, "not-a-duration")
	require.Equal(t, DefaultRootfsBlobGCGrace, rootfsBlobGCGrace())

	t.Setenv(envRootfsBlobGCGrace, "0s")
	require.Equal(t, DefaultRootfsBlobGCGrace, rootfsBlobGCGrace())

	t.Setenv(envRootfsBlobGCGrace, "-1h")
	require.Equal(t, DefaultRootfsBlobGCGrace, rootfsBlobGCGrace())
}

func TestRootfsBlobDeleteBackoff(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, 5 * time.Minute},
		{1, 5 * time.Minute},
		{2, 10 * time.Minute},
		{3, 20 * time.Minute},
		{4, 40 * time.Minute},
		{5, 80 * time.Minute},
		{6, 2 * time.Hour},
		{100, 2 * time.Hour},
	}
	for _, c := range cases {
		require.Equal(t, c.want, rootfsBlobDeleteBackoff(c.attempts), "attempts=%d", c.attempts)
	}
}

func TestReleaseOrphanedRootfsArtifactBlobs(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()

	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/orphan-1", Status: RootfsBlobStatusAvailable})
	linkRootfsArtifactBlob(t, db, "orphan-1", 0, "meta", "meta/orphan-1")
	// orphan-1's artifact row never existed (or was hard-deleted).

	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/alive-1", Status: RootfsBlobStatusAvailable})
	linkRootfsArtifactBlob(t, db, "alive-1", 0, "meta", "meta/alive-1")
	require.NoError(t, db.Create(&models.RootfsArtifact{ArtifactID: "alive-1", TemplateSpecFingerprint: "alive-1"}).Error)

	// A soft-deleted artifact row still counts as present: links survive.
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/soft-deleted-1", Status: RootfsBlobStatusAvailable})
	linkRootfsArtifactBlob(t, db, "soft-deleted-1", 0, "meta", "meta/soft-deleted-1")
	require.NoError(t, db.Create(&models.RootfsArtifact{ArtifactID: "soft-deleted-1", TemplateSpecFingerprint: "soft-deleted-1"}).Error)
	require.NoError(t, db.Where("artifact_id = ?", "soft-deleted-1").Delete(&models.RootfsArtifact{}).Error)

	released, err := releaseOrphanedRootfsArtifactBlobs(ctx, db, now, rootfsBlobGCMaxPerPass)
	require.NoError(t, err)
	require.Equal(t, 1, released)

	require.Equal(t, RootfsBlobStatusDeletePending, getRootfsBlobRow(t, db, "meta/orphan-1").Status)
	require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, "meta/alive-1").Status)
	require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, "meta/soft-deleted-1").Status)

	var orphanLinks int64
	require.NoError(t, db.Model(&models.RootfsArtifactBlob{}).Where("artifact_id = ?", "orphan-1").Count(&orphanLinks).Error)
	require.Zero(t, orphanLinks)
	var softLinks int64
	require.NoError(t, db.Model(&models.RootfsArtifactBlob{}).Where("artifact_id = ?", "soft-deleted-1").Count(&softLinks).Error)
	require.EqualValues(t, 1, softLinks, "soft-deleted artifact rows still exist, so their links are not orphaned")
}

func TestExpireUnlinkedRootfsBlobs(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)

	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "layer/no-lease", Status: RootfsBlobStatusAvailable})
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "layer/expired-lease", Status: RootfsBlobStatusAvailable, LeaseUntil: &past})
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "layer/active-lease", Status: RootfsBlobStatusAvailable, LeaseUntil: &future})
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "layer/linked", Status: RootfsBlobStatusAvailable})
	linkRootfsArtifactBlob(t, db, "art-linked", 0, "layer", "layer/linked")

	expired, err := expireUnlinkedRootfsBlobs(ctx, db, now, rootfsBlobGCMaxPerPass)
	require.NoError(t, err)
	require.Equal(t, 2, expired)

	require.Equal(t, RootfsBlobStatusDeletePending, getRootfsBlobRow(t, db, "layer/no-lease").Status)
	require.Equal(t, RootfsBlobStatusDeletePending, getRootfsBlobRow(t, db, "layer/expired-lease").Status)
	require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, "layer/active-lease").Status, "an active lease must not expire")
	require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, "layer/linked").Status, "a linked blob must never be touched here")
}

func stubRootfsDeleter(calls *[]string, err error) rootfsBlobObjectDeleter {
	return func(_ context.Context, objectKey string) error {
		*calls = append(*calls, objectKey)
		return err
	}
}

func TestClaimRootfsBlobForDeleteGraceAndLease(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	grace := 24 * time.Hour

	withinGrace := now.Add(-time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/within-grace", Status: RootfsBlobStatusDeletePending, DeletePendingAt: &withinGrace})
	_, ok, err := claimRootfsBlobForDelete(ctx, db, "meta/within-grace", now, grace)
	require.NoError(t, err)
	require.False(t, ok, "within the grace period must not be claimed")

	pastGrace := now.Add(-25 * time.Hour)
	activeLease := now.Add(time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/leased", Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace, LeaseUntil: &activeLease})
	_, ok, err = claimRootfsBlobForDelete(ctx, db, "meta/leased", now, grace)
	require.NoError(t, err)
	require.False(t, ok, "an active lease must block the claim even past grace")

	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/claimable", Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace})
	claimed, ok, err := claimRootfsBlobForDelete(ctx, db, "meta/claimable", now, grace)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, RootfsBlobStatusDeleting, claimed.Status)
	require.Equal(t, RootfsBlobStatusDeleting, getRootfsBlobRow(t, db, "meta/claimable").Status)
}

func TestClaimRootfsBlobForDeleteRevivesStillLinkedPending(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	pastGrace := now.Add(-25 * time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/revive", Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace})
	linkRootfsArtifactBlob(t, db, "art-revived", 0, "meta", "meta/revive")

	_, ok, err := claimRootfsBlobForDelete(ctx, db, "meta/revive", now, 24*time.Hour)
	require.NoError(t, err)
	require.False(t, ok, "a re-linked blob must not be deleted")
	row := getRootfsBlobRow(t, db, "meta/revive")
	require.Equal(t, RootfsBlobStatusAvailable, row.Status)
	require.Nil(t, row.DeletePendingAt)
}

func TestClaimRootfsBlobForDeleteDeletingNotDueOrDue(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	notDue := now.Add(-time.Minute) // within rootfsBlobDeleteBackoffBase (5m) of now
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/not-due", Status: RootfsBlobStatusDeleting, DeleteAttempts: 1})
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", "meta/not-due").UpdateColumn("updated_at", notDue).Error)
	_, ok, err := claimRootfsBlobForDelete(ctx, db, "meta/not-due", now, time.Hour)
	require.NoError(t, err)
	require.False(t, ok, "a DELETING blob whose backoff has not elapsed must not be retried")

	due := now.Add(-10 * time.Minute) // past the 5m base backoff for attempts=1
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/due", Status: RootfsBlobStatusDeleting, DeleteAttempts: 1})
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", "meta/due").UpdateColumn("updated_at", due).Error)
	claimed, ok, err := claimRootfsBlobForDelete(ctx, db, "meta/due", now, time.Hour)
	require.NoError(t, err)
	require.True(t, ok, "a DELETING blob past its backoff must be retried")
	require.Equal(t, RootfsBlobStatusDeleting, claimed.Status)
}

func TestRecordRootfsBlobDeleteFailureRetriesThenRevertsAtLimit(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/retry", Status: RootfsBlobStatusDeleting, DeleteAttempts: 3})
	b := getRootfsBlobRow(t, db, "meta/retry")

	require.NoError(t, recordRootfsBlobDeleteFailure(ctx, db, b, now, errors.New("boom")))
	row := getRootfsBlobRow(t, db, "meta/retry")
	require.Equal(t, RootfsBlobStatusDeleting, row.Status)
	require.Equal(t, 4, row.DeleteAttempts)

	// 5th failure (attempts becomes rootfsBlobDeleteMaxAttempts) reverts to
	// DELETE_PENDING with a fresh grace period and resets attempts.
	require.NoError(t, recordRootfsBlobDeleteFailure(ctx, db, row, now, errors.New("boom again")))
	final := getRootfsBlobRow(t, db, "meta/retry")
	require.Equal(t, RootfsBlobStatusDeletePending, final.Status)
	require.Equal(t, 0, final.DeleteAttempts)
	require.NotNil(t, final.DeletePendingAt)
	require.WithinDuration(t, now, *final.DeletePendingAt, time.Second)
}

func TestReclaimRootfsBlobsDeletesDueBlobsAndRemovesRow(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	pastGrace := now.Add(-25 * time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/del-ok", ObjectKey: "erofs/artifacts/x/meta-ok.erofs.zst",
		Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace})

	var calls []string
	n, err := reclaimRootfsBlobs(ctx, db, now, 24*time.Hour, rootfsBlobGCMaxPerPass, stubRootfsDeleter(&calls, nil))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{"erofs/artifacts/x/meta-ok.erofs.zst"}, calls)

	var count int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", "meta/del-ok").Count(&count).Error)
	require.Zero(t, count, "a successfully deleted blob's row must be removed")
}

func TestReclaimRootfsBlobsDeletingNotYetClaimableAreIgnored(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/busy", Status: RootfsBlobStatusDeleting})

	var calls []string
	n, err := reclaimRootfsBlobs(ctx, db, now, 24*time.Hour, rootfsBlobGCMaxPerPass, stubRootfsDeleter(&calls, nil))
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, calls, "a DELETING blob whose backoff has not elapsed must not be touched (and no attempts, so it is 'not due' only briefly after being claimed)")
	require.Equal(t, RootfsBlobStatusDeleting, getRootfsBlobRow(t, db, "meta/busy").Status)
}

func TestReclaimRootfsBlobsStopsAfterThreeConsecutiveFailures(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	pastGrace := now.Add(-25 * time.Hour)
	keys := []string{"meta/fail-1", "meta/fail-2", "meta/fail-3", "meta/fail-4", "meta/fail-5"}
	for _, k := range keys {
		createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: k, ObjectKey: "erofs/artifacts/x/" + k, Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace})
	}

	var calls []string
	n, err := reclaimRootfsBlobs(ctx, db, now, 24*time.Hour, rootfsBlobGCMaxPerPass, stubRootfsDeleter(&calls, errors.New("store unreachable")))
	require.Error(t, err)
	require.Zero(t, n)
	require.Len(t, calls, rootfsBlobGCMaxDeleteFailures, "the pass must stop after 3 consecutive failed deletes, leaving the rest for the next pass")

	// Every attempted blob is still DELETING (first failed attempt, not yet
	// at the retry limit); the untouched ones are still DELETE_PENDING.
	var deletingCount, pendingCount int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("status = ?", RootfsBlobStatusDeleting).Count(&deletingCount).Error)
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("status = ?", RootfsBlobStatusDeletePending).Count(&pendingCount).Error)
	require.EqualValues(t, rootfsBlobGCMaxDeleteFailures, deletingCount)
	require.EqualValues(t, len(keys)-rootfsBlobGCMaxDeleteFailures, pendingCount)
}

func TestReclaimRootfsBlobsDeletingTakesPriorityOverDeletePending(t *testing.T) {
	db := newRootfsBlobGCTestDB(t)
	ctx := context.Background()
	now := time.Now()
	due := now.Add(-time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/deleting-due", ObjectKey: "erofs/artifacts/x/deleting-due", Status: RootfsBlobStatusDeleting})
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", "meta/deleting-due").UpdateColumn("updated_at", due).Error)
	pastGrace := now.Add(-25 * time.Hour)
	createRootfsBlobRow(t, db, models.RootfsBlob{BlobKey: "meta/pending-due", ObjectKey: "erofs/artifacts/x/pending-due", Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pastGrace})

	var calls []string
	n, err := reclaimRootfsBlobs(ctx, db, now, 24*time.Hour, 1, stubRootfsDeleter(&calls, nil))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{"erofs/artifacts/x/deleting-due"}, calls, "with limit=1, a due DELETING retry must be served before a DELETE_PENDING claim")
}
