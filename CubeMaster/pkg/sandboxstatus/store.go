// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package sandboxstatus stores the control-plane restart status of a sandbox.
// Schema lives in pkgs/cubedb/migrate. A missing or stale row never blocks
// the node from restarting.
package sandboxstatus

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/sandboxrestart"
	"gorm.io/gorm"
)

var (
	ErrNotFound = errors.New("sandbox status not found")
	ErrNotReady = errors.New("sandbox status store is not initialized")
	// ErrTombstone means the sandbox was deleted; a move must not revive it.
	ErrTombstone = errors.New("sandbox status row is a tombstone")
	// ErrStaleMove means another owner already advanced the row.
	ErrStaleMove = errors.New("sandbox status owner epoch is newer")
)

var (
	dbMu sync.RWMutex
	db   *gorm.DB
)

// Init caches the shared gorm handle. The table is created by cubedb migrations.
func Init(client *gorm.DB) error {
	if client == nil {
		return errors.New("sandboxstatus.Init: nil db")
	}
	dbMu.Lock()
	db = client
	dbMu.Unlock()
	return nil
}

func getDB() *gorm.DB {
	dbMu.RLock()
	defer dbMu.RUnlock()
	return db
}

// DisplayPolicy rewrites the on-wire RESTART_POLICY_* value to the k8s name
// users send and read. Unknown text is left as-is.
func DisplayPolicy(raw string) string {
	return sandboxrestart.Display(raw)
}

// UpsertResult is the outcome of one node status report.
type UpsertResult struct {
	// Applied is true only when a row was created or updated.
	Applied bool
	// PrevState is the restart state stored before this report.
	PrevState string
	// Revoked is non-empty when this node no longer owns the sandbox. The
	// value is the reason ("moved" / "deleted"); the node must reclaim its
	// local copy. Nothing was written in that case.
	Revoked string
}

// Upsert writes one report. See UpsertWithPending for the batch-friendly form.
func Upsert(ctx context.Context, rec *models.SandboxStatus) (UpsertResult, error) {
	if rec == nil {
		return UpsertResult{}, errors.New("sandboxstatus.Upsert: nil record")
	}
	pending, err := pendingReclaim(ctx, strings.TrimSpace(rec.HostID), strings.TrimSpace(rec.SandboxID))
	if err != nil {
		return UpsertResult{}, err
	}
	return UpsertWithPending(ctx, rec, pending)
}

