// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrConvertSourceNotReady rejects a template or snapshot that is not READY.
var ErrConvertSourceNotReady = errors.New("source template or snapshot is not ready")

// ErrConvertRemoteNotReady rejects a juicefs snapshot whose shared copy is
// not ready yet.
var ErrConvertRemoteNotReady = errors.New("source remote copy is not ready")

// ErrConvertAmbiguousSnapshotName rejects a snapshot display name matched by
// multiple READY snapshots.
var ErrConvertAmbiguousSnapshotName = errors.New("snapshot name is ambiguous")

// ErrConvertTargetBackendRequired rejects a conversion request that does not
// name its target backend.
var ErrConvertTargetBackendRequired = errors.New("backend is required")

// ErrConvertTargetBackendUnsupported rejects any target other than cubestor.
var ErrConvertTargetBackendUnsupported = errors.New("backend must be cubestor; only xfs and juicefs can be converted to cubestor")

// ErrConvertInProgress rejects a conversion whose target row is already being
// created by another concurrent request.
var ErrConvertInProgress = errors.New("conversion of this template or snapshot is already in progress")

// ErrConvertRequestMismatch rejects resuming a READY converted target whose
// stored backend or request no longer matches the current source definition.
var ErrConvertRequestMismatch = errors.New("converted target already exists with a different request")

// convertStatusTimeout bounds the independent context used to persist the
// terminal FAILED status after the request context is done.
const convertStatusTimeout = 15 * time.Second

// Template variants run sequentially, each with its own RPC deadline.
const TemplateConvertTimeout = time.Hour
const convertLease = snapshotOperationTimeout + 30*time.Second

// ConvertResult is the new cubestor template or snapshot created by conversion.
// The source row, its alias/display name, and its volumes stay untouched.
type ConvertResult struct {
	SourceID string
	ID       string
	Backend  string
	NodeID   string
}

var (
	listConvertNodesFn = listConvertNodes
	convertPackageFn   = callConvertPackage
)

func callConvertPackage(ctx context.Context, nodeIP string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, SnapshotOperationTimeout())
	defer cancel()
	return cubelet.ConvertPackage(rpcCtx, cubelet.GetCubeletAddr(nodeIP), req)
}

