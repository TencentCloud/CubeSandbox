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
	// A matching node receipt is durable. Retry only Master bookkeeping, never
	// Resume or a second node Destroy. Drain these records before rollback.
	statusExpiryConfirmed = "EXPIRY_CONFIRMED"
	snapshotIDPrefix      = "snap-"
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
	IdlePolicyID        string
	IdleKillDueAtMS     *int64
	PluginVolumeIDs     []string
	Backend             string
	RemoteStatus        string
	OriginHostFactsJSON string
	ExportUUIDs         string
	CreatedAt           time.Time
	UpdatedAt           time.Time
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

// Begin allocates snapshotID and inserts a CREATING pause binding.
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
// S3 requires export_uuids; JFS tracks writeback readiness without UUIDs
// because its namespace is shared. CubeMaster does not query Cubelet here.
func Complete(ctx context.Context, sandboxID, snapshotID, nodeID, nodeIP, instanceType string, pluginVolumeIDs []string, exportUUIDs string) error {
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
		if constants.IsJFSBackend(existing.Backend) {
			updates["export_uuids"] = ""
			updates["remote_status"] = constants.RemoteStatusInProgress
		} else if raw := strings.TrimSpace(exportUUIDs); raw != "" {
			updates["export_uuids"] = raw
			updates["remote_status"] = constants.RemoteStatusInProgress
		} else {
			updates["export_uuids"] = ""
			updates["remote_status"] = constants.RemoteStatusFailed
		}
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
		IdlePolicyID:        row.IdlePolicyID,
		IdleKillDueAtMS:     row.IdleKillDueAtMS,
		LastError:           strings.TrimSpace(row.LastError),
		PluginVolumeIDs:     pluginVolumeIDsFromJSON(row.PluginVolumeIDs),
		Backend:             row.Backend,
		RemoteStatus:        row.RemoteStatus,
		OriginHostFactsJSON: row.OriginHostFactsJSON,
		ExportUUIDs:         row.ExportUUIDs,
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

// SetIdleExpiry records the effective policy on this READY generation. A nil
// deadline disables expiry, including for a previously armed binding. Callers
// serialize the authority write and this projection with the sandbox lock.
func SetIdleExpiry(ctx context.Context, sandboxID, snapshotID, policyID string, dueAtMS *int64) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	if sandboxID == "" || snapshotID == "" || policyID == "" || (dueAtMS != nil && *dueAtMS <= 0) {
		return errors.New("invalid pause expiry binding")
	}
	res := client.WithContext(ctx).Model(&models.PauseSnapshotRecord{}).
		Where("sandbox_id = ? AND snapshot_id = ? AND status = ?", sandboxID, snapshotID, StatusReady).
		Updates(map[string]any{"idle_policy_id": policyID, "idle_kill_due_at_ms": dueAtMS})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// DueBinding is a work hint, never authorization to delete. Re-read both the
// authoritative policy and the current binding under the sandbox lock.
type DueBinding struct {
	SandboxID       string
	SnapshotID      string
	NodeID          string
	IdlePolicyID    string
	IdleKillDueAtMS int64 `gorm:"column:idle_kill_due_at_ms"`
}

const duePageSize = 16

// listDue uses a stable keyset (including a unique tiebreaker) rather than an
// offset: deleting or retaining earlier entries must not starve later pages.
func listDue(ctx context.Context, nowMS int64, after *DueBinding) ([]DueBinding, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	q := client.WithContext(ctx).Model(&models.PauseSnapshotRecord{}).
		Select("sandbox_id, snapshot_id, node_id, idle_policy_id, idle_kill_due_at_ms").
		Where("status IN ? AND idle_kill_due_at_ms > 0 AND idle_kill_due_at_ms <= ? AND idle_policy_id <> '' AND node_id <> ''", []string{StatusReady, statusExpiryConfirmed}, nowMS)
	if after != nil {
		q = q.Where("(idle_kill_due_at_ms, snapshot_id) > (?, ?)", after.IdleKillDueAtMS, after.SnapshotID)
	}
	var page []DueBinding
	err := q.Order("idle_kill_due_at_ms, snapshot_id").Limit(duePageSize).Find(&page).Error
	return page, err
}

// ExpiryCleanupConfirmed means the source acknowledged removing this exact
// snapshot and tombstone. Only Master-side bookkeeping may be retried.
func (r *Record) ExpiryCleanupConfirmed() bool {
	return r != nil && r.Status == statusExpiryConfirmed
}

// Matches requires every part of the hint to still identify the current due row.
func (d DueBinding) Matches(r *Record, nowMS int64) bool {
	return r != nil && (r.Status == StatusReady || r.ExpiryCleanupConfirmed()) && r.IdleKillDueAtMS != nil &&
		d.SandboxID != "" && d.SandboxID == r.SandboxID && d.SnapshotID != "" && d.SnapshotID == r.SnapshotID &&
		d.NodeID != "" && d.NodeID == r.NodeID && d.IdlePolicyID != "" && d.IdlePolicyID == r.IdlePolicyID &&
		d.IdleKillDueAtMS > 0 && d.IdleKillDueAtMS == *r.IdleKillDueAtMS && d.IdleKillDueAtMS <= nowMS
}

// RunExpiry polls just one indexed page per interval. Keep the cutoff fixed
// until that pass wraps, so a stream of new entries cannot postpone retries.
// Failed operations are retained; use a bounded local cooldown, not the
// authoritative deadline, for retry scheduling.
func RunExpiry(ctx context.Context, expire func(context.Context, DueBinding) error) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var after *DueBinding
	var cutoff int64
	retry := make(map[DueBinding]time.Time)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now := time.Now()
		if after == nil {
			cutoff = now.UnixMilli()
		}
		for key, until := range retry {
			if !until.After(now) {
				delete(retry, key)
			}
		}
		page, err := listDue(ctx, cutoff, after)
		if err != nil {
			log.G(ctx).Warnf("paused expiry: list due: %v", err)
			continue
		}
		for _, candidate := range page {
			if ctx.Err() != nil {
				return
			}
			if _, cooling := retry[candidate]; cooling {
				continue
			}
			op, cancel := context.WithTimeout(ctx, 45*time.Second)
			err := expire(op, candidate)
			cancel()
			if err != nil {
				log.G(ctx).Warnf("paused expiry: retaining sandbox=%s snap=%s: %v", candidate.SandboxID, candidate.SnapshotID, err)
				if len(retry) < 1024 {
					retry[candidate] = now.Add(5 * time.Minute)
				}
			}
		}
		if len(page) == duePageSize {
			after = &page[len(page)-1]
		} else {
			after = nil
		}
	}
}

