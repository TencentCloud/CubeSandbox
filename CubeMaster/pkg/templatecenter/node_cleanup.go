// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// NodeCleanupResult summarizes the metadata removed for one deleted node.
type NodeCleanupResult struct {
	NodeID                    string `json:"node_id"`
	ReplicasDeleted           int64  `json:"replicas_deleted"`
	TemplatesRefreshed        int    `json:"templates_refreshed"`
	PlacementsDeleted         int64  `json:"placements_deleted"`
	JobsFailed                int64  `json:"jobs_failed"`
	LocalSnapshotsFailed      int64  `json:"local_snapshots_failed"`
	ForceSandboxesDestroyed   int    `json:"force_sandboxes_destroyed"`
	ForcePauseBindingsDeleted int    `json:"force_pause_bindings_deleted"`
}

// nodeInClusterView reports whether the node is still part of the loaded
// cluster view. Before the view is loaded every node is treated as present.
func nodeInClusterView(nodeID, nodeIP string) bool {
	if !localcache.IsNodeViewReady() {
		return true
	}
	if id := strings.TrimSpace(nodeID); id != "" {
		n, ok := localcache.GetNode(id)
		return ok && n != nil
	}
	if ip := strings.TrimSpace(nodeIP); ip != "" {
		_, ok := localcache.GetNodesByIp(ip)
		return ok
	}
	return true
}