// ConvertTemplate copies a READY xfs or juicefs template onto cubestor.
// The target ID is derived from (sourceID, backend), so retrying resumes the
// same row. The source definition, its alias, and its volumes stay untouched.
func ConvertTemplate(ctx context.Context, sourceID, targetBackend string) (*ConvertResult, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, ErrTemplateNotFound
	}
	dst, err := requireCubestorConvertTarget(targetBackend)
	if err != nil {
		return nil, err
	}
	newID := convertedTargetID("tpl-", sourceID, dst)

	def, err := GetDefinition(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if def.Status != StatusReady {
		return nil, ErrConvertSourceNotReady
	}
	if kind := strings.TrimSpace(def.Kind); kind != "" && kind != TemplateKindTemplate {
		return nil, fmt.Errorf("%w: kind %s is not a template", ErrConvertUnsupportedBackend, kind)
	}
	src, err := normalizeConvertSource(def.StorageBackend)
	if err != nil {
		return nil, err
	}

	replicas, err := ListReplicas(ctx, def.TemplateID)
	if err != nil {
		return nil, err
	}
	variants := src == constants.SnapshotBackendXFS || hasHF1Replica(def.TemplateID, replicas)
	sharedVol := cubestorSharedImageVolumeName(def.RootfsArtifactID)
	rewritten, err := rewriteConvertRequestJSON(def.RequestJSON, newID, dst, sharedVol, variants)
	if err != nil {
		return nil, fmt.Errorf("rewrite template request: %w", err)
	}

	existing, err := GetDefinition(ctx, newID)
	if err != nil && !errors.Is(err, ErrTemplateNotFound) {
		return nil, err
	}
	if existing != nil && existing.Status == StatusReady {
		if existing.StorageBackend != dst || !sameConvertedRequestJSON(existing.RequestJSON, rewritten) {
			return nil, fmt.Errorf("%w: converted template %s", ErrConvertRequestMismatch, newID)
		}
		return &ConvertResult{
			SourceID: def.TemplateID,
			ID:       newID,
			Backend:  dst,
			NodeID:   existing.OriginNodeID,
		}, nil
	}
	if existing != nil && !canRetryConvert(existing.Status, existing.UpdatedAt) {
		return nil, fmt.Errorf("%w: converted template %s is %s", ErrTemplateAttemptInProgress, newID, existing.Status)
	}

	nodes := listConvertNodesFn(def.InstanceType)
	node, err := selectConvertNode(src, def.OriginNodeID, replicas, nodes)
	if err != nil {
		return nil, err
	}
	var packages []templateConvertPackage
	var variantNodeID string
	if src == constants.SnapshotBackendJFS {
		var sourcePkgID string
		sourcePkgID, variantNodeID = sourcePackageForConvert(def.TemplateID, def.OriginNodeID, node, replicas)
		if !variants {
			pkg := templateConvertPackage{executor: node, owner: node, sourceID: sourcePkgID, targetID: newID}
			if srcReplica := selectConvertTemplateSourceReplica(def.OriginNodeID, replicas); srcReplica != nil {
				pkg.owner = convertNode{NodeID: srcReplica.NodeID, NodeIP: srcReplica.NodeIP}
				pkg.sourceReplica = srcReplica
				pkg.originHostFactsJSON = strings.TrimSpace(srcReplica.OriginHostFactsJSON)
				pkg.originMachineType = strings.TrimSpace(srcReplica.OriginMachineType)
			}
			packages = []templateConvertPackage{pkg}
		}
	}
	if variants {
		packages, err = templateVariantPackages(ctx, src, def.TemplateID, newID, node, nodes, replicas)
		if err != nil {
			return nil, err
		}
	}
	var createReq sandboxtypes.CreateCubeSandboxReq
	if sharedVol != "" {
		if err := json.Unmarshal([]byte(rewritten), &createReq); err != nil {
			return nil, fmt.Errorf("parse rewritten request json: %w", err)
		}
	}
	volName, imgAnn, err := resolveSharedImageImportSpec(ctx, &createReq, def.RootfsArtifactID, sharedVol)
	if err != nil {
		return nil, err
	}

	originNodeID, originHostFacts := resolveConvertedOrigin(ctx, src, def.OriginNodeID, def.OriginHostFactsJSON, variantNodeID, node)
	row := &models.TemplateDefinition{
		TemplateID:                newID,
		InstanceType:              def.InstanceType,
		Version:                   def.Version,
		Status:                    StatusCreating,
		Kind:                      def.Kind,
		OriginSandboxID:           def.OriginSandboxID,
		OriginNodeID:              originNodeID,
		StorageBackend:            dst,
		RootfsSizeBytesAtSnapshot: def.RootfsSizeBytesAtSnapshot,
		RootfsArtifactID:          def.RootfsArtifactID,
		OriginHostFactsJSON:       originHostFacts,
		RequestJSON:               rewritten,
	}
	if row.Kind == "" {
		row.Kind = TemplateKindTemplate
	}
	if err := upsertCreatingConvertedDefinition(ctx, existing != nil, row); err != nil {
		return nil, err
	}
	result := &ConvertResult{
		SourceID: def.TemplateID,
		ID:       newID,
		Backend:  dst,
		NodeID:   node.NodeID,
	}

	converted := make([]ReplicaStatus, 0, len(packages))
	for i, pkg := range packages {
		if i > 0 {
			if err := renewConvertLease(ctx, row); err != nil {
				markConvertFailed(newID, row.UpdatedAt, err)
				return result, err
			}
		}
		resp, err := convertPackageFn(ctx, pkg.executor.NodeIP, &snapshotv1.ConvertRequest{
			SourceId:               pkg.sourceID,
			SourceBackend:          src,
			TargetId:               pkg.targetID,
			TargetBackend:          dst,
			SharedImageVolume:      volName,
			SharedImageAnnotations: imgAnn,
		})
		if err != nil {
			markConvertFailed(newID, row.UpdatedAt, err)
			return result, err
		}
		if size := resp.GetRootfsSizeBytes(); size > 0 && row.RootfsSizeBytesAtSnapshot == 0 {
			row.RootfsSizeBytesAtSnapshot = size
		}
		replica := replicaForConverted(pkg.owner, def.InstanceType, def.RootfsArtifactID, pkg.sourceReplica, replicas)
		if variants {
			replica.TemplateVariantID = pkg.targetID
			replica.OriginHostFactsJSON = pkg.originHostFactsJSON
			replica.OriginMachineType = pkg.originMachineType
		} else {
			replica.OriginHostFactsJSON = pkg.originHostFactsJSON
			replica.OriginMachineType = pkg.originMachineType
			if (isCommittedTemplateDefinition(def) ||
				(strings.TrimSpace(def.OriginNodeID) != "" && originNodeID == strings.TrimSpace(def.OriginNodeID))) &&
				(strings.TrimSpace(replica.OriginHostFactsJSON) == "" || strings.TrimSpace(replica.OriginMachineType) == "") {
				if strings.TrimSpace(replica.OriginHostFactsJSON) == "" {
					replica.OriginHostFactsJSON = originHostFacts
				}
				if strings.TrimSpace(replica.OriginMachineType) == "" {
					replica.OriginMachineType = nodemeta.NodeMachineType(originNodeID, "")
				}
			}
		}
		converted = append(converted, replica)
	}
	if err := finishConvert(ctx, newID, row.UpdatedAt, map[string]any{
		"status":                        StatusReady,
		"rootfs_size_bytes_at_snapshot": row.RootfsSizeBytesAtSnapshot,
	}, converted...); err != nil {
		markConvertFailed(newID, row.UpdatedAt, err)
		return result, err
	}
	invalidateTemplateCaches(newID)
	return result, nil
}

