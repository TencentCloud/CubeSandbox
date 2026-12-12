// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"gorm.io/gorm"
)

// ErrConvertSourceNotReady rejects a template or snapshot that is not READY.
var ErrConvertSourceNotReady = errors.New("source template or snapshot is not ready")

// ErrConvertRemoteNotReady rejects a juicefs or cubestor snapshot whose
// shared copy is not ready yet.
var ErrConvertRemoteNotReady = errors.New("source remote copy is not ready")

// ConvertResult is the new template or snapshot created by a conversion.
// The source row and its volumes stay.
type ConvertResult struct {
	SourceID    string
	ID          string
	Backend     string
	Alias       string
	DisplayName string
	NodeID      string
	NodeIP      string
}

var (
	listConvertNodesFn = listConvertNodes
	convertPackageFn   = callConvertPackage
	convertRand        = rand.New(rand.NewSource(time.Now().UnixNano()))
	convertRandMu      sync.Mutex
)

func callConvertPackage(ctx context.Context, nodeIP string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, SnapshotOperationTimeout())
	defer cancel()
	return cubelet.ConvertPackage(rpcCtx, cubelet.GetCubeletAddr(nodeIP), req)
}

// ConvertTemplate copies a READY xfs or juicefs template onto cubestor.
// The new row gets a new template id. A non-empty alias moves to the new
// template; the previous template keeps its volumes.
func ConvertTemplate(ctx context.Context, sourceID, targetBackend string) (*ConvertResult, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	sourceID = strings.TrimSpace(sourceID)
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
	dst, err := normalizeConvertBackend(targetBackend)
	if err != nil {
		return nil, err
	}
	src, err := normalizeConvertBackend(def.StorageBackend)
	if err != nil {
		return nil, err
	}
	replicas, err := ListReplicas(ctx, def.TemplateID)
	if err != nil {
		return nil, err
	}
	node, err := pickConvertNode(src, dst, def.OriginNodeID, replicasFromModels(replicas))
	if err != nil {
		return nil, err
	}
	newID := generateTemplateID()
	alias := strings.TrimSpace(def.DisplayName)
	row := &models.TemplateDefinition{
		TemplateID:                newID,
		InstanceType:              def.InstanceType,
		Version:                   def.Version,
		Status:                    StatusCreating,
		Kind:                      def.Kind,
		OriginSandboxID:           def.OriginSandboxID,
		OriginNodeID:              node.NodeID,
		StorageBackend:            dst,
		RootfsSizeBytesAtSnapshot: def.RootfsSizeBytesAtSnapshot,
		RootfsArtifactID:          def.RootfsArtifactID,
		OriginHostFactsJSON:       def.OriginHostFactsJSON,
		RequestJSON:               rewriteConvertRequestJSON(def.RequestJSON, newID, dst, alias),
	}
	if row.Kind == "" {
		row.Kind = TemplateKindTemplate
	}
	if err := store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).Create(row).Error; err != nil {
		return nil, err
	}
	result := &ConvertResult{
		SourceID: def.TemplateID,
		ID:       newID,
		Backend:  dst,
		NodeID:   node.NodeID,
		NodeIP:   node.NodeIP,
	}
	resp, err := convertPackageFn(ctx, node.NodeIP, &snapshotv1.ConvertRequest{
		// JuiceFS and cubestor template packages live under the host-fact
		// variant id, not the logical template id.
		SourceId:      sourcePackageID(def.TemplateID, node, replicas),
		SourceBackend: src,
		TargetId:      newID,
		TargetBackend: dst,
	})
	if err != nil {
		_ = UpdateDefinitionStatus(ctx, newID, StatusFailed, err.Error())
		return result, err
	}
	if resp != nil && resp.GetRootfsSizeBytes() > 0 && row.RootfsSizeBytesAtSnapshot == 0 {
		_ = updateDefinitionFields(ctx, newID, map[string]any{"rootfs_size_bytes_at_snapshot": resp.GetRootfsSizeBytes()})
	}
	if err := UpdateDefinitionStatus(ctx, newID, StatusReady, ""); err != nil {
		return result, err
	}
	replica := replicaForConverted(node, def.InstanceType, def.RootfsArtifactID, replicas)
	if err := UpsertReplica(ctx, newID, def.InstanceType, replica); err != nil {
		return result, err
	}
	setTemplateLocalityCache(newID, []ReplicaStatus{replica})
	invalidateTemplateCaches(newID)
	invalidateTemplateListCache()
	if alias != "" {
		if err := SetTemplateAlias(ctx, newID, alias); err != nil {
			return result, fmt.Errorf("converted template %s but failed to move alias %q: %w", newID, alias, err)
		}
		cleared := rewriteConvertRequestJSON(def.RequestJSON, def.TemplateID, src, "")
		if cleared != def.RequestJSON {
			_ = updateDefinitionFields(ctx, def.TemplateID, map[string]any{"request_json": cleared})
		}
		result.Alias = alias
	}
	return result, nil
}

