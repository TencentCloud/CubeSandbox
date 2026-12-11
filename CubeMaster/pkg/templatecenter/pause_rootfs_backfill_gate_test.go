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
)

// A pause binding not backfilled yet may pin an artifact without saying so
// in rootfs_artifact_id. Until this process has completed a backfill,
// cleanupArtifactFully and redo's shared check must treat every artifact as
// referenced, even one with zero rows in countArtifactReferencesTx.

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

	resetPauseRootfsBackfillGate(t) // starts pauseRootfsBackfillDone=false

	before := time.Now()
	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", templateID))
	require.Zero(t, notified, "must not finalize while the pause-pin backfill is incomplete")

	var artifact models.RootfsArtifact
	require.NoError(t, db.Where("artifact_id = ?", artifactID).First(&artifact).Error)
	require.Equal(t, ArtifactStatusReady, artifact.Status, "a reclaimed CLEANUP_PENDING row must revert to READY")
	require.InDelta(t, before.Add(defaultTemplateArtifactTTL).Unix(), artifact.GCDeadline, 5,
		"gc_deadline must be renewed as if the artifact were still referenced")

	var placementCount int64
	require.NoError(t, db.Model(&models.ArtifactNodePlacement{}).Where("artifact_id = ?", artifactID).Count(&placementCount).Error)
	require.EqualValues(t, 1, placementCount, "placement row must survive while cleanup is held back")

	// The backfill completes; a later cleanup pass can now finish.
	pauseRootfsBackfillDone.Store(true)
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

	resetPauseRootfsBackfillGate(t)
	pauseRootfsBackfillDone.Store(true) // phase 1 must see the gate open to proceed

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
		// error), but close the gate first: by the time phase 3 re-checks,
		// the backfill is no longer complete in this process's view.
		pauseRootfsBackfillDone.Store(false)
		return false, nil
	})

	require.NoError(t, cleanupArtifactFully(ctx, artifactID, "cubebox", ""))
	require.Zero(t, notified, "phase 3 must not finalize once the gate closed, even though phase 1 saw it open")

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

	resetPauseRootfsBackfillGate(t) // done=false

	shared, err := redoArtifactShared(ctx, artifactID, "")
	require.NoError(t, err)
	require.True(t, shared, "an artifact with zero counted references must still be treated as shared while the backfill is incomplete")

	pauseRootfsBackfillDone.Store(true)
	shared, err = redoArtifactShared(ctx, artifactID, "")
	require.NoError(t, err)
	require.False(t, shared, "once the backfill has completed, an unreferenced artifact is not shared")
}
