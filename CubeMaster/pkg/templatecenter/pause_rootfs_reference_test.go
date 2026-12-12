// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"gorm.io/gorm"
)

func newPauseReferenceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newMigrateSharedStoreTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&models.SnapshotRecord{}, &models.TemplateReplica{}, &models.TemplateImageJob{},
		&models.ArtifactNodePlacement{}, &models.SnapshotRuntimeActive{}, &models.PauseSnapshotRecord{},
		&models.RootfsBlob{}, &models.RootfsArtifactBlob{},
	))
	return db
}

func createPauseBinding(t *testing.T, db *gorm.DB, sandboxID, snapshotID, status string, pin *string) {
	t.Helper()
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID:        sandboxID,
		SnapshotID:       snapshotID,
		NodeID:           "node-1",
		Status:           status,
		Backend:          "xfs",
		RootfsArtifactID: pin,
	}).Error)
}

func strRef(s string) *string { return &s }

func TestCountArtifactReferencesTxCountsPauseBindings(t *testing.T) {
	db := newPauseReferenceTestDB(t)
	ctx := context.Background()
	const artifactID = "rfs-pause-ref"

	createPauseBinding(t, db, "sb-ready", "snap-ready", pausesnap.StatusReady, strRef(artifactID))
	createPauseBinding(t, db, "sb-failed", "snap-failed", pausesnap.StatusFailed, strRef(artifactID))
	createPauseBinding(t, db, "sb-creating", "snap-creating", pausesnap.StatusCreating, strRef(artifactID))
	createPauseBinding(t, db, "sb-resuming", "snap-resuming", pausesnap.StatusResuming, strRef(artifactID))

	count, err := countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 4, count)

	// DELETE_FAILED belongs to a deleted sandbox: must not count.
	createPauseBinding(t, db, "sb-delfail", "snap-delfail", pausesnap.StatusDeleteFailed, strRef(artifactID))
	count, err = countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 4, count, "DELETE_FAILED pause bindings must not keep the artifact referenced")

	// NULL (not yet backfilled) and "" (no artifact) must not count toward
	// any artifact.
	createPauseBinding(t, db, "sb-null", "snap-null", pausesnap.StatusReady, nil)
	createPauseBinding(t, db, "sb-empty", "snap-empty", pausesnap.StatusReady, strRef(""))
	count, err = countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 4, count)

	// A binding pinned to a different artifact must not count either.
	createPauseBinding(t, db, "sb-other", "snap-other", pausesnap.StatusReady, strRef("rfs-other"))
	count, err = countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 4, count)
	count, err = countArtifactReferencesTx(ctx, db, "rfs-other", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

// A paused sandbox only resumes on the exact rootfs its memory snapshot was
// taken on, so cleanupArtifactFully must keep an artifact alive while a pause
// binding still pins it -- even when every other reference is gone -- and
// finish the cleanup once the binding is removed.
func TestCleanupArtifactFullyRetainsArtifactPinnedByPauseBinding(t *testing.T) {
	db := newPauseReferenceTestDB(t)
	ctx := context.Background()
	const artifactID = "rfs-pause-pin-cleanup"

	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID: artifactID, TemplateSpecFingerprint: artifactID, Status: ArtifactStatusCleanupPending,
	}).Error)
	createPauseBinding(t, db, "sb-pin", "snap-pin", pausesnap.StatusReady, strRef(artifactID))

	notified := 0
	oldNotify := requestTemplateCenterArtifactDelete
	requestTemplateCenterArtifactDelete = func(context.Context, string) error { notified++; return nil }
	t.Cleanup(func() { requestTemplateCenterArtifactDelete = oldNotify })

	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", ""))
	require.Zero(t, notified, "artifact must not be deleted while a pause binding still pins it")

	var artifact models.RootfsArtifact
	require.NoError(t, db.Where("artifact_id = ?", artifactID).First(&artifact).Error)
	require.Equal(t, ArtifactStatusReady, artifact.Status, "a reclaimed CLEANUP_PENDING row must revert to READY while referenced")

	// Remove the pinning binding; cleanup can now finish.
	require.NoError(t, db.Unscoped().Where("snapshot_id = ?", "snap-pin").Delete(&models.PauseSnapshotRecord{}).Error)
	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", ""))
	require.Equal(t, 1, notified)
}