// ConvertSnapshot copies a READY xfs or juicefs user snapshot onto cubestor.
// The new row gets a new snapshot id and the source display name. The
// previous snapshot keeps its volumes and loses that name.
func ConvertSnapshot(ctx context.Context, sourceID, targetBackend string) (*ConvertResult, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	resolved, err := resolveSnapshotConvertID(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	rec, err := getSnapshotRecord(ctx, resolved)
	if err != nil {
		return nil, err
	}
	if rec.Status != StatusReady {
		return nil, ErrConvertSourceNotReady
	}
	dst, err := normalizeConvertBackend(targetBackend)
	if err != nil {
		return nil, err
	}
	src, err := normalizeConvertBackend(rec.Backend)
	if err != nil {
		return nil, err
	}
	if constants.IsRemoteTrackedBackend(src) && rec.RemoteStatus != constants.RemoteStatusReady {
		return nil, ErrConvertRemoteNotReady
	}
	replicas, err := ListReplicas(ctx, rec.SnapshotID)
	if err != nil {
		return nil, err
	}
	node, err := pickConvertNode(src, dst, rec.OriginNodeID, replicasFromModels(replicas))
	if err != nil {
		return nil, err
	}
	newID := newConvertedSnapshotID()
	displayName := strings.TrimSpace(rec.DisplayName)
	stored := rewriteConvertRequestJSON(rec.RequestJSON, newID, dst, "")
	var createReq sandboxtypes.CreateCubeSandboxReq
	if err := json.Unmarshal([]byte(stored), &createReq); err != nil {
		return nil, fmt.Errorf("snapshot request: %w", err)
	}
	if strings.TrimSpace(createReq.Annotations[constants.CubeAnnotationRootfsArtifactID]) == "" && strings.TrimSpace(rec.RootfsArtifactID) != "" {
		if createReq.Annotations == nil {
			createReq.Annotations = map[string]string{}
		}
		createReq.Annotations[constants.CubeAnnotationRootfsArtifactID] = rec.RootfsArtifactID
	}
	row := &models.SnapshotRecord{
		OriginSandboxID:           rec.OriginSandboxID,
		OriginNodeID:              node.NodeID,
		OriginNodeIP:              node.NodeIP,
		DisplayName:               displayName,
		Status:                    StatusCreating,
		RootfsSizeBytesAtSnapshot: rec.RootfsSizeBytesAtSnapshot,
		OriginHostFactsJSON:       rec.OriginHostFactsJSON,
		RootfsArtifactID:          rec.RootfsArtifactID,
		CleanupArtifactIDsJSON:    rec.CleanupArtifactIDsJSON,
		Backend:                   dst,
		Mode:                      rec.Mode,
		RootfsCapture:             rec.RootfsCapture,
		ExpiresAt:                 rec.ExpiresAt,
	}
	if constants.IsRemoteTrackedBackend(dst) {
		row.RemoteStatus = constants.RemoteStatusPending
	}
	if err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return createSnapshotTx(ctx, tx, newID, &createReq, rec.InstanceType, rec.Version, row)
	}); err != nil {
		return nil, err
	}
	result := &ConvertResult{
		SourceID:    rec.SnapshotID,
		ID:          newID,
		Backend:     dst,
		DisplayName: displayName,
		NodeID:      node.NodeID,
		NodeIP:      node.NodeIP,
	}
	resp, err := convertPackageFn(ctx, node.NodeIP, &snapshotv1.ConvertRequest{
		SourceId:      rec.SnapshotID,
		SourceBackend: src,
		TargetId:      newID,
		TargetBackend: dst,
	})
	if err != nil {
		_ = updateSnapshotFields(ctx, newID, map[string]any{"status": StatusFailed, "last_error": err.Error()})
		return result, err
	}
	values := map[string]any{"status": StatusReady, "last_error": ""}
	if resp != nil && resp.GetRootfsSizeBytes() > 0 && row.RootfsSizeBytesAtSnapshot == 0 {
		values["rootfs_size_bytes_at_snapshot"] = resp.GetRootfsSizeBytes()
	}
	if constants.IsRemoteTrackedBackend(dst) {
		values["remote_status"] = constants.RemoteStatusReady
	}
	if err := updateSnapshotFields(ctx, newID, values); err != nil {
		return result, err
	}
	replica := replicaForConverted(node, rec.InstanceType, rec.RootfsArtifactID, replicas)
	if err := UpsertReplica(ctx, newID, rec.InstanceType, replica); err != nil {
		return result, err
	}
	if displayName != "" {
		if err := updateSnapshotFields(ctx, rec.SnapshotID, map[string]any{"display_name": ""}); err != nil {
			return result, fmt.Errorf("converted snapshot %s but failed to clear the previous name: %w", newID, err)
		}
	}
	return result, nil
}

