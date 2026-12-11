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

	// "" (no artifact) must not count toward any artifact. A NULL binding
	// (not yet backfilled) counts as a reference to every artifact, so a
	// delete or redo between backfills cannot reclaim one it may pin.
	createPauseBinding(t, db, "sb-null", "snap-null", pausesnap.StatusReady, nil)
	count, err = countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 5, count, "a NULL pause binding must keep every artifact referenced")
	count, err = countArtifactReferencesTx(ctx, db, "rfs-unreferenced", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, count, "a NULL pause binding keeps an artifact with zero other references referenced too")
	createPauseBinding(t, db, "sb-empty", "snap-empty", pausesnap.StatusReady, strRef(""))
	count, err = countArtifactReferencesTx(ctx, db, artifactID, "")
	require.NoError(t, err)
	require.EqualValues(t, 5, count)

	// Resolving the NULL binding to "" pins nothing; the count drops back.
	require.NoError(t, db.Model(&models.PauseSnapshotRecord{}).
		Where("snapshot_id = ?", "snap-null").Update("rootfs_artifact_id", "").Error)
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
