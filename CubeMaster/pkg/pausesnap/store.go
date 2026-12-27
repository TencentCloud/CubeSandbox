// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package pausesnap persists the thin pause binding on Master: sandboxID ↔
// snapshotID ↔ node, plus backend / remote_status. Recreate metadata
// (sandbox_spec.json) is packed with the snapshot on Cubelet for same-/cross-
// node Resume; it is not stored in Master DB.
package pausesnap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"gorm.io/gorm"
)

const (
	// KindPauseSnapshot is the logical kind returned by GetTemplateKind for
	// pause bindings. Pause rows no longer live in t_cube_template_definition.
	KindPauseSnapshot = "pause_snapshot"
	// StatusReady marks a completed pause: the shim is gone and the sandbox
	// exists only as this binding plus the node-local package.
	StatusReady = "READY"
	statusReady = StatusReady
	// StatusResuming records a possible Create dispatch. It has no timeout:
	// an expired operation lock is not evidence that the target did not start.
	StatusResuming = "RESUMING"
	// StatusCreating marks a pause in flight: the binding is written before the
	// node call and completed or failed after it.
	StatusCreating = "CREATING"
	statusCreating = StatusCreating
	// StatusFailed is a terminal Pause failure. Binding and sandbox proxy are
	// kept so the user can see the failure; Resume is rejected until Delete.
	StatusFailed = "FAILED"
	statusFailed = StatusFailed
	// StatusDeleteFailed marks a Delete whose node-side cleanup failed: the
	// shim is gone but the pause package is still on the node, so the binding
	// stays as the record of what has to be swept. Distinct from StatusFailed,
	// which says Pause itself failed and the shim is still alive.
	StatusDeleteFailed = "DELETE_FAILED"
	statusDeleteFailed = StatusDeleteFailed
	snapshotIDPrefix   = "snap-"
)

var (
	mu     sync.RWMutex
	gormDB *gorm.DB

	ErrNotReady = errors.New("pausesnap store not initialized")
	ErrNotFound = errors.New("pause snapshot not found")
)

// Init attaches to the shared Master DB. Safe to call multiple times.
func Init(database *gorm.DB) {
	mu.Lock()
	defer mu.Unlock()
	gormDB = database
}

func getDB() *gorm.DB {
	mu.RLock()
	defer mu.RUnlock()
	return gormDB
}

// GenerateSnapshotID matches the normal snapshot ID format (snap- + 24 hex).
func GenerateSnapshotID() string {
	return snapshotIDPrefix + strings.ReplaceAll(uuid.New().String(), "-", "")[:24]
}

// Record is the Master-side pause snapshot binding.
// Note: NodeIP returned by store reads is resolved to the node's live IP via
// localcache.ResolveNodeIP(row.NodeID, row.NodeIP), whereas ListOptions.HostID
// filters against the persisted columns (node_id = ? OR node_ip = ?); callers
// should pass the stable node_id when node IPs can change.
type Record struct {
	SandboxID           string
	SnapshotID          string
	NodeID              string
	NodeIP              string
	InstanceType        string
	Status              string
	LastError           string
	PluginVolumeIDs     []string
	Backend             string
	RemoteStatus        string
	OriginHostFactsJSON string
	OriginMachineType   string
	ExportUUIDs         string
	// RootfsArtifactID is the rootfs artifact the binding pins. Empty when the
	// sandbox runs on no Master-managed artifact or the binding has not been
	// backfilled yet.
	RootfsArtifactID string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// DerivedRemoteStatus returns the effective remote replication status to report
// for a pause binding across both Info and List views.
//
// MarkFailed updates status and last_error without touching remote_status, so a
// failed shared-backend binding still stores "pending" in the database; this
// helper maps that case to "failed" so callers never observe a permanent
// "pending" on a failed pause.
func DerivedRemoteStatus(rec *Record) string {
	if rec == nil {
		return ""
	}
	remoteStatus := strings.TrimSpace(rec.RemoteStatus)
	switch strings.ToUpper(strings.TrimSpace(rec.Status)) {
	case StatusFailed:
		if remoteStatus != "" {
			return constants.RemoteStatusFailed
		}
		return ""
	case StatusCreating, StatusReady, StatusDeleteFailed, StatusResuming:
		return remoteStatus
	default:
		return ""
	}
}

// ListOptions narrows List. Empty fields match every binding.
type ListOptions struct {
	// HostID matches either node_id or node_ip, mirroring how callers
	// address a node elsewhere in Master.
	HostID       string
	InstanceType string
}

// List returns pause bindings, newest first.
//
// This table is Master's source of truth for paused sandboxes: their shim is
// gone, so a node scan cannot be relied on to report them. Callers that page
// over nodes should still call this once and merge the full result.
func List(ctx context.Context, opts ListOptions) ([]*Record, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	query := client.WithContext(ctx).Table(constants.PauseSnapshotTableName)
	if host := strings.TrimSpace(opts.HostID); host != "" {
		query = query.Where("node_id = ? OR node_ip = ?", host, host)
	}
	if instanceType := strings.TrimSpace(opts.InstanceType); instanceType != "" {
		query = query.Where("instance_type = ? OR instance_type = ''", instanceType)
	}
	var rows []models.PauseSnapshotRecord
	if err := query.Order("updated_at desc").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Record, 0, len(rows))
	for i := range rows {
		out = append(out, recordFromModel(&rows[i]))
	}
	return out, nil
}