// ConvertSnapshot copies a READY xfs or juicefs user snapshot onto cubestor.
// The target ID is derived from (sourceID, backend), so retries reuse the same
// row. The source snapshot and its display name stay untouched.
func ConvertSnapshot(ctx context.Context, sourceID, targetBackend string) (*ConvertResult, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	dst, err := requireCubestorConvertTarget(targetBackend)
	if err != nil {
		return nil, err
	}
	rec, err := resolveConvertSnapshot(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	newID := convertedTargetID(snapshotIDPrefix, rec.SnapshotID, dst)
	if rec.Status != StatusReady {
		return nil, ErrConvertSourceNotReady
	}
	if rec.ExpiresAt != nil && !rec.ExpiresAt.After(time.Now()) {
		return nil, fmt.Errorf("%w: %s expired at %s", ErrSnapshotExpired, rec.SnapshotID, rec.ExpiresAt.UTC().Format(time.RFC3339))
	}
	src, err := normalizeConvertSource(rec.Backend)
	if err != nil {
		return nil, err
	}
	if constants.IsRemoteTrackedBackend(src) && rec.RemoteStatus != constants.RemoteStatusReady {
		return nil, ErrConvertRemoteNotReady
	}

	sharedVol := cubestorSharedImageVolumeName(rec.RootfsArtifactID)
	stored, err := rewriteConvertRequestJSON(rec.RequestJSON, newID, dst, sharedVol, false)
	if err != nil {
		return nil, fmt.Errorf("rewrite snapshot request: %w", err)
	}
	var createReq sandboxtypes.CreateCubeSandboxReq
	if err := json.Unmarshal([]byte(stored), &createReq); err != nil {
		return nil, fmt.Errorf("snapshot request: %w", err)
	}
	if strings.TrimSpace(createReq.Annotations[constants.CubeAnnotationRootfsArtifactID]) == "" && strings.TrimSpace(rec.RootfsArtifactID) != "" {
		createReq.Annotations[constants.CubeAnnotationRootfsArtifactID] = rec.RootfsArtifactID
	}
	existing, err := getSnapshotRecord(ctx, newID)
	if err != nil && !errors.Is(err, ErrSnapshotNotFound) {
		return nil, err
	}
	payload, err := json.Marshal(&createReq)
	if err != nil {
		return nil, err
	}
	requestJSON := string(payload)
	if existing != nil && existing.Status == StatusReady {
		if existing.Backend != dst || !sameConvertedRequestJSON(existing.RequestJSON, requestJSON) {
			return nil, fmt.Errorf("%w: converted snapshot %s", ErrConvertRequestMismatch, newID)
		}
		return &ConvertResult{
			SourceID: rec.SnapshotID,
			ID:       newID,
			Backend:  dst,
			NodeID:   existing.OriginNodeID,
		}, nil
	}
	if existing != nil && !canRetryConvert(existing.Status, existing.UpdatedAt) {
		return nil, fmt.Errorf("%w: converted snapshot %s is %s", ErrTemplateAttemptInProgress, newID, existing.Status)
	}

	replicas, err := ListReplicas(ctx, rec.SnapshotID)
	if err != nil {
		return nil, err
	}
	node, err := selectConvertNode(src, rec.OriginNodeID, replicas, listConvertNodesFn(rec.InstanceType))
	if err != nil {
		return nil, err
	}
	volName, imgAnn, err := resolveSharedImageImportSpec(ctx, &createReq, rec.RootfsArtifactID, sharedVol)
	if err != nil {
		return nil, err
	}

	originNodeID, originHostFacts := resolveConvertedOrigin(ctx, src, rec.OriginNodeID, rec.OriginHostFactsJSON, "", node)
	originNodeIP := strings.TrimSpace(rec.OriginNodeIP)
	originMachineType := rec.OriginMachineType
	if originNodeID != strings.TrimSpace(rec.OriginNodeID) {
		originMachineType = nodemeta.NodeMachineType(originNodeID, node.NodeIP)
	}
	if originNodeID == node.NodeID {
		originNodeIP = node.NodeIP
	}
	row := &models.SnapshotRecord{
		SnapshotID:                newID,
		RequestJSON:               requestJSON,
		OriginSandboxID:           rec.OriginSandboxID,
		OriginNodeID:              originNodeID,
		OriginNodeIP:              originNodeIP,
		OriginMachineType:         originMachineType,
		InstanceType:              rec.InstanceType,
		Version:                   rec.Version,
		Status:                    StatusCreating,
		RootfsSizeBytesAtSnapshot: rec.RootfsSizeBytesAtSnapshot,
		OriginHostFactsJSON:       originHostFacts,
		RootfsArtifactID:          rootfsArtifactIDFromCreateRequest(&createReq),
		Backend:                   dst,
		Mode:                      rec.Mode,
		RootfsCapture:             rec.RootfsCapture,
		RemoteStatus:              constants.RemoteStatusPending,
	}
	if err := upsertCreatingConvertedSnapshot(ctx, existing != nil, row); err != nil {
		return nil, err
	}
	result := &ConvertResult{
		SourceID: rec.SnapshotID,
		ID:       newID,
		Backend:  dst,
		NodeID:   node.NodeID,
	}

	rpcReq := &snapshotv1.ConvertRequest{
		SourceId:               rec.SnapshotID,
		SourceBackend:          src,
		TargetId:               newID,
		TargetBackend:          dst,
		SharedImageVolume:      volName,
		SharedImageAnnotations: imgAnn,
	}
	resp, err := convertPackageFn(ctx, node.NodeIP, rpcReq)
	if err != nil {
		markConvertFailed(newID, row.UpdatedAt, err)
		return result, err
	}
	replica := replicaForConverted(node, rec.InstanceType, rec.RootfsArtifactID, nil, replicas)
	values := map[string]any{
		"status":        StatusReady,
		"last_error":    "",
		"remote_status": constants.RemoteStatusReady,
	}
	if resp.GetRootfsSizeBytes() > 0 && row.RootfsSizeBytesAtSnapshot == 0 {
		values["rootfs_size_bytes_at_snapshot"] = resp.GetRootfsSizeBytes()
	}
	if err := finishConvert(ctx, newID, row.UpdatedAt, values, replica); err != nil {
		markConvertFailed(newID, row.UpdatedAt, err)
		return result, err
	}
	invalidateTemplateCaches(newID)
	return result, nil
}

// resolveConvertedOrigin keeps OriginNodeID aligned with OriginHostFactsJSON:
//   - XFS reads the local replica on node, so falling back to a peer node updates
//     both OriginNodeID and OriginHostFactsJSON to that peer.
//   - JFS reads the shared package (or variantNodeID's variant), so falling back
//     to another node to run the copy keeps the source origin and its host facts.
func resolveConvertedOrigin(ctx context.Context, srcBackend, srcOriginNodeID, srcHostFacts, variantNodeID string, node convertNode) (string, string) {
	srcOriginNodeID = strings.TrimSpace(srcOriginNodeID)
	variantNodeID = strings.TrimSpace(variantNodeID)
	targetOrigin := srcOriginNodeID
	if srcBackend == constants.SnapshotBackendXFS {
		targetOrigin = node.NodeID
	} else if variantNodeID != "" {
		targetOrigin = variantNodeID
	}
	if targetOrigin == "" {
		targetOrigin = node.NodeID
	}
	if targetOrigin == srcOriginNodeID && srcOriginNodeID != "" {
		return targetOrigin, srcHostFacts
	}
	if facts := originHostFactsJSON(ctx, targetOrigin); facts != "" {
		return targetOrigin, facts
	}
	return targetOrigin, srcHostFacts
}

func requireCubestorConvertTarget(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", ErrConvertTargetBackendRequired
	}
	normalized, err := constants.NormalizeSnapshotBackend(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrConvertTargetBackendUnsupported, err)
	}
	if normalized != constants.SnapshotBackendCubestor {
		return "", fmt.Errorf("%w: got %s", ErrConvertTargetBackendUnsupported, normalized)
	}
	return normalized, nil
}