// UpsertWithPending writes rec when this node still owns the sandbox and the
// report is newer than the stored row. Ownership outranks status_seq: a stale
// owner can never overwrite the new owner's row. Callers that already fetched
// reclaim intents pass them in, so a batch does not query per item.
func UpsertWithPending(ctx context.Context, rec *models.SandboxStatus, pending *models.NodePendingReclaim) (UpsertResult, error) {
	client := getDB()
	if client == nil {
		return UpsertResult{}, ErrNotReady
	}
	if rec == nil || strings.TrimSpace(rec.SandboxID) == "" {
		return UpsertResult{}, errors.New("sandboxstatus.Upsert: sandbox_id is required")
	}
	rec.SandboxID = strings.TrimSpace(rec.SandboxID)
	if rec.ReportedAt.IsZero() {
		rec.ReportedAt = time.Now()
	}
	rec.RestartPolicy = DisplayPolicy(rec.RestartPolicy)

	// A node that was told to reclaim a sandbox must not keep reporting it
	// back to life, even before it finishes the local destroy. A report from a
	// newer generation supersedes an older intent: the pending row describes
	// the copy this node still holds, not the new owner.
	if pending != nil && pending.OwnerEpoch >= rec.OwnerEpoch {
		return UpsertResult{Revoked: pendingReasonOrDefault(pending.Reason)}, nil
	}

	var existing models.SandboxStatus
	err := client.WithContext(ctx).Unscoped().
		Where("sandbox_id = ?", rec.SandboxID).
		First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = client.WithContext(ctx).Create(rec).Error
		if err == nil {
			return UpsertResult{Applied: true}, nil
		}
		if !isDuplicateKey(err) {
			return UpsertResult{}, err
		}
		err = client.WithContext(ctx).Unscoped().
			Where("sandbox_id = ?", rec.SandboxID).
			First(&existing).Error
	}
	if err != nil {
		return UpsertResult{}, err
	}
	if existing.DeletedAt.Valid {
		return UpsertResult{PrevState: existing.RestartState, Revoked: "deleted"}, nil
	}
	if rec.OwnerEpoch < existing.OwnerEpoch {
		return UpsertResult{PrevState: existing.RestartState, Revoked: "moved"}, nil
	}
	// Two live owners of the same non-zero generation: the stored host is the
	// owner. seq cannot promote a different host into ownership.
	if rec.OwnerEpoch == existing.OwnerEpoch && existing.OwnerEpoch > 0 &&
		strings.TrimSpace(existing.HostID) != "" && strings.TrimSpace(rec.HostID) != "" &&
		strings.TrimSpace(existing.HostID) != strings.TrimSpace(rec.HostID) {
		return UpsertResult{PrevState: existing.RestartState, Revoked: "moved"}, nil
	}
	if rec.OwnerEpoch == existing.OwnerEpoch && existing.StatusSeq >= rec.StatusSeq {
		return UpsertResult{PrevState: existing.RestartState}, nil
	}
	// Preserve monotonic restart_count across cross-node moves where the new
	// node starts from local restart_count=0 after SetPlacement incremented it.
	if rec.RestartCount < existing.RestartCount {
		rec.RestartCount = existing.RestartCount
	}
	// The WHERE keeps a destroy that lands between the read and the write
	// from being overwritten. RowsAffected 0 means the row was deleted or
	// a newer report won under the same ownership generation.
	q := client.WithContext(ctx).Model(&models.SandboxStatus{}).
		Where("id = ? AND deleted_at IS NULL AND owner_epoch <= ?", existing.ID, rec.OwnerEpoch)
	if rec.OwnerEpoch == existing.OwnerEpoch {
		q = client.WithContext(ctx).Model(&models.SandboxStatus{}).
			Where("id = ? AND deleted_at IS NULL AND owner_epoch = ? AND status_seq < ? AND host_id = ?",
				existing.ID, rec.OwnerEpoch, rec.StatusSeq, existing.HostID)
	}
	tx := q.Updates(statusUpdates(rec))
	if tx.Error != nil {
		return UpsertResult{PrevState: existing.RestartState}, tx.Error
	}
	return UpsertResult{Applied: tx.RowsAffected > 0, PrevState: existing.RestartState}, nil
}

// SetPlacement advances the status row to a new owner before the target's
// first report. It is a compare-and-set on owner_epoch: an older writer can
// never regress a newer move. status_seq is reset to -1 so the target's first
// report (seq 0) is accepted. A soft-deleted row is a tombstone and returns
// ErrTombstone instead of silently creating a live row. restartPolicy is
// stored as given, never defaulted to "Never".
func SetPlacement(ctx context.Context, sandboxID, hostID string, ownerEpoch int64, restoreSource, evacuatedFrom, restartPolicy string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	if sandboxID == "" {
		return errors.New("sandboxstatus.SetPlacement: sandbox_id is required")
	}
	if ownerEpoch < 0 {
		return errors.New("sandboxstatus.SetPlacement: owner_epoch must be non-negative")
	}
	updates := map[string]any{
		"host_id":        hostID,
		"owner_epoch":    ownerEpoch,
		"status_seq":     int64(-1),
		"restart_count":  gorm.Expr("restart_count + 1"),
		"restore_source": restoreSource,
		"evacuated_from": evacuatedFrom,
		"reported_at":    time.Now(),
	}
	tx := client.WithContext(ctx).Model(&models.SandboxStatus{}).
		Where("sandbox_id = ? AND deleted_at IS NULL AND owner_epoch < ?", sandboxID, ownerEpoch).
		Updates(updates)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected > 0 {
		return nil
	}

	var existing models.SandboxStatus
	err := client.WithContext(ctx).Unscoped().
		Where("sandbox_id = ?", sandboxID).
		First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		policy := ""
		if strings.TrimSpace(restartPolicy) != "" {
			policy = DisplayPolicy(restartPolicy)
		}
		// No row: an old sandbox that never reported. Create the minimum the
		// ownership batch needs so the target is immediately the owner.
		rec := &models.SandboxStatus{
			SandboxID:     sandboxID,
			HostID:        hostID,
			OwnerEpoch:    ownerEpoch,
			StatusSeq:     -1,
			RestartCount:  1,
			RestoreSource: restoreSource,
			EvacuatedFrom: evacuatedFrom,
			RestartPolicy: policy,
			ReportedAt:    time.Now(),
		}
		if cerr := client.WithContext(ctx).Create(rec).Error; cerr != nil {
			if !isDuplicateKey(cerr) {
				return cerr
			}
			if rerr := client.WithContext(ctx).Unscoped().
				Where("sandbox_id = ?", sandboxID).
				First(&existing).Error; rerr != nil {
				return rerr
			}
		} else {
			return nil
		}
	} else if err != nil {
		return err
	}

	if existing.DeletedAt.Valid {
		return ErrTombstone
	}
	if existing.OwnerEpoch == ownerEpoch && strings.TrimSpace(existing.HostID) == hostID {
		return nil
	}
	return ErrStaleMove
}

