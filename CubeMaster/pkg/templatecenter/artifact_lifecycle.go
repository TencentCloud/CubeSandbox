// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/tcclient"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// requestTemplateCenterArtifactDelete asks CubeTemplateCenter to remove an
// artifact's data (S3 object, local/shared ext4 file) and its own copy of the
// row. This is a seam so tests can stub the network call.
//
// Boundary: CubeMaster never touches the filesystem or S3 for an artifact
// directly -- only TC, which wrote the data, is allowed to remove it (see
// CubeTemplateCenter/pkg/build/deleter.go). If this call fails (TC down,
// network error), the caller must leave the row CLEANUP_PENDING; TC's own
// reconciler sweeps CLEANUP_PENDING rows as a backstop, so nothing is
// permanently orphaned as long as the row survives.
var requestTemplateCenterArtifactDelete = func(ctx context.Context, artifactID string) error {
	endpoint := ""
	if cfg := config.GetConfig(); cfg != nil {
		endpoint = cfg.TemplateCenterAddr()
	}
	if endpoint == "" {
		return fmt.Errorf("template center endpoint is not configured")
	}
	callCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return tcclient.NewClient(endpoint).DeleteArtifact(callCtx, artifactID)
}

// countArtifactReferencesTx counts live references to artifactID: replicas,
// in-flight jobs (PENDING/RUNNING/BUILT), definitions, snapshots, and pause
// bindings. Rows of excludeTemplateID are ignored. BUILT counts because
// registration and distribution are still pending.
func countArtifactReferencesTx(ctx context.Context, tx *gorm.DB, artifactID, excludeTemplateID string) (int64, error) {
	_ = ctx
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return 0, nil
	}
	if strings.ContainsAny(artifactID, "%_") {
		return 0, errors.New("artifact id contains SQL wildcard characters")
	}
	excludeTemplateID = strings.TrimSpace(excludeTemplateID)

	// A cleanup tombstone (cleanup_required, template record already gone) only
	// tracks node-side data for the orphan sweep; it no longer owns the artifact.
	var replicaCount int64
	q := tx.Table(constants.TemplateReplicaTableName+" AS r").Where("r.artifact_id = ?", artifactID).
		Where("NOT (r.cleanup_required = ? AND NOT EXISTS (SELECT 1 FROM "+constants.TemplateDefinitionTableName+
			" d WHERE d.template_id = r.template_id AND d.deleted_at IS NULL) AND NOT EXISTS (SELECT 1 FROM "+
			constants.SnapshotTableName+" s WHERE s.snapshot_id = r.template_id AND s.deleted_at IS NULL))", true)
	if excludeTemplateID != "" {
		q = q.Where("r.template_id <> ?", excludeTemplateID)
	}
	if err := q.Count(&replicaCount).Error; err != nil {
		return 0, err
	}

	var jobCount int64
	jq := tx.Table(constants.TemplateImageJobTableName).
		Where("artifact_id = ? AND status IN ?", artifactID,
			[]string{JobStatusPending, JobStatusRunning, JobStatusBuilt})
	if excludeTemplateID != "" {
		jq = jq.Where("template_id <> ?", excludeTemplateID)
	}
	if err := jq.Count(&jobCount).Error; err != nil {
		return 0, err
	}

	var defCount int64
	dq := tx.Table(constants.TemplateDefinitionTableName).
		Where("rootfs_artifact_id = ?", artifactID)
	if excludeTemplateID != "" {
		dq = dq.Where("template_id <> ?", excludeTemplateID)
	}
	if err := dq.Count(&defCount).Error; err != nil {
		return 0, err
	}

	// Keep tombstones and failed/deleting snapshots referenced until their
	// physical cleanup finishes and metadata is removed. Tombstones can
	// still have live runtime bindings. A locking read also avoids a stale
	// MySQL repeatable-read snapshot when a creator committed while we waited
	// for the artifact row lock.
	var snapshots []struct{ SnapshotID string }
	sq := tx.Table(constants.SnapshotTableName).
		Select("snapshot_id").Where("rootfs_artifact_id = ? AND deleted_at IS NULL", artifactID).
		Clauses(clause.Locking{Strength: "UPDATE"})
	if err := sq.Find(&snapshots).Error; err != nil {
		return 0, err
	}

	// A paused sandbox only resumes on the exact rootfs its memory snapshot
	// was taken on, so its binding keeps the artifact until Resume or Delete
	// removes it. DELETE_FAILED bindings belong to deleted sandboxes.
	var pauseCount int64
	if err := tx.Table(constants.PauseSnapshotTableName).
		Where("rootfs_artifact_id = ? AND status <> ?", artifactID, pausesnap.StatusDeleteFailed).
		Count(&pauseCount).Error; err != nil {
		return 0, err
	}
	// A NULL binding may pin any artifact without naming it: it predates the
	// column, was written by an older CubeMaster during a rolling upgrade, or
	// by a pause whose spec read failed. While one exists, every artifact
	// counts as referenced, so a delete or redo between backfills cannot
	// reclaim the rootfs a paused sandbox still needs. DELETE_FAILED rows
	// belong to deleted sandboxes and are not NULL bindings in waiting.
	var unpinnedCount int64
	if err := tx.Table(constants.PauseSnapshotTableName).
		Where("rootfs_artifact_id IS NULL AND status <> ?", pausesnap.StatusDeleteFailed).
		Count(&unpinnedCount).Error; err != nil {
		return 0, err
	}
	if unpinnedCount > 0 {
		// Not a count: report "referenced" so phase 1 keeps the artifact and
		// phase 3 does not finalize, with the same keep/renew treatment as an
		// ordinary live reference.
		return replicaCount + jobCount + defCount + int64(len(snapshots)) + pauseCount + unpinnedCount, nil
	}
	return replicaCount + jobCount + defCount + int64(len(snapshots)) + pauseCount, nil
}