// convertedTargetID deterministically maps (sourceID, backend) to a target ID
// in the usual 28-character tpl-/snap- form.
func convertedTargetID(prefix, sourceID, backend string) string {
	sum := sha256.Sum256([]byte("convert\x00" + strings.TrimSpace(sourceID) + "\x00" + backend))
	return prefix + hex.EncodeToString(sum[:])[:24]
}

func canRetryConvert(status string, updatedAt time.Time) bool {
	return status == StatusFailed || (status == StatusCreating && convertAttemptExpired(updatedAt))
}

// Recheck eligibility in the UPDATE, after node selection and artifact locking.
func retryableConvert(q *gorm.DB) *gorm.DB {
	return q.Where("(status = ? OR (status = ? AND updated_at < ?))",
		StatusFailed, StatusCreating, time.Now().Add(-convertLease))
}

func renewConvertLease(ctx context.Context, row *models.TemplateDefinition) error {
	now := time.Now().Truncate(time.Second)
	// MySQL reports zero affected rows for a same-second no-op.
	if !now.After(row.UpdatedAt) {
		return nil
	}
	err := checkConvertUpdate(store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).
		Where("template_id = ? AND status = ? AND updated_at = ?", row.TemplateID, StatusCreating, row.UpdatedAt).
		Update("updated_at", now))
	if err == nil {
		row.UpdatedAt = now
	}
	return err
}