// Blob GC coordinates with the pause pin through cleanupArtifactFully: phase 3
// releases an EROFS artifact's blob links only when it finalizes, so a pinned
// artifact's blobs stay AVAILABLE and linked. Once the pin is gone, finalizing
// releases them: a blob only this artifact linked waits for deletion, a blob
// another artifact still links stays AVAILABLE.
func TestCleanupArtifactFullyKeepsPinnedArtifactBlobsAvailable(t *testing.T) {
	db := newPauseReferenceTestDB(t)
	ctx := context.Background()
	const (
		artifactID = "rfs-pause-pin-blobs"
		otherID    = "rfs-pause-pin-blobs-other"
		ownBlob    = "meta/" + artifactID
		sharedBlob = "layer/erofs-utils-1.9.4-abc123/sha256:shared"
	)
	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID: artifactID, TemplateSpecFingerprint: artifactID, Status: ArtifactStatusCleanupPending,
	}).Error)
	for _, key := range []string{ownBlob, sharedBlob} {
		require.NoError(t, db.Create(&models.RootfsBlob{BlobKey: key, Status: RootfsBlobStatusAvailable}).Error)
	}
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{ArtifactID: artifactID, BlobIndex: 0, Role: "meta", BlobKey: ownBlob}).Error)
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{ArtifactID: artifactID, BlobIndex: 1, Role: "layer", BlobKey: sharedBlob}).Error)
	require.NoError(t, db.Create(&models.RootfsArtifactBlob{ArtifactID: otherID, BlobIndex: 1, Role: "layer", BlobKey: sharedBlob}).Error)
	createPauseBinding(t, db, "sb-pin-blobs", "snap-pin-blobs", pausesnap.StatusReady, strRef(artifactID))

	oldNotify := requestTemplateCenterArtifactDelete
	requestTemplateCenterArtifactDelete = func(context.Context, string) error { return nil }
	t.Cleanup(func() { requestTemplateCenterArtifactDelete = oldNotify })

	blobStatus := func(key string) string {
		var b models.RootfsBlob
		require.NoError(t, db.Where("blob_key = ?", key).First(&b).Error)
		return b.Status
	}
	links := func(id string) int64 {
		var n int64
		require.NoError(t, db.Model(&models.RootfsArtifactBlob{}).Where("artifact_id = ?", id).Count(&n).Error)
		return n
	}

	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", ""))
	require.EqualValues(t, 2, links(artifactID), "a pinned artifact keeps its blob links")
	require.Equal(t, RootfsBlobStatusAvailable, blobStatus(ownBlob), "a pinned artifact's blob must not wait for deletion")
	require.Equal(t, RootfsBlobStatusAvailable, blobStatus(sharedBlob))

	require.NoError(t, db.Unscoped().Where("snapshot_id = ?", "snap-pin-blobs").Delete(&models.PauseSnapshotRecord{}).Error)
	require.NoError(t, db.Model(&models.RootfsArtifact{}).Where("artifact_id = ?", artifactID).
		Update("status", ArtifactStatusCleanupPending).Error)
	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", ""))
	require.Zero(t, links(artifactID), "finalizing releases the artifact's blob links")
	require.Equal(t, RootfsBlobStatusDeletePending, blobStatus(ownBlob))
	require.Equal(t, RootfsBlobStatusAvailable, blobStatus(sharedBlob), "a blob another artifact links stays available")
	require.EqualValues(t, 1, links(otherID))
}