// Begin allocates snapshotID and inserts a CREATING pause binding. The binding
// pins the rootfs artifact named by the sandbox's persisted create spec, so
// the artifact outlives template deletion or rebuild until Resume or Delete.
func Begin(ctx context.Context, sandboxID, nodeID, nodeIP, instanceType, backend string) (string, error) {
	client := getDB()
	if client == nil {
		return "", ErrNotReady
	}
	ctx = context.WithoutCancel(ctx)
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return "", errors.New("sandboxID is required")
	}
	normalized, err := constants.NormalizeSnapshotBackend(backend)
	if err != nil {
		return "", err
	}
	if existing, err := GetBySandbox(ctx, sandboxID); err == nil && existing != nil {
		return "", fmt.Errorf("sandbox %s already has pause snapshot %s", sandboxID, existing.SnapshotID)
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}

	snapID := GenerateSnapshotID()
	row := &models.PauseSnapshotRecord{
		SnapshotID:          snapID,
		SandboxID:           sandboxID,
		NodeID:              strings.TrimSpace(nodeID),
		NodeIP:              strings.TrimSpace(nodeIP),
		InstanceType:        strings.TrimSpace(instanceType),
		Status:              statusCreating,
		Backend:             normalized,
		RemoteStatus:        constants.SnapshotRemoteStatus(normalized),
		OriginHostFactsJSON: freezeOriginHostFacts(ctx, nodeID),
		OriginMachineType:   nodemeta.NodeMachineType(nodeID, nodeIP),
		RootfsArtifactID:    rootfsArtifactPinAtPause(ctx, client, sandboxID),
	}
	if err := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).Create(row).Error; err != nil {
		return "", err
	}
	return snapID, nil
}

// ResumeDispatch records the target node and internal request ID of a
// dispatched resume so retries or deletes can safely reconcile an interrupted
// attempt without creating a duplicate VM.
type ResumeDispatch struct {
	NodeID    string `json:"resume_node_id"`
	NodeIP    string `json:"resume_node_ip"`
	RequestID string `json:"resume_request_id"`
}

// ParseResumeMarker decodes the dispatch metadata stored in LastError for a
// RESUMING binding.
func ParseResumeMarker(raw string) (ResumeDispatch, bool) {
	if strings.TrimSpace(raw) == "" {
		return ResumeDispatch{}, false
	}
	var d ResumeDispatch
	if err := json.Unmarshal([]byte(raw), &d); err != nil || d.NodeIP == "" || d.RequestID == "" {
		return ResumeDispatch{}, false
	}
	return d, true
}

// IsResumingOnLiveTarget reports whether rec is a RESUMING binding dispatched
// to a node other than the lost one that is not marked down. Unknown targets
// are treated as live (fail-safe) so an in-flight cross-node resume is kept.
func IsResumingOnLiveTarget(rec *Record, lostNodeID, lostNodeIP string) bool {
	if rec == nil || rec.Status != StatusResuming {
		return false
	}
	dispatch, ok := ParseResumeMarker(rec.LastError)
	if !ok {
		return false
	}
	lostNodeID = strings.TrimSpace(lostNodeID)
	lostNodeIP = strings.TrimSpace(lostNodeIP)
	sameLost := (lostNodeID != "" && dispatch.NodeID != "" && dispatch.NodeID == lostNodeID) ||
		(lostNodeIP != "" && dispatch.NodeIP != "" && dispatch.NodeIP == lostNodeIP)
	if sameLost {
		return false
	}
	return !localcache.IsNodeMarkedDown(dispatch.NodeID, dispatch.NodeIP)
}