func normalizeConvertBackend(raw string) (string, error) {
	normalized, err := constants.NormalizeSnapshotBackend(raw)
	if err != nil {
		return "", err
	}
	if !convertibleSnapshotBackend(normalized) {
		return "", fmt.Errorf("%w: %s", ErrConvertUnsupportedBackend, normalized)
	}
	return normalized, nil
}

func replicaForConverted(node convertNode, instanceType, artifactID string, rows []models.TemplateReplica) ReplicaStatus {
	out := ReplicaStatus{
		NodeID:       node.NodeID,
		NodeIP:       node.NodeIP,
		InstanceType: instanceType,
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   artifactID,
	}
	for _, row := range rows {
		if row.NodeID != node.NodeID || row.Status != ReplicaStatusReady {
			continue
		}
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
		break
	}
	return out
}

func pickConvertNode(src, dst, originID string, replicas []convertReplica) (convertNode, error) {
	convertRandMu.Lock()
	defer convertRandMu.Unlock()
	return SelectConvertNode(src, dst, originID, replicas, listConvertNodesFn(), convertRand)
}

func listConvertNodes() []convertNode {
	// 0 means "return no nodes" in collectCacheNodes. -1 is the unlimited
	// query every other caller uses.
	raw := localcache.GetHealthyNodes(-1)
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

func newConvertedSnapshotID() string {
	return "snap-" + strings.ReplaceAll(uuid.New().String(), "-", "")[:24]
}

func resolveSnapshotConvertID(ctx context.Context, sourceID string) (string, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return "", ErrSnapshotNotFound
	}
	if rec, err := getSnapshotRecord(ctx, sourceID); err == nil {
		return rec.SnapshotID, nil
	} else if !errors.Is(err, ErrSnapshotNotFound) {
		return "", err
	}
	rows, err := listSnapshotRecords(ctx)
	if err != nil {
		return "", err
	}
	match := ""
	for _, row := range rows {
		if strings.TrimSpace(row.DisplayName) != sourceID || row.Status != StatusReady {
			continue
		}
		if match != "" {
			return "", fmt.Errorf("snapshot name %q is ambiguous", sourceID)
		}
		match = row.SnapshotID
	}
	if match == "" {
		return "", ErrSnapshotNotFound
	}
	return match, nil
}

func rewriteConvertRequestJSON(raw, newID, backend, alias string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "{}"
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return raw
	}
	req["backend"] = backend
	ann, _ := req["annotations"].(map[string]any)
	if ann == nil {
		ann = map[string]any{}
	}
	ann[constants.CubeAnnotationStorageBackend] = backend
	ann[constants.CubeAnnotationAppSnapshotTemplateID] = newID
	// The converted cubestor package is stored under the new template id.
	// A copied variant policy would make the next create look for a
	// host-fact directory that was never built.
	if backend == constants.SnapshotBackendCubestor {
		delete(ann, constants.CubeAnnotationJFSTemplateVariantID)
		delete(ann, constants.CubeAnnotationJFSTemplateVariantPolicy)
	}
	if strings.TrimSpace(alias) != "" {
		ann[constants.CubeAnnotationAppSnapshotTemplateAlias] = alias
	} else {
		delete(ann, constants.CubeAnnotationAppSnapshotTemplateAlias)
	}
	req["annotations"] = ann
	out, err := json.Marshal(req)
	if err != nil {
		return raw
	}
	return string(out)
}