// cleanupArtifactFully implements the three-phase last-owner-cleanup for one
// artifact, shared by online template deletion, fresh-build failure cleanup,
// and the orphan GC:
//
//	Phase 1 (short TX, artifact row FOR UPDATE): drop excludeTemplateID's
//	  replica bindings for this artifact, count remaining references (a NULL
//	  pause binding counts as a reference to every artifact); if any remain,
//	  keep the artifact. Otherwise snapshot the placement nodes and mark the
//	  row CLEANUP_PENDING.
//	Phase 2 (no lock, no TX, idempotent): destroy the ext4 files on every
//	  placement node.
//	Phase 3 (short TX, FOR UPDATE): only if node-side physical deletes
//	  succeeded, re-check that references are still zero, the backfill has
//	  completed, and status is still CLEANUP_PENDING, then remove the
//	  master-local ext4 under the row lock before deleting placement rows and
//	  the artifact row; if it was re-referenced meanwhile, leave status as-is
//	  and return so Phase 1 / claimRootfsArtifactForBuild can converge it.
//
// Partial physical failures (a node still running a sandbox, transient RPC
// errors) leave the row in CLEANUP_PENDING and return nil so template deletion
// proceeds; the GC converges later. Only hard DB errors are returned.
func cleanupArtifactFully(ctx context.Context, artifactID, instanceType, excludeTemplateID string) error {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return nil
	}
	logger := log.G(ctx).WithFields(map[string]any{"artifact_id": artifactID})

	// ── Phase 1 ──────────────────────────────────────────────────────────────
	var (
		proceed              bool
		nodes                []models.ArtifactNodePlacement
		cubestorSharedImage  bool
		cubestorInstanceType string
	)
	if err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var artifact models.RootfsArtifact
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Table(constants.RootfsArtifactTableName).
			Where("artifact_id = ?", artifactID).First(&artifact).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil // already gone
		}
		if err != nil {
			return err
		}
		if excludeTemplateID != "" {
			// Flagged rows are kept: they are the only record that a node may
			// still hold this template's data awaiting confirmed cleanup.
			if err := tx.Unscoped().Table(constants.TemplateReplicaTableName).
				Where("template_id = ? AND artifact_id = ? AND cleanup_required = ?", excludeTemplateID, artifactID, false).
				Delete(&models.TemplateReplica{}).Error; err != nil {
				return err
			}
		}
		remaining, err := countArtifactReferencesTx(ctx, tx, artifactID, excludeTemplateID)
		if err != nil {
			return err
		}
		if remaining > 0 {
			// Still referenced by another template/job or pause binding, or
			// a NULL pause binding may pin it without naming it: keep it,
			// renew the GC TTL, and revert a stale CLEANUP_PENDING back to
			// READY so a re-referenced artifact becomes reusable again.
			updates := map[string]any{"gc_deadline": time.Now().Add(defaultTemplateArtifactTTL).Unix()}
			if artifact.Status == ArtifactStatusCleanupPending {
				updates["status"] = ArtifactStatusReady
			}
			return tx.Table(constants.RootfsArtifactTableName).
				Where("artifact_id = ?", artifactID).Updates(updates).Error
		}
		nodes, err = listArtifactNodePlacementsTx(tx, artifactID)
		if err != nil {
			return err
		}
		cubestorSharedImage, cubestorInstanceType = sharedImageCleanupInfo(artifact.GeneratedRequestJSON)
		if err := tx.Table(constants.RootfsArtifactTableName).
			Where("artifact_id = ?", artifactID).
			Update("status", ArtifactStatusCleanupPending).Error; err != nil {
			return err
		}
		proceed = true
		return nil
	}); err != nil {
		return err
	}
	if !proceed {
		return nil
	}

	// ── Phase 2 (no lock) ──────────────────────────────────────────────────────
	allPhysicalOK := true
	var deferredNodeIDs []string
	var deferCubestorShared bool
	cleanupInstType := strings.TrimSpace(instanceType)
	if cleanupInstType == "" {
		cleanupInstType = cubestorInstanceType
	}
	if cleanupInstType == "" {
		cleanupInstType = "cubebox"
	}
	phase2Now := time.Now()
	for i := range nodes {
		if isCubestorSharedPlacement(&nodes[i]) {
			continue
		}
		// Deferred rows are owned by the GC retry step, not re-attempted here.
		// A node absent past the grace period joins them so this artifact can
		// still finalise and release its pin instead of retrying forever.
		if nodes[i].DeferredAt > 0 {
			deferredNodeIDs = append(deferredNodeIDs, nodes[i].NodeID)
			logger.Infof("artifact cleanup: node %s already deferred, GC will retry it", nodes[i].NodeID)
			continue
		}
		if since, unreachable := placementNodeUnreachableLongEnough(&nodes[i], phase2Now); unreachable {
			deferredNodeIDs = append(deferredNodeIDs, nodes[i].NodeID)
			logger.Warnf("artifact cleanup: node %s unreachable past grace (since=%s unreachable_for=%s), node-side destroy deferred",
				nodes[i].NodeID, since.UTC().Format(time.RFC3339), phase2Now.Sub(since).Round(time.Second))
			continue
		}
		target := placementToNode(&nodes[i])
		if target == nil {
			// Can't resolve an address: treat as not-yet-cleaned so GC retries
			// rather than dropping the placement record and leaking the files.
			allPhysicalOK = false
			logger.Warnf("artifact cleanup: cannot resolve address for placement node %s", nodes[i].NodeID)
			continue
		}
		nodeType := instanceType
		if nodeType == "" {
			// GC has no caller type; the placement records where the files were written.
			nodeType = nodes[i].InstanceType
		}
		inUse, err := destroyArtifactOnNode(ctx, artifactID, nodeType, target)
		if inUse {
			allPhysicalOK = false
			logger.Infof("artifact cleanup deferred: node %s still uses artifact, GC will retry", target.ID())
			continue
		}
		if err != nil {
			allPhysicalOK = false
			logger.Warnf("artifact cleanup: destroy on node %s failed: %v", target.ID(), err)
		}
	}
	if cubestorSharedImage {
		switch cleanupCubestorSharedImage(ctx, artifactID, cleanupInstType) {
		case cubestorCleanupRetry:
			allPhysicalOK = false
		case cubestorCleanupNoCubestorNode:
			deferCubestorShared = true
			deferredNodeIDs = append(deferredNodeIDs, cubestorSharedPlacementNodeID)
		}
	}
	if !allPhysicalOK {
		// Keep the row in CLEANUP_PENDING; GC retries after sandboxes exit.
		return nil
	}

	// ── Phase 3 ──────────────────────────────────────────────────────────────
	// CubeMaster no longer removes the ext4 file or the artifact row itself
	// here: only CubeTemplateCenter (which wrote the S3 object and the local
	// file) is allowed to do that (see requestTemplateCenterArtifactDelete).
	// Doing it here used to hard-delete the row in the SAME transaction that
	// removed the local file WITHOUT ever telling TC to delete the S3
	// object, so the S3 object leaked forever: there was no CLEANUP_PENDING
	// row left for TC's reconciler backstop to sweep. Phase 3 now only drops
	// Master's own bookkeeping (placement rows) and leaves the artifact row
	// as CLEANUP_PENDING for the notify-then-backstop flow below.
	var finalized bool
	if err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var artifact models.RootfsArtifact
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Table(constants.RootfsArtifactTableName).
			Where("artifact_id = ?", artifactID).First(&artifact).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// Re-check with the SAME exclusion as phase 1. The deleted template's own
		// definition/replica rows are still present here (metadata cleanup runs
		// after artifact cleanup), so a phase-1-consistent exclusion is required
		// to avoid counting the very template we are deleting as a live owner.
		remaining, err := countArtifactReferencesTx(ctx, tx, artifactID, excludeTemplateID)
		if err != nil {
			return err
		}
		// Only finalise deletion when (a) nothing else references the artifact
		// and (b) no concurrent build resurrected the row. Any re-reference that
		// appeared during the lock-free physical phase necessarily went through
		// claimRootfsArtifactForBuild, which flips the status to BUILDING and
		// rebuilds the physical files; in that case we must NOT delete and must
		// NOT clobber that build's status (reverting to READY would expose a row
		// pointing at the files we just deleted). Back off and let the build /
		// GC converge.
		//
		// The reference count includes NULL pause bindings, so a pause whose
		// pin is not resolvable yet keeps the artifact CLEANUP_PENDING here
		// just as it did in phase 1.
		if remaining > 0 || artifact.Status != ArtifactStatusCleanupPending {
			return nil
		}
		nowUnix := time.Now().Unix()
		if deferCubestorShared {
			if err := ensureDeferredCubestorPlacementTx(tx, artifactID, cleanupInstType, nowUnix); err != nil {
				return err
			}
		}
		if err := markArtifactNodePlacementsDeferredTx(tx, artifactID, deferredNodeIDs, nowUnix); err != nil {
			return err
		}
		if err := deleteArtifactNodePlacementsTx(tx, artifactID, deferredNodeIDs); err != nil {
			return err
		}
		finalized = true
		return nil
	}); err != nil {
		return err
	}
	if !finalized {
		return nil
	}
	notifyTemplateCenterArtifactDelete(ctx, artifactID)
	return nil
}