// ConfirmDueBinding persists a matched node receipt before any Master cleanup.
func ConfirmDueBinding(ctx context.Context, d DueBinding) error {
	return changeDueBinding(ctx, d, false)
}

// DeleteDueBinding commits only a previously acknowledged row, after Master
// bookkeeping succeeds. Neither transition can touch a replacement snapshot.
func DeleteDueBinding(ctx context.Context, d DueBinding) error {
	return changeDueBinding(ctx, d, true)
}

func changeDueBinding(ctx context.Context, d DueBinding, complete bool) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	if d.SandboxID == "" || d.SnapshotID == "" || d.NodeID == "" || d.IdlePolicyID == "" || d.IdleKillDueAtMS <= 0 {
		return errors.New("invalid due binding")
	}
	q := client.WithContext(ctx).Model(&models.PauseSnapshotRecord{}).
		Where("sandbox_id = ? AND snapshot_id = ? AND node_id = ? AND idle_policy_id = ? AND idle_kill_due_at_ms = ?",
			d.SandboxID, d.SnapshotID, d.NodeID, d.IdlePolicyID, d.IdleKillDueAtMS)
	var res *gorm.DB
	if complete {
		res = q.Where("status = ?", statusExpiryConfirmed).Delete(&models.PauseSnapshotRecord{})
	} else {
		res = q.Where("status = ?", StatusReady).Update("status", statusExpiryConfirmed)
	}
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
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