// BeginResume reserves this READY generation for one specific Create. Preserve
// the snapshot origin; the pending target and internal RPC ID are recorded
// separately so operators or retries can reconcile a lost reply without redispatching.
func BeginResume(ctx context.Context, id, snap, targetNode, targetIP, request string) (string, error) {
	client := getDB()
	if client == nil {
		return "", ErrNotReady
	}
	if id == "" || snap == "" || targetNode == "" || targetIP == "" || request == "" {
		return "", errors.New("missing resume dispatch identity")
	}
	marker, err := json.Marshal(ResumeDispatch{NodeID: targetNode, NodeIP: targetIP, RequestID: request})
	if err != nil || len(marker) > 1024 {
		return "", errors.New("invalid resume dispatch identity")
	}
	res := client.WithContext(ctx).Model(&models.PauseSnapshotRecord{}).
		Where("sandbox_id = ? AND snapshot_id = ? AND status = ?", id, snap, StatusReady).
		Updates(map[string]any{"status": StatusResuming, "last_error": string(marker)})
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected != 1 {
		return "", ErrNotFound
	}
	return string(marker), nil
}

// RevertResume restores a RESUMING reservation back to READY when the target
// Create deterministically failed before starting or was confirmed cleaned up.
func RevertResume(ctx context.Context, id, snap, marker string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	if id == "" || snap == "" || marker == "" {
		return ErrNotFound
	}
	res := client.WithContext(ctx).Model(&models.PauseSnapshotRecord{}).
		Where("sandbox_id = ? AND snapshot_id = ? AND status = ? AND last_error = ?", id, snap, StatusResuming, marker).
		Updates(map[string]any{"status": StatusReady, "last_error": ""})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// FinishResume consumes only the attempt whose new route was published.
func FinishResume(ctx context.Context, id, snap, marker string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	if marker == "" {
		return ErrNotFound
	}
	res := client.WithContext(ctx).Where("sandbox_id = ? AND snapshot_id = ? AND status = ? AND last_error = ?", id, snap, StatusResuming, marker).Delete(&models.PauseSnapshotRecord{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// Complete marks the pause snapshot READY and records the node + plugin volumes.
// JFS and cubestor track writeback readiness without UUIDs because their
// namespace is shared. CubeMaster does not query Cubelet here.
func Complete(ctx context.Context, sandboxID, snapshotID, nodeID, nodeIP, instanceType string, pluginVolumeIDs []string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	ctx = context.WithoutCancel(ctx)
	sandboxID = strings.TrimSpace(sandboxID)
	snapshotID = strings.TrimSpace(snapshotID)
	nodeID = strings.TrimSpace(nodeID)
	if sandboxID == "" || snapshotID == "" {
		return errors.New("sandboxID and snapshotID are required")
	}
	updates := map[string]any{
		"status":        statusReady,
		"last_error":    "",
		"node_id":       nodeID,
		"node_ip":       strings.TrimSpace(nodeIP),
		"instance_type": strings.TrimSpace(instanceType),
		"updated_at":    gorm.Expr("CURRENT_TIMESTAMP"),
	}
	if raw, err := json.Marshal(uniqueNonEmpty(pluginVolumeIDs)); err == nil {
		updates["plugin_volume_ids"] = string(raw)
	}
	var existing models.PauseSnapshotRecord
	if err := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ? AND sandbox_id = ?", snapshotID, sandboxID).
		First(&existing).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if constants.IsRemoteTrackedBackend(existing.Backend) {
		updates["remote_status"] = constants.RemoteStatusInProgress
	}
	res := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ? AND sandbox_id = ? AND status IN ?", snapshotID, sandboxID, []string{statusCreating, statusFailed, statusReady}).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: %s", ErrNotFound, snapshotID)
	}
	return nil
}

// MarkFailed records a terminal Pause failure without deleting the binding or
// asking Cubelet to drop local snap/sandbox rows. Used when Pause RPC fails or
// times out: do not undo in-flight Cubelet work.
func MarkFailed(ctx context.Context, sandboxID, snapshotID, errMsg string) {
	MarkFailedWithVolumes(ctx, sandboxID, snapshotID, errMsg, nil)
}

// MarkFailedWithVolumes records a Pause failure and its already-released volumes.
func MarkFailedWithVolumes(ctx context.Context, sandboxID, snapshotID, errMsg string, volumeIDs []string) {
	client := getDB()
	if client == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	sandboxID = strings.TrimSpace(sandboxID)
	snapshotID = strings.TrimSpace(snapshotID)
	errMsg = strings.TrimSpace(errMsg)
	if sandboxID == "" || snapshotID == "" {
		return
	}
	if errMsg == "" {
		errMsg = "pause failed"
	}
	if len(errMsg) > 1024 {
		errMsg = errMsg[:1024]
	}
	updates := map[string]any{
		"status":     statusFailed,
		"last_error": errMsg,
		"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
	}
	if ids := uniqueNonEmpty(volumeIDs); len(ids) > 0 {
		if raw, err := json.Marshal(ids); err == nil {
			updates["plugin_volume_ids"] = string(raw)
		}
	}
	res := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ? AND sandbox_id = ? AND status IN ?",
			snapshotID, sandboxID, []string{statusCreating, statusFailed}).
		Updates(updates)
	if res.Error != nil {
		log.G(ctx).Warnf("pausesnap.MarkFailed sandbox=%s snap=%s: %v", sandboxID, snapshotID, res.Error)
	}
}

// MarkDeleteFailed records that Delete tore down the sandbox but could not
// clear the pause package on the node. The binding is kept on purpose: it is
// the only thing that still names the leftover package, and Delete is
// idempotent, so a later retry (manual or from the lifecycle sweeper) resumes
// from here once the node can drop the objects.
func MarkDeleteFailed(ctx context.Context, sandboxID, snapshotID, errMsg string) {
	client := getDB()
	if client == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	sandboxID = strings.TrimSpace(sandboxID)
	snapshotID = strings.TrimSpace(snapshotID)
	if sandboxID == "" || snapshotID == "" {
		return
	}
	errMsg = strings.TrimSpace(errMsg)
	if errMsg == "" {
		errMsg = "delete pause snapshot failed"
	}
	if len(errMsg) > 1024 {
		errMsg = errMsg[:1024]
	}
	res := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ? AND sandbox_id = ? AND status IN ?", snapshotID, sandboxID,
			[]string{statusReady, statusFailed, statusCreating, statusDeleteFailed}).
		Updates(map[string]any{
			"status":     statusDeleteFailed,
			"last_error": errMsg,
			"updated_at": gorm.Expr("CURRENT_TIMESTAMP"),
		})
	if res.Error != nil {
		log.G(ctx).Warnf("pausesnap.MarkDeleteFailed sandbox=%s snap=%s: %v", sandboxID, snapshotID, res.Error)
	}
}