type cubestorCleanupOutcome int

const (
	cubestorCleanupDone cubestorCleanupOutcome = iota
	cubestorCleanupRetry
	cubestorCleanupNoCubestorNode
)

// cleanupCubestorSharedImage runs two-pass cluster cleanup for a shared
// Cubestor ext4 image volume:
//   - Pass 1: check inUse and detach local NBD on every healthy node.
//   - Pass 2: once every node passed Pass 1, delete the shared baseline and
//     local overlay on every healthy node (idempotent), requiring at least one
//     Cubestor-enabled node to confirm execution.
func cleanupCubestorSharedImage(ctx context.Context, artifactID, instanceType string) cubestorCleanupOutcome {
	logger := log.G(ctx).WithFields(map[string]any{"artifact_id": artifactID})
	cleanupInstType := strings.TrimSpace(instanceType)
	if cleanupInstType == "" {
		cleanupInstType = "cubebox"
	}
	var cubestorTargets []*node.Node
	seen := make(map[string]struct{})
	pass1OK := true
	for _, target := range cubestorCleanupNodes(cleanupInstType) {
		if target == nil {
			continue
		}
		if _, dup := seen[target.ID()]; dup {
			continue
		}
		seen[target.ID()] = struct{}{}
		cubestorTargets = append(cubestorTargets, target)
		inUse, _, err := destroyCubestorImageOnNode(ctx, artifactID, cleanupInstType, target, true)
		if inUse {
			pass1OK = false
			logger.Infof("artifact cleanup retry: cubestor node %s still uses artifact, GC will retry", target.ID())
			continue
		}
		if err != nil {
			pass1OK = false
			logger.Warnf("artifact cleanup: cubestor deactivate on node %s failed: %v", target.ID(), err)
		}
	}
	if len(cubestorTargets) == 0 {
		logger.Warnf("artifact cleanup deferred: no healthy cubestor nodes available for %s, deferred GC will retry", artifactID)
		return cubestorCleanupNoCubestorNode
	}
	if !pass1OK {
		return cubestorCleanupRetry
	}
	pass2OK := true
	executedCount := 0
	for _, target := range cubestorTargets {
		inUse, executed, err := destroyCubestorImageOnNode(ctx, artifactID, cleanupInstType, target, false)
		if inUse {
			pass2OK = false
			logger.Infof("artifact cleanup retry: cubestor node %s still uses artifact, GC will retry", target.ID())
			continue
		}
		if err != nil {
			pass2OK = false
			logger.Warnf("artifact cleanup: cubestor delete on node %s failed: %v", target.ID(), err)
			continue
		}
		if executed {
			executedCount++
		}
	}
	if !pass2OK {
		return cubestorCleanupRetry
	}
	if executedCount == 0 {
		logger.Warnf("artifact cleanup deferred: no healthy cubestor-enabled node executed delete for %s, deferred GC will retry", artifactID)
		return cubestorCleanupNoCubestorNode
	}
	return cubestorCleanupDone
}

