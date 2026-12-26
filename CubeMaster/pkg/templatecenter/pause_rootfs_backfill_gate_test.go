// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
)

// A pause binding whose rootfs_artifact_id is NULL may pin an artifact
// without naming it, so cleanupArtifactFully and redo's shared check must
// treat every artifact as referenced while such a binding exists, even one
// with zero rows in countArtifactReferencesTx. The gate reflects the current
// state, not whether a backfill ever completed: a NULL binding written after
// the first backfill (a pause whose spec read failed, or an older CubeMaster
// in a rolling upgrade) is protected the same way.

func TestCleanupArtifactFullyKeepsArtifactWhileBackfillIncomplete(t *testing.T) {
	db := newPauseReferenceTestDB(t)
	ctx := context.Background()
	const (
		artifactID = "rfs-gate-incomplete"
		templateID = "tpl-gate-incomplete"
	)
	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID: artifactID, TemplateSpecFingerprint: artifactID,
		Status: ArtifactStatusCleanupPending, GCDeadline: 1,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{TemplateID: templateID, ArtifactID: artifactID}).Error)
	require.NoError(t, db.Create(&models.ArtifactNodePlacement{
		ArtifactID: artifactID, NodeID: "node-gate", NodeIP: "10.0.0.1", InstanceType: "cubebox",
	}).Error)

	notified := 0
	oldNotify := requestTemplateCenterArtifactDelete
	requestTemplateCenterArtifactDelete = func(context.Context, string) error { notified++; return nil }
	t.Cleanup(func() { requestTemplateCenterArtifactDelete = oldNotify })

	// The placement's node-side destroy is irrelevant to this test (the
	// gate must short-circuit phase 1 before phase 2 ever dials a node);
	// stub it so a real cubelet lookup is never attempted either way.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(destroyArtifactOnNode, func(context.Context, string, string, *node.Node) (bool, error) {
		return false, nil
	})

	// A NULL pause binding exists: every artifact counts as referenced.
	createPauseBinding(t, db, "sb-null-gate", "snap-null-gate", pausesnap.StatusReady, nil)

	before := time.Now()
	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", templateID))
	require.Zero(t, notified, "must not finalize while a NULL pause binding exists")

	var artifact models.RootfsArtifact
	require.NoError(t, db.Where("artifact_id = ?", artifactID).First(&artifact).Error)
	require.Equal(t, ArtifactStatusReady, artifact.Status, "a reclaimed CLEANUP_PENDING row must revert to READY")
	require.InDelta(t, before.Add(defaultTemplateArtifactTTL).Unix(), artifact.GCDeadline, 5,
		"gc_deadline must be renewed as if the artifact were still referenced")

	var placementCount int64
	require.NoError(t, db.Model(&models.ArtifactNodePlacement{}).Where("artifact_id = ?", artifactID).Count(&placementCount).Error)
	require.EqualValues(t, 1, placementCount, "placement row must survive while cleanup is held back")

	// The NULL binding is resolved (backfilled to ""); a later cleanup pass
	// can now finish.
	require.NoError(t, db.Model(&models.PauseSnapshotRecord{}).
		Where("snapshot_id = ?", "snap-null-gate").
		Update("rootfs_artifact_id", "").Error)
	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", templateID))
	require.Equal(t, 1, notified)
}

// Phase 3 re-checks the gate on its own: the destroyArtifactOnNode stub closes
// it between phase 1 (which saw it open) and phase 3, which then must not
// delete placement rows or notify TC.
func TestCleanupArtifactFullyPhase3RechecksBackfillGate(t *testing.T) {
	db := newPauseReferenceTestDB(t)
	ctx := context.Background()
	const artifactID = "rfs-gate-phase3"

	// No NULL bindings exist: phase 1 proceeds.

	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID: artifactID, TemplateSpecFingerprint: artifactID, Status: ArtifactStatusReady,
	}).Error)
	require.NoError(t, db.Create(&models.ArtifactNodePlacement{
		ArtifactID: artifactID, NodeID: "node-phase3", NodeIP: "10.0.0.2", InstanceType: "cubebox",
	}).Error)

	notified := 0
	oldNotify := requestTemplateCenterArtifactDelete
	requestTemplateCenterArtifactDelete = func(context.Context, string) error { notified++; return nil }
	t.Cleanup(func() { requestTemplateCenterArtifactDelete = oldNotify })

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(destroyArtifactOnNode, func(context.Context, string, string, *node.Node) (bool, error) {
		// Report the node-side destroy as already done (not in use, no
		// error), but write a NULL pause binding first: by the time phase 3
		// re-checks, an unresolved binding exists that may pin the artifact.
		createPauseBinding(t, db, "sb-null-phase3", "snap-null-phase3", pausesnap.StatusReady, nil)
		return false, nil
	})

	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", ""))
	require.Zero(t, notified, "phase 3 must not finalize once a NULL pause binding exists, even though phase 1 saw none")

	var artifact models.RootfsArtifact
	require.NoError(t, db.Where("artifact_id = ?", artifactID).First(&artifact).Error)
	require.Equal(t, ArtifactStatusCleanupPending, artifact.Status, "row stays CLEANUP_PENDING for a later GC pass")

	var placementCount int64
	require.NoError(t, db.Model(&models.ArtifactNodePlacement{}).Where("artifact_id = ?", artifactID).Count(&placementCount).Error)
	require.EqualValues(t, 1, placementCount, "placement row must survive while phase 3 holds back")
}

func TestRedoArtifactSharedTreatsUnreferencedArtifactAsSharedWhileBackfillIncomplete(t *testing.T) {
	db := newPauseReferenceTestDB(t)
	ctx := context.Background()
	const artifactID = "rfs-gate-redo"
	require.NoError(t, db.Create(&models.RootfsArtifact{ArtifactID: artifactID, TemplateSpecFingerprint: artifactID, Status: ArtifactStatusReady}).Error)

	shared, err := redoArtifactShared(ctx, artifactID, "")
	require.NoError(t, err)
	require.False(t, shared, "an artifact with zero counted references is not shared while no NULL binding exists")

	// A NULL binding appears after the first backfill completed: the redo
	// path must still treat the artifact as shared.
	createPauseBinding(t, db, "sb-null-redo", "snap-null-redo", pausesnap.StatusReady, nil)
	shared, err = redoArtifactShared(ctx, artifactID, "")
	require.NoError(t, err)
	require.True(t, shared, "a NULL pause binding must keep every artifact treated as shared")

	// A DELETE_FAILED NULL binding belongs to a deleted sandbox and must not
	// hold the gate.
	require.NoError(t, db.Unscoped().Where("snapshot_id = ?", "snap-null-redo").
		Delete(&models.PauseSnapshotRecord{}).Error)
	createPauseBinding(t, db, "sb-delfail-redo", "snap-delfail-redo", pausesnap.StatusDeleteFailed, nil)
	shared, err = redoArtifactShared(ctx, artifactID, "")
	require.NoError(t, err)
	require.False(t, shared, "a DELETE_FAILED NULL binding must not keep the artifact shared")
}