// Claim the row before publishing any replicas. A stale attempt writes neither.
func finishConvert(ctx context.Context, id string, started time.Time, values map[string]any, replicas ...ReplicaStatus) error {
	return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var q *gorm.DB
		if strings.HasPrefix(id, snapshotIDPrefix) {
			q = tx.Table(constants.SnapshotTableName).Where("snapshot_id = ?", id)
		} else {
			q = tx.Table(constants.TemplateDefinitionTableName).Where("template_id = ?", id)
		}
		values["updated_at"] = time.Now()
		if err := checkConvertUpdate(q.Where("status = ? AND updated_at = ?", StatusCreating, started).Updates(values)); err != nil {
			return err
		}
		for _, replica := range replicas {
			if err := upsertReplicaTx(tx, id, replica.InstanceType, replica); err != nil {
				return err
			}
		}
		return nil
	})
}

func checkConvertUpdate(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrConvertInProgress
	}
	return nil
}

// markConvertFailed persists the terminal FAILED state on an independent
// short-timeout context so a canceled client request cannot strand the row
// in CREATING.
func markConvertFailed(targetID string, started time.Time, cause error) {
	statusCtx, cancel := context.WithTimeout(context.Background(), convertStatusTimeout)
	defer cancel()
	message := cause.Error()
	err := finishConvert(statusCtx, targetID, started, map[string]any{"status": StatusFailed, "last_error": message})
	if err != nil {
		log.G(statusCtx).Errorf("convert: mark %s FAILED failed: %v (cause: %s)", targetID, err, message)
		return
	}
	invalidateTemplateCaches(targetID)
}