// notifyTemplateCenterArtifactDelete is the post-finalize step of
// cleanupArtifactFully: exactly one requestTemplateCenterArtifactDelete call
// per finalized artifact, and only after phase 3 committed. A notify failure
// is swallowed on purpose — the row stays CLEANUP_PENDING and TC's reconciler
// backstop-sweeps it later, so template deletion must not fail over it.
func notifyTemplateCenterArtifactDelete(ctx context.Context, artifactID string) {
	if err := requestTemplateCenterArtifactDelete(ctx, artifactID); err != nil {
		log.G(ctx).WithFields(map[string]any{"artifact_id": artifactID}).
			Warnf("artifact cleanup: notify templatecenter to delete artifact failed (row stays CLEANUP_PENDING, TC reconciler will retry): %v", err)
	}
}

// placementToNode resolves a placement row to a node, preferring the live
// address by node id (the recorded ip may be stale after re-registration).
func placementToNode(p *models.ArtifactNodePlacement) *node.Node {
	if p == nil {
		return nil
	}
	nodeID := strings.TrimSpace(p.NodeID)
	nodeIP := strings.TrimSpace(p.NodeIP)
	if nodeID != "" {
		if cached, ok := localcache.GetNode(nodeID); ok && cached != nil && strings.TrimSpace(cached.HostIP()) != "" {
			nodeIP = strings.TrimSpace(cached.HostIP())
		}
	}
	if nodeIP == "" {
		return nil
	}
	return &node.Node{InsID: nodeID, IP: nodeIP}
}