// Abort removes a CREATING pause binding. Prefer MarkFailed for terminal
// Pause failures where Cubelet work may have started. Abort is for cases where
// the sandbox is still RUNNING and Pause can be retried: stale bindings after
// resume (see clearStalePauseBindingIfRunning), and busy rejects (open exec
// sessions) before the MicroVM is frozen.
func Abort(ctx context.Context, sandboxID, snapshotID string) {
	client := getDB()
	if client == nil {
		return
	}
	sandboxID = strings.TrimSpace(sandboxID)
	snapshotID = strings.TrimSpace(snapshotID)
	if sandboxID == "" || snapshotID == "" {
		return
	}
	if err := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ? AND sandbox_id = ? AND status = ?",
			snapshotID, sandboxID, statusCreating).
		Delete(&models.PauseSnapshotRecord{}).Error; err != nil {
		log.G(ctx).Warnf("pausesnap.Abort delete failed sandbox=%s snap=%s: %v", sandboxID, snapshotID, err)
	}
}

// ListBySandboxes returns the latest pause binding per sandbox for sandboxIDs
// in a single query.
func ListBySandboxes(ctx context.Context, sandboxIDs []string) (map[string]*Record, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	out := make(map[string]*Record, len(sandboxIDs))
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	var rows []models.PauseSnapshotRecord
	if err := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("sandbox_id IN ?", sandboxIDs).
		Order("updated_at desc").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		if _, exists := out[rows[i].SandboxID]; exists {
			continue
		}
		out[rows[i].SandboxID] = recordFromModel(&rows[i])
	}
	return out, nil
}