// OwnerEpoch returns the ownership generation stored for a sandbox, or 0.
func OwnerEpoch(ctx context.Context, sandboxID string) int64 {
	rec, err := Get(ctx, sandboxID)
	if err != nil || rec == nil {
		return 0
	}
	return rec.OwnerEpoch
}

func pendingReasonOrDefault(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "moved"
	}
	return reason
}

// pendingReclaim is a seam so the status package does not take a hard
// dependency on the reclaim store at test time.
var pendingReclaim = func(ctx context.Context, nodeID, sandboxID string) (*models.NodePendingReclaim, error) {
	return nil, nil
}

// SetPendingReclaimLookup wires the pending-reclaim lookup. It is called from
// the reclaim store's Init so a package-level import cycle stays impossible.
func SetPendingReclaimLookup(fn func(ctx context.Context, nodeID, sandboxID string) (*models.NodePendingReclaim, error)) {
	if fn != nil {
		pendingReclaim = fn
	}
}

func exitCodeColumn(code *int32) any {
	if code == nil {
		return gorm.Expr("NULL")
	}
	return *code
}

func statusUpdates(rec *models.SandboxStatus) map[string]any {
	return map[string]any{
		"host_id":                    rec.HostID,
		"phase":                      rec.Phase,
		"restart_policy":             rec.RestartPolicy,
		"restart_state":              rec.RestartState,
		"restart_count":              rec.RestartCount,
		"last_exit_code":             exitCodeColumn(rec.LastExitCode),
		"last_exit_reason":           rec.LastExitReason,
		"last_finished_at":           rec.LastFinishedAt,
		"last_restart_at":            rec.LastRestartAt,
		"last_successful_restart_at": rec.LastSuccessfulRestartAt,
		"last_failed_restart_at":     rec.LastFailedRestartAt,
		"next_restart_at":            rec.NextRestartAt,
		"status_seq":                 rec.StatusSeq,
		"owner_epoch":                rec.OwnerEpoch,
		"reported_at":                rec.ReportedAt,
	}
}

// Get returns the live status row. Soft-deleted rows are not found.
func Get(ctx context.Context, sandboxID string) (*models.SandboxStatus, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, errors.New("sandboxstatus.Get: sandbox_id is required")
	}
	var rec models.SandboxStatus
	err := client.WithContext(ctx).
		Where("sandbox_id = ?", sandboxID).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// BatchGet returns live rows for the given ids. Missing ids are omitted.
func BatchGet(ctx context.Context, sandboxIDs []string) (map[string]*models.SandboxStatus, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	ids := make([]string, 0, len(sandboxIDs))
	for _, id := range sandboxIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	out := map[string]*models.SandboxStatus{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []models.SandboxStatus
	if err := client.WithContext(ctx).Where("sandbox_id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].SandboxID] = &rows[i]
	}
	return out, nil
}

// SoftDelete marks the row deleted. A missing row becomes a tombstone so a
// later report cannot create a live row for a sandbox that is already gone.
func SoftDelete(ctx context.Context, sandboxID string) error {
	client := getDB()
	if client == nil {
		return nil
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return errors.New("sandboxstatus.SoftDelete: sandbox_id is required")
	}
	res := client.WithContext(ctx).
		Where("sandbox_id = ?", sandboxID).
		Delete(&models.SandboxStatus{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	var existing models.SandboxStatus
	err := client.WithContext(ctx).Unscoped().
		Where("sandbox_id = ?", sandboxID).
		First(&existing).Error
	if err == nil || !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	now := time.Now()
	tomb := &models.SandboxStatus{
		SandboxID:     sandboxID,
		RestartPolicy: "Never",
		StatusSeq:     math.MaxInt64,
		ReportedAt:    now,
	}
	tomb.DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
	err = client.WithContext(ctx).Create(tomb).Error
	if isDuplicateKey(err) {
		return nil
	}
	return err
}

func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "1062") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key")
}

// TableName is the physical table, exported for purge registration checks.
func TableName() string {
	return constants.SandboxStatusTableName
}