func lockAndMarkConvertedArtifactInTx(ctx context.Context, tx *gorm.DB, artifactID, instanceType, requestJSON string) error {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return nil
	}
	usesSharedImage := requestJSONUsesSharedImageVolume(requestJSON)
	strength := "SHARE"
	if usesSharedImage {
		// Take UPDATE upfront before markArtifactCubestorSharedImageTx writes
		// the row; avoids InnoDB SHARE -> UPDATE lock-upgrade deadlocks when
		// concurrent conversions share one rootfs_artifact_id.
		strength = "UPDATE"
	}
	var artifact models.RootfsArtifact
	if err := tx.Clauses(clause.Locking{Strength: strength}).
		Where("artifact_id = ?", artifactID).First(&artifact).Error; err != nil {
		return fmt.Errorf("rootfs artifact %s: %w", artifactID, err)
	}
	if artifact.Status != ArtifactStatusReady {
		return fmt.Errorf("rootfs artifact %s is not ready (status=%s)", artifactID, artifact.Status)
	}
	if usesSharedImage {
		return markArtifactCubestorSharedImageTx(ctx, tx, &artifact, instanceType)
	}
	return nil
}

func upsertCreatingConvertedDefinition(ctx context.Context, retry bool, row *models.TemplateDefinition) error {
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockAndMarkConvertedArtifactInTx(ctx, tx, row.RootfsArtifactID, row.InstanceType, row.RequestJSON); err != nil {
			return err
		}
		row.UpdatedAt = time.Now().Truncate(time.Second)
		if !retry {
			return tx.Table(constants.TemplateDefinitionTableName).Create(row).Error
		}
		return checkConvertUpdate(retryableConvert(tx).Table(constants.TemplateDefinitionTableName).
			Where("template_id = ?", row.TemplateID).
			Updates(map[string]any{
				"status":                        StatusCreating,
				"last_error":                    "",
				"request_json":                  row.RequestJSON,
				"storage_backend":               row.StorageBackend,
				"origin_node_id":                row.OriginNodeID,
				"rootfs_artifact_id":            row.RootfsArtifactID,
				"origin_host_facts_json":        row.OriginHostFactsJSON,
				"rootfs_size_bytes_at_snapshot": row.RootfsSizeBytesAtSnapshot,
				"updated_at":                    row.UpdatedAt,
			}))
	})
	if !retry && isDuplicateKeyError(err) {
		return fmt.Errorf("%w: %s", ErrConvertInProgress, row.TemplateID)
	}
	if retry && err == nil {
		invalidateTemplateCaches(row.TemplateID)
	}
	return err
}

func upsertCreatingConvertedSnapshot(ctx context.Context, retry bool, row *models.SnapshotRecord) error {
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockAndMarkConvertedArtifactInTx(ctx, tx, row.RootfsArtifactID, row.InstanceType, row.RequestJSON); err != nil {
			return err
		}
		row.UpdatedAt = time.Now().Truncate(time.Second)
		if !retry {
			return tx.Table(constants.SnapshotTableName).Create(row).Error
		}
		q := retryableConvert(tx).Table(constants.SnapshotTableName).Where("snapshot_id = ?", row.SnapshotID)
		return checkConvertUpdate(q.Updates(map[string]any{
			"updated_at":                    row.UpdatedAt,
			"status":                        StatusCreating,
			"last_error":                    "",
			"request_json":                  row.RequestJSON,
			"backend":                       row.Backend,
			"origin_node_id":                row.OriginNodeID,
			"origin_node_ip":                row.OriginNodeIP,
			"origin_machine_type":           row.OriginMachineType,
			"origin_host_facts_json":        row.OriginHostFactsJSON,
			"rootfs_artifact_id":            row.RootfsArtifactID,
			"rootfs_size_bytes_at_snapshot": row.RootfsSizeBytesAtSnapshot,
			"remote_status":                 constants.RemoteStatusPending,
			"expires_at":                    nil,
		}))
	})
	if !retry && isDuplicateKeyError(err) {
		return fmt.Errorf("%w: %s", ErrConvertInProgress, row.SnapshotID)
	}
	if retry && err == nil {
		invalidateTemplateCaches(row.SnapshotID)
	}
	return err
}

func convertAttemptExpired(updatedAt time.Time) bool {
	if updatedAt.IsZero() {
		return false
	}
	return updatedAt.Before(time.Now().Add(-convertLease))
}