// CountUploadingSnapshotsByNode counts shared snapshots originating from nodeID
// whose background publish/upload has not reached a terminal state yet.
func CountUploadingSnapshotsByNode(ctx context.Context, nodeID string) (int64, error) {
	if !isReady() {
		return 0, ErrTemplateStoreNotInitialized
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return 0, nil
	}
	var count int64
	if err := store.db.WithContext(ctx).Table(constants.SnapshotTableName).
		Where("origin_node_id = ? AND status IN ? AND remote_status IN ? AND deleted_at IS NULL",
			nodeID,
			[]string{StatusReady, StatusCreating},
			[]string{constants.RemoteStatusPending, constants.RemoteStatusInProgress}).
		Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

// CountActiveSnapshotRuntimeRefsByNode counts runtime active bindings pinned to
// nodeID, including create_pending reservations.
func CountActiveSnapshotRuntimeRefsByNode(ctx context.Context, nodeID string) (int64, error) {
	if !isReady() {
		return 0, ErrTemplateStoreNotInitialized
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return 0, nil
	}
	var count int64
	if err := store.db.WithContext(ctx).Table(constants.SnapshotRuntimeActiveTableName).
		Where("node_id = ?", nodeID).
		Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

// ReleaseSnapshotRuntimeRefsByNode releases every active binding on nodeID and
// records the release in the history table.
func ReleaseSnapshotRuntimeRefsByNode(ctx context.Context, nodeID, reason string) (int, error) {
	if !isReady() {
		return 0, ErrTemplateStoreNotInitialized
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return 0, nil
	}
	now := time.Now()
	released := 0
	snapshotIDs := make(map[string]struct{})
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var items []models.SnapshotRuntimeActive
		if err := tx.Table(constants.SnapshotRuntimeActiveTableName).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("node_id = ?", nodeID).
			Find(&items).Error; err != nil {
			return err
		}
		for _, item := range items {
			if err := detachObservedSnapshotRuntimeBindingTx(tx, item, reason, now); err != nil {
				return err
			}
			released++
			if id := strings.TrimSpace(item.SnapshotID); id != "" {
				snapshotIDs[id] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		return released, err
	}
	for id := range snapshotIDs {
		maybeFinalizeTombstone(ctx, id)
	}
	return released, nil
}

// CleanupDeletedNode removes node-bound replica metadata, artifact placements,
// in-flight build jobs and origin-local snapshots, then recomputes affected
// template statuses. Shared-storage package metadata rows are preserved (and
// re-anchored to a live compatible node when possible). Safe to retry.
func CleanupDeletedNode(ctx context.Context, nodeID string) (*NodeCleanupResult, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, errors.New("node_id is required")
	}
	res := &NodeCleanupResult{NodeID: nodeID}

	var rows []models.TemplateReplica
	if err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("node_id = ? AND deleted_at IS NULL", nodeID).
		Order("template_id asc, id asc").
		Find(&rows).Error; err != nil {
		return res, err
	}

	var cleanupErr error
	for i := range rows {
		row := rows[i]
		templateID := strings.TrimSpace(row.TemplateID)
		if templateID == "" {
			deleted, err := deleteNodeCleanupReplicaRow(ctx, row.ID)
			if err != nil {
				return res, err
			}
			if deleted {
				res.ReplicasDeleted++
			}
			continue
		}

		rec, err := getSnapshotRecord(ctx, templateID)
		if err == nil && rec != nil {
			keep, keepErr := keepSnapshotReplicaRow(ctx, rec, row)
			if keepErr != nil {
				return res, keepErr
			}
			if keep {
				continue
			}
			deleted, err := deleteNodeCleanupReplicaRow(ctx, row.ID)
			if err != nil {
				return res, err
			}
			if deleted {
				res.ReplicasDeleted++
			}
			continue
		}
		if err != nil && !errors.Is(err, ErrSnapshotNotFound) {
			return res, err
		}

		def, err := GetDefinition(ctx, templateID)
		if err != nil {
			if errors.Is(err, ErrTemplateNotFound) {
				deleted, err := deleteNodeCleanupReplicaRow(ctx, row.ID)
				if err != nil {
					return res, err
				}
				if deleted {
					res.ReplicasDeleted++
				}
				continue
			}
			return res, err
		}

		if constants.IsSharedRemoteBackend(def.StorageBackend) &&
			row.Status == ReplicaStatusReady && !row.CleanupRequired {
			moved, err := reanchorSharedTemplateReplica(ctx, templateID, def, row, nodeID)
			if err != nil {
				return res, err
			}
			if moved {
				if err := refreshTemplateAfterNodeRemoval(ctx, templateID, res); err != nil {
					cleanupErr = errors.Join(cleanupErr, err)
				}
			}
			continue
		}

		// Delete the replica row and refresh the template status atomically so a
		// later placement/job/snapshot failure cannot strand the template READY
		// with zero replicas.
		if err := deleteTemplateReplicaAndRefresh(ctx, nodeID, templateID, row.ID, res); err != nil {
			return res, err
		}
	}

	placements := store.db.WithContext(ctx).
		Where("node_id = ?", nodeID).
		Delete(&models.ArtifactNodePlacement{})
	if placements.Error != nil {
		return res, placements.Error
	}
	res.PlacementsDeleted = placements.RowsAffected

	jobs := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("node_id = ? AND status IN ?", nodeID, []string{JobStatusPending, JobStatusRunning}).
		Updates(map[string]any{
			"status":        JobStatusFailed,
			"error_message": "node deleted",
			"updated_at":    time.Now(),
		})
	if jobs.Error != nil {
		return res, jobs.Error
	}
	res.JobsFailed = jobs.RowsAffected

	failedSnapshots, err := failSnapshotsLosingOriginNode(ctx, nodeID)
	if err != nil {
		return res, err
	}
	res.LocalSnapshotsFailed = failedSnapshots

	return res, cleanupErr
}

// deleteTemplateReplicaAndRefresh hard-deletes the node's replica row and
// converges the template definition status in one transaction.
func deleteTemplateReplicaAndRefresh(ctx context.Context, nodeID, templateID string, rowID uint, res *NodeCleanupResult) error {
	var remaining []ReplicaStatus
	var refreshed bool
	var deleted int64
	err := withTemplateWriteLock(templateID, func() error {
		return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			del := tx.Unscoped().Table(constants.TemplateReplicaTableName).
				Where("id = ? AND node_id = ? AND template_id = ?", rowID, nodeID, templateID).
				Delete(&models.TemplateReplica{})
			if del.Error != nil {
				return del.Error
			}
			if del.RowsAffected > 0 {
				deleted = del.RowsAffected
			}

			def, err := lockTemplateDefinitionTx(tx, templateID)
			if err != nil {
				if errors.Is(err, ErrTemplateNotFound) {
					return nil
				}
				return err
			}
			if def.Status != StatusReady && def.Status != StatusPartiallyReady {
				return nil
			}

			var rows []models.TemplateReplica
			if err := tx.Table(constants.TemplateReplicaTableName).
				Where("template_id = ? AND deleted_at IS NULL", templateID).
				Order("node_id asc").
				Find(&rows).Error; err != nil {
				return err
			}
			remaining = make([]ReplicaStatus, 0, len(rows))
			for _, row := range rows {
				remaining = append(remaining, replicaModelToStatus(row))
			}
			status, lastError := summarizeStatus(remaining)
			if len(remaining) == 0 {
				status = StatusFailed
				lastError = "no ready replicas remaining after node removal"
			}
			update := tx.Table(constants.TemplateDefinitionTableName).
				Where("template_id = ? AND deleted_at IS NULL", templateID).
				Updates(map[string]any{
					"status":     status,
					"last_error": lastError,
					"updated_at": time.Now(),
				})
			if update.Error != nil {
				return update.Error
			}
			refreshed = true
			return nil
		})
	})
	if err != nil {
		return err
	}
	res.ReplicasDeleted += deleted
	invalidateTemplateCaches(templateID)
	if len(remaining) > 0 {
		setTemplateLocalityCache(templateID, remaining)
		registerReadyTemplateReplicas(templateID, remaining)
	}
	if refreshed {
		res.TemplatesRefreshed++
	}
	return nil
}