// GetBySandbox returns the pause snapshot binding for a sandbox.
func GetBySandbox(ctx context.Context, sandboxID string) (*Record, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, errors.New("sandboxID is required")
	}
	var row models.PauseSnapshotRecord
	err := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("sandbox_id = ?", sandboxID).
		Order("updated_at desc").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return recordFromModel(&row), nil
}

// GetBySnapshotID returns the pause binding for a snapshot id.
func GetBySnapshotID(ctx context.Context, snapshotID string) (*Record, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return nil, errors.New("snapshotID is required")
	}
	var row models.PauseSnapshotRecord
	err := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ?", snapshotID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return recordFromModel(&row), nil
}

func recordFromModel(row *models.PauseSnapshotRecord) *Record {
	if row == nil {
		return nil
	}
	return &Record{
		SandboxID:           row.SandboxID,
		SnapshotID:          row.SnapshotID,
		NodeID:              row.NodeID,
		NodeIP:              localcache.ResolveNodeIP(row.NodeID, row.NodeIP),
		InstanceType:        row.InstanceType,
		Status:              row.Status,
		LastError:           strings.TrimSpace(row.LastError),
		PluginVolumeIDs:     pluginVolumeIDsFromJSON(row.PluginVolumeIDs),
		Backend:             row.Backend,
		RemoteStatus:        row.RemoteStatus,
		OriginHostFactsJSON: row.OriginHostFactsJSON,
		OriginMachineType:   row.OriginMachineType,
		ExportUUIDs:         row.ExportUUIDs,
		RootfsArtifactID:    rootfsArtifactIDValue(row.RootfsArtifactID),
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
}

func freezeOriginHostFacts(ctx context.Context, nodeID string) string {
	facts, ok := nodemeta.GetNodeHostFacts(ctx, nodeID)
	if !ok || facts == nil {
		facts, ok = nodemeta.GetPersistedNodeHostFacts(ctx, nodeID)
		if !ok || facts == nil {
			return ""
		}
	}
	return nodemeta.RestoreMatchFactsJSON(facts)
}

func pluginVolumeIDsFromJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return uniqueNonEmpty(ids)
}

// VolumeReleaseIgnores returns the pause-based exclusions for a node volume release.
func VolumeReleaseIgnores(records map[string]*Record) ([]string, map[string]map[string]struct{}) {
	var ignoredSandboxes []string
	ignoredVolumes := make(map[string]map[string]struct{})
	for id, rec := range records {
		if rec == nil || strings.TrimSpace(rec.SnapshotID) == "" {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(rec.Status)) {
		case StatusReady:
			ignoredSandboxes = append(ignoredSandboxes, id)
		case StatusFailed:
			if ids := uniqueNonEmpty(rec.PluginVolumeIDs); len(ids) > 0 {
				set := make(map[string]struct{}, len(ids))
				for _, vol := range ids {
					set[vol] = struct{}{}
				}
				ignoredVolumes[id] = set
			}
		}
	}
	sort.Strings(ignoredSandboxes)
	return ignoredSandboxes, ignoredVolumes
}

func uniqueNonEmpty(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// Delete removes the pause-snapshot binding (best-effort GC after Resume).
func Delete(ctx context.Context, snapshotID string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return errors.New("snapshotID is required")
	}
	res := client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ? AND status <> ?", snapshotID, StatusResuming).
		Delete(&models.PauseSnapshotRecord{})
	if res.Error != nil || res.RowsAffected != 0 {
		return res.Error
	}
	var reserved int64
	if err := client.WithContext(ctx).Model(&models.PauseSnapshotRecord{}).
		Where("snapshot_id = ? AND status = ?", snapshotID, StatusResuming).Count(&reserved).Error; err != nil {
		return err
	}
	if reserved != 0 {
		return errors.New("resume dispatch pending reconciliation")
	}
	return nil
}

// DeleteForLostNode removes any pause binding, including an interrupted RESUMING row,
// when the node owning the sandbox is confirmed lost.
func DeleteForLostNode(ctx context.Context, snapshotID string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return errors.New("snapshotID is required")
	}
	return client.WithContext(ctx).Table(constants.PauseSnapshotTableName).
		Where("snapshot_id = ?", snapshotID).
		Delete(&models.PauseSnapshotRecord{}).Error
}