func sameConvertedRequestJSON(left, right string) bool {
	if left == right {
		return true
	}
	var a, b map[string]any
	if err := json.Unmarshal([]byte(left), &a); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(right), &b); err != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

func selectConvertTemplateSourceReplica(originNodeID string, replicas []models.TemplateReplica) *models.TemplateReplica {
	originNodeID = strings.TrimSpace(originNodeID)
	var fallback *models.TemplateReplica
	for i := range replicas {
		row := &replicas[i]
		if !isReplicaSchedulable(replicaModelToStatus(*row)) {
			continue
		}
		if originNodeID != "" && strings.TrimSpace(row.NodeID) == originNodeID {
			return row
		}
		if fallback == nil {
			fallback = row
		}
	}
	return fallback
}

func replicaForConverted(node convertNode, instanceType, artifactID string, source *models.TemplateReplica, rows []models.TemplateReplica) ReplicaStatus {
	out := ReplicaStatus{
		NodeID:       node.NodeID,
		NodeIP:       node.NodeIP,
		InstanceType: instanceType,
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   artifactID,
	}
	if source != nil {
		copyConvertedReplicaMeta(&out, *source)
		return out
	}
	for _, row := range rows {
		if row.NodeID != node.NodeID || row.Status != ReplicaStatusReady {
			continue
		}
		copyConvertedReplicaMeta(&out, row)
		break
	}
	return out
}

func copyConvertedReplicaMeta(out *ReplicaStatus, row models.TemplateReplica) {
	src := replicaModelToStatus(row)
	out.Spec = src.Spec
	out.GuestImageVersion = src.GuestImageVersion
	out.AgentVersion = src.AgentVersion
	out.KernelVersion = src.KernelVersion
	out.ShimVersion = src.ShimVersion
	out.CompatStatus = src.CompatStatus
	out.CompatPolicy = src.CompatPolicy
	out.CompatCheckedUnix = src.CompatCheckedUnix
	if strings.TrimSpace(out.ArtifactID) == "" {
		out.ArtifactID = src.ArtifactID
	}
}

func listConvertNodes(instanceType string) []convertNode {
	raw := localcache.GetHealthyNodesByInstanceType(-1, instanceType)
	out := make([]convertNode, 0, len(raw))
	for _, n := range raw {
		if n == nil || !n.Healthy {
			continue
		}
		item := convertNode{NodeID: n.ID(), NodeIP: strings.TrimSpace(n.IP)}
		if item.NodeID == "" {
			continue
		}
		out = append(out, item)
	}
	return out
}

func resolveConvertSnapshot(ctx context.Context, sourceID string) (*models.SnapshotRecord, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, ErrSnapshotNotFound
	}
	if rec, err := getSnapshotRecord(ctx, sourceID); err == nil {
		return rec, nil
	} else if !errors.Is(err, ErrSnapshotNotFound) {
		return nil, err
	}
	var rows []models.SnapshotRecord
	if err := store.db.WithContext(ctx).
		Table(constants.SnapshotTableName).
		Where("display_name = ? AND status = ?", sourceID, StatusReady).
		Limit(2).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	switch len(rows) {
	case 0:
		return nil, ErrSnapshotNotFound
	case 1:
		return &rows[0], nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrConvertAmbiguousSnapshotName, sourceID)
	}
}

// resolveSharedImageImportSpec returns the cubestor shared ext4 volume name
// and its download annotations so Cubelet can import img-<artifactID> during
// Convert. When the rewritten request stamps cube.master.rootfs.image.volume
// on an ext4 container image, download annotations must either be present or
// derivable from rootfs_artifacts; otherwise conversion fails explicitly
// instead of creating a READY target whose shared image was never imported.
func resolveSharedImageImportSpec(ctx context.Context, req *sandboxtypes.CreateCubeSandboxReq, artifactID, volName string) (string, map[string]string, error) {
	if volName == "" {
		return "", nil, nil
	}
	for _, c := range req.Containers {
		if c == nil || c.Image == nil {
			continue
		}
		if c.Image.StorageMedia != imagev1.ImageStorageMediaType_ext4.String() {
			continue
		}
		if strings.TrimSpace(c.Image.Annotations[constants.CubeAnnotationRootfsImageVolume]) != volName {
			continue
		}
		// Download credentials belong to the RPC, not the stored snapshot request.
		ann := maps.Clone(c.Image.Annotations)
		delete(ann, constants.CubeAnnotationRootfsArtifactDirectURL)
		if strings.TrimSpace(ann[constants.CubeAnnotationRootfsArtifactURL]) != "" {
			return volName, ann, nil
		}
		if err := hydrateArtifactDownloadAnnotations(ctx, artifactID, ann); err != nil {
			return "", nil, fmt.Errorf("shared image volume %s: %w", volName, err)
		}
		return volName, ann, nil
	}
	return "", nil, nil
}