func deleteNodeCleanupReplicaRow(ctx context.Context, id uint) (bool, error) {
	result := store.db.WithContext(ctx).Unscoped().
		Where("id = ?", id).
		Delete(&models.TemplateReplica{})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// keepSnapshotReplicaRow reports whether a snapshot replica row on the deleted
// node must be preserved as shared package metadata. Only a READY snapshot
// that is cross-node restorable keeps one metadata anchor row; failed/tombstone
// snapshots and duplicate rows are always removed.
func keepSnapshotReplicaRow(ctx context.Context, rec *models.SnapshotRecord, row models.TemplateReplica) (bool, error) {
	if rec == nil || !strings.EqualFold(strings.TrimSpace(rec.Status), StatusReady) ||
		row.Status != ReplicaStatusReady || row.CleanupRequired {
		return false, nil
	}
	if !restoreplace.CanCrossNode(rec.Backend, rec.RemoteStatus) {
		return false, nil
	}
	var others int64
	if err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND id <> ? AND status = ? AND cleanup_required = ? AND deleted_at IS NULL",
			rec.SnapshotID, row.ID, ReplicaStatusReady, false).
		Count(&others).Error; err != nil {
		return false, err
	}
	return others == 0, nil
}

func reanchorSharedTemplateReplica(ctx context.Context, templateID string, def *models.TemplateDefinition, row models.TemplateReplica, deletedNodeID string) (bool, error) {
	var moved bool
	err := withTemplateWriteLock(templateID, func() error {
		anchor := findSharedTemplateAnchor(templateID, def, row, deletedNodeID)
		if anchor == nil {
			return nil
		}
		return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var current models.TemplateReplica
			if err := tx.Table(constants.TemplateReplicaTableName).
				Where("id = ? AND deleted_at IS NULL", row.ID).
				Take(&current).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return err
			}
			if current.Status != ReplicaStatusReady || current.CleanupRequired {
				return nil
			}

			var existing models.TemplateReplica
			err := tx.Unscoped().Table(constants.TemplateReplicaTableName).
				Where("template_id = ? AND node_id = ? AND id <> ?", templateID, anchor.ID(), row.ID).
				Take(&existing).Error
			switch {
			case err == nil:
				existingVariant := strings.TrimSpace(existing.TemplateVariantID)
				currentVariant := strings.TrimSpace(current.TemplateVariantID)
				if !existing.DeletedAt.Valid {
					if existingVariant != "" && existingVariant != currentVariant &&
						(existing.Status == ReplicaStatusReady || existing.CleanupRequired) {
						// Never clobber a distinct READY variant or an uncleaned
						// physical variant whose cleanup locator only lives here.
						return nil
					}
					if existing.Status == ReplicaStatusReady &&
						!existing.CleanupRequired &&
						existingVariant == currentVariant {
						// The anchor node already holds equivalent READY metadata;
						// keep that row and drop the duplicate from the deleted node.
						result := tx.Unscoped().Table(constants.TemplateReplicaTableName).
							Where("id = ?", row.ID).
							Delete(&models.TemplateReplica{})
						if result.Error != nil {
							return result.Error
						}
						moved = result.RowsAffected > 0
						return nil
					}
				}
				// The anchor row is soft-deleted or a failed/tombstoned row
				// without a distinct physical variant to preserve: replace it.
				if err := tx.Unscoped().Table(constants.TemplateReplicaTableName).
					Where("id = ?", existing.ID).
					Delete(&models.TemplateReplica{}).Error; err != nil {
					return err
				}
			case !errors.Is(err, gorm.ErrRecordNotFound):
				return err
			}

			update := tx.Table(constants.TemplateReplicaTableName).
				Where("id = ?", row.ID).
				Updates(map[string]any{
					"node_id":    anchor.ID(),
					"node_ip":    anchor.HostIP(),
					"updated_at": time.Now(),
				})
			if update.Error != nil {
				return update.Error
			}
			moved = update.RowsAffected > 0
			return nil
		})
	})
	return moved, err
}

func findSharedTemplateAnchor(templateID string, def *models.TemplateDefinition, row models.TemplateReplica, deletedNodeID string) *node.Node {
	instanceType := strings.TrimSpace(row.InstanceType)
	if instanceType == "" && def != nil {
		instanceType = strings.TrimSpace(def.InstanceType)
	}
	nodes := append([]*node.Node(nil), localcache.GetHealthyNodesByInstanceType(-1, instanceType)...)
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i] == nil {
			return false
		}
		if nodes[j] == nil {
			return true
		}
		return nodes[i].ID() < nodes[j].ID()
	})
	variantID := strings.TrimSpace(row.TemplateVariantID)
	frozenBound := variantID != "" && parseFrozenHostFacts(row.OriginHostFactsJSON) != nil && strings.TrimSpace(row.OriginMachineType) != ""
	var rowKey restoreKey
	var originKernel string
	if frozenBound {
		var ok bool
		rowKey, originKernel, ok = replicaRestoreKey(templateID, &row)
		if !ok || rowKey.group == "" {
			return nil
		}
	}
	var compatOrigin *commitOriginCompat
	if variantID == "" {
		rawFacts := strings.TrimSpace(row.OriginHostFactsJSON)
		if rawFacts == "" && def != nil {
			rawFacts = strings.TrimSpace(def.OriginHostFactsJSON)
		}
		if rawFacts != "" {
			originFacts := parseFrozenHostFacts(rawFacts)
			if originFacts == nil {
				return nil
			}
			originNodeID := ""
			if def != nil {
				originNodeID = strings.TrimSpace(def.OriginNodeID)
			}
			originMT := strings.TrimSpace(row.OriginMachineType)
			if originMT == "" && originNodeID != "" && originNodeID != deletedNodeID {
				originMT = nodemeta.NodeMachineType(originNodeID, "")
			}
			compatOrigin = &commitOriginCompat{nodeID: originNodeID, facts: originFacts, machineType: originMT}
		}
	}
	var best *node.Node
	bestRank := 0
	for _, candidate := range nodes {
		if candidate == nil || !candidate.Healthy || candidate.ID() == "" || candidate.ID() == deletedNodeID || candidate.IsMarkedDown() {
			continue
		}
		sameKernel := false
		if variantID != "" {
			if candidate.HostFacts == nil {
				continue
			}
			if frozenBound {
				candGroup, ok := sharedRestoreGroup(candidate)
				if !ok || candGroup != rowKey.group {
					continue
				}
				sameKernel = strings.TrimSpace(candidate.HostFacts.HostKernelRelease) == originKernel
			} else {
				// Unbound and legacy rows rely on the anchor node's live metadata;
				// require exact CPU/kernel and unbound label so re-anchoring never
				// widens or drifts the package's compatibility contract.
				id, _, ok := hostcompat.TemplateVariantID(templateID, candidate.HostFacts.CPUIDHash, candidate.HostFacts.HostKernelRelease)
				if !ok || id != variantID || machineType(candidate) != "" {
					continue
				}
				sameKernel = true
			}
		} else {
			if instanceType != "" && candidate.InstanceType != "" && candidate.InstanceType != instanceType {
				continue
			}
			if compatOrigin != nil {
				if compatOrigin.checkNode(candidate) != nil {
					continue
				}
				sameKernel = strings.TrimSpace(candidate.HostFacts.HostKernelRelease) == strings.TrimSpace(compatOrigin.facts.HostKernelRelease)
			}
		}
		rank := 1
		if candidate.SchedulingAllowed() {
			rank += 2
		}
		if sameKernel {
			rank++
		}
		if rank == 4 {
			return candidate
		}
		if rank > bestRank {
			bestRank = rank
			best = candidate
		}
	}
	return best
}