func hydrateArtifactDownloadAnnotations(ctx context.Context, artifactID string, ann map[string]string) error {
	var artifact models.RootfsArtifact
	if err := store.db.WithContext(ctx).
		Table(constants.RootfsArtifactTableName).
		Where("artifact_id = ?", strings.TrimSpace(artifactID)).
		First(&artifact).Error; err != nil {
		return fmt.Errorf("load rootfs artifact %s for download url: %w", artifactID, err)
	}
	baseURL := strings.TrimSpace(effectiveArtifactDownloadBaseURL("", &artifact))
	if baseURL == "" || strings.TrimSpace(artifact.DownloadToken) == "" {
		return fmt.Errorf("missing %s and rootfs artifact %s has no downloadable endpoint", constants.CubeAnnotationRootfsArtifactURL, artifactID)
	}
	ann[constants.CubeAnnotationRootfsArtifactID] = artifact.ArtifactID
	ann[constants.CubeAnnotationRootfsArtifactURL] = buildDownloadURL(baseURL, artifact.ArtifactID, artifact.DownloadToken)
	ann[constants.CubeAnnotationRootfsArtifactToken] = artifact.DownloadToken
	if strings.TrimSpace(artifact.Ext4SHA256) != "" {
		ann[constants.CubeAnnotationRootfsArtifactSHA256] = artifact.Ext4SHA256
	}
	if artifact.Ext4SizeBytes > 0 {
		ann[constants.CubeAnnotationRootfsArtifactSizeBytes] = strconv.FormatInt(artifact.Ext4SizeBytes, 10)
	}
	return nil
}

// rewriteConvertRequestJSON points a stored create request at the converted
// cubestor template or snapshot. When sharedImageVol is non-empty, ext4
// container images are stamped with cube.master.rootfs.image.volume and any
// expiring presigned direct URL is dropped.
func rewriteConvertRequestJSON(raw, newID, backend, sharedImageVol string, variants bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "{}"
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return "", fmt.Errorf("unmarshal request_json: %w", err)
	}
	req["backend"] = backend
	delete(req, "distribution_scope")

	ann, _ := req["annotations"].(map[string]any)
	if ann == nil {
		ann = map[string]any{}
	}
	ann[constants.CubeAnnotationStorageBackend] = backend
	ann[constants.CubeAnnotationAppSnapshotTemplateID] = newID
	delete(ann, constants.CubeAnnotationJFSTemplateVariantID)
	if variants {
		ann[constants.CubeAnnotationJFSTemplateVariantPolicy] = hostcompat.VariantPolicyV1
	} else {
		delete(ann, constants.CubeAnnotationJFSTemplateVariantPolicy)
	}
	delete(ann, constants.CubeAnnotationAppSnapshotTemplateAlias)
	req["annotations"] = ann

	if sharedImageVol != "" {
		containers, _ := req["containers"].([]any)
		for _, rawContainer := range containers {
			container, _ := rawContainer.(map[string]any)
			image, _ := container["image"].(map[string]any)
			if media, _ := image["storage_media"].(string); media != imagev1.ImageStorageMediaType_ext4.String() {
				continue
			}
			imageAnn, _ := image["annotations"].(map[string]any)
			if imageAnn == nil {
				imageAnn = map[string]any{}
			}
			imageAnn[constants.CubeAnnotationRootfsImageVolume] = sharedImageVol
			delete(imageAnn, constants.CubeAnnotationRootfsArtifactDirectURL)
			image["annotations"] = imageAnn
		}
	}
	out, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("marshal request_json: %w", err)
	}
	return string(out), nil
}