// failSnapshotsLosingOriginNode marks snapshots that cannot be restored
// elsewhere after their origin node is deleted. Cross-node restorable
// shared-storage snapshots keep READY.
func failSnapshotsLosingOriginNode(ctx context.Context, nodeID string) (int64, error) {
	var rows []models.SnapshotRecord
	if err := store.db.WithContext(ctx).Table(constants.SnapshotTableName).
		Where("origin_node_id = ? AND status IN ? AND deleted_at IS NULL",
			nodeID, []string{StatusReady, StatusCreating}).
		Find(&rows).Error; err != nil {
		return 0, err
	}
	var failed int64
	for i := range rows {
		rec := rows[i]
		if restoreplace.CanCrossNode(rec.Backend, rec.RemoteStatus) {
			continue
		}
		values := map[string]any{
			"status":     StatusFailed,
			"last_error": "origin node deleted",
			"updated_at": time.Now(),
		}
		if constants.IsRemoteTrackedBackend(rec.Backend) {
			values["remote_status"] = constants.RemoteStatusFailed
		}
		update := store.db.WithContext(ctx).Table(constants.SnapshotTableName).
			Where("snapshot_id = ? AND status IN ? AND deleted_at IS NULL",
				rec.SnapshotID, []string{StatusReady, StatusCreating}).
			Updates(values)
		if update.Error != nil {
			return failed, update.Error
		}
		if update.RowsAffected > 0 {
			failed += update.RowsAffected
			invalidateTemplateCaches(rec.SnapshotID)
		}
	}
	return failed, nil
}

func refreshTemplateAfterNodeRemoval(ctx context.Context, templateID string, res *NodeCleanupResult) error {
	return withTemplateWriteLock(templateID, func() error {
		def, err := GetDefinition(ctx, templateID)
		if err != nil {
			if errors.Is(err, ErrTemplateNotFound) {
				invalidateTemplateCaches(templateID)
				return nil
			}
			return err
		}
		if def.Status != StatusReady && def.Status != StatusPartiallyReady {
			// A concurrent create/delete owns the state machine; leave it alone.
			invalidateTemplateCaches(templateID)
			return nil
		}
		remaining, err := ListReplicas(ctx, templateID)
		if err != nil {
			return err
		}
		touched := false
		if len(remaining) == 0 {
			update := store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).
				Where("template_id = ? AND deleted_at IS NULL AND status IN ?",
					templateID, []string{StatusReady, StatusPartiallyReady}).
				Updates(map[string]any{
					"status":     StatusFailed,
					"last_error": "no ready replicas remaining after node removal",
					"updated_at": time.Now(),
				})
			if update.Error != nil {
				return update.Error
			}
			touched = update.RowsAffected > 0
		} else {
			_, err := refreshTemplateReplicaSummary(ctx, templateID, "")
			if err != nil && !errors.Is(err, ErrTemplateNotFound) {
				return err
			}
			touched = err == nil
		}
		invalidateTemplateCaches(templateID)
		if touched {
			res.TemplatesRefreshed++
		}
		return nil
	})
}
