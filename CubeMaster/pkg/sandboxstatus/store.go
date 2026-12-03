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

// Upsert applies a newer status report. Reports from another host, a
// tombstone, or an older seq are ignored. It returns true when a row was
// created or updated.
func Upsert(ctx context.Context, rec *models.SandboxStatus) (bool, string, error) {
	client := getDB()
	if client == nil {
		return false, "", ErrNotReady
	}
	if rec == nil || strings.TrimSpace(rec.SandboxID) == "" {
		return false, "", errors.New("sandboxstatus.Upsert: sandbox_id is required")
	}
	rec.SandboxID = strings.TrimSpace(rec.SandboxID)
	if rec.ReportedAt.IsZero() {
		rec.ReportedAt = time.Now()
	}
	rec.RestartPolicy = DisplayPolicy(rec.RestartPolicy)

	var existing models.SandboxStatus
	err := client.WithContext(ctx).Unscoped().
		Where("sandbox_id = ?", rec.SandboxID).
		First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = client.WithContext(ctx).Create(rec).Error
		if err == nil {
			return true, "", nil
		}
		if !isDuplicateKey(err) {
			return false, "", err
		}
		err = client.WithContext(ctx).Unscoped().
			Where("sandbox_id = ?", rec.SandboxID).
			First(&existing).Error
	}
	if err != nil {
		return false, "", err
	}
	if existing.DeletedAt.Valid {
		return false, existing.RestartState, nil
	}
	// A stale owner cannot take the row back.
	if strings.TrimSpace(existing.HostID) != "" && strings.TrimSpace(rec.HostID) != "" &&
		strings.TrimSpace(existing.HostID) != strings.TrimSpace(rec.HostID) {
		return false, existing.RestartState, nil
	}
	if existing.StatusSeq >= rec.StatusSeq {
		return false, existing.RestartState, nil
	}
	// A move resets status_seq to -1: only the new owner's first report keeps
	// the pre-move count.
	if existing.StatusSeq < 0 && rec.RestartCount < existing.RestartCount {
		rec.RestartCount = existing.RestartCount
	}
	// Pin a same-host report and do not overwrite a concurrent destroy.
	q := client.WithContext(ctx).Model(&models.SandboxStatus{}).
		Where("id = ? AND deleted_at IS NULL AND status_seq < ?", existing.ID, rec.StatusSeq)
	if strings.TrimSpace(existing.HostID) != "" {
		q = q.Where("host_id = ?", existing.HostID)
	}
	tx := q.Updates(statusUpdates(rec))
	if tx.Error != nil {
		return false, existing.RestartState, tx.Error
	}
	return tx.RowsAffected > 0, existing.RestartState, nil
}

// UpdateHost moves the status row to a new owner and resets status_seq so the
// target's first report is accepted. A tombstone is never revived.
func UpdateHost(ctx context.Context, sandboxID, hostID, restartPolicy string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	return updateHostWithDB(ctx, client, sandboxID, hostID, restartPolicy)
}

// UpdateHostTx applies UpdateHost on a caller-owned transaction.
func UpdateHostTx(ctx context.Context, tx *gorm.DB, sandboxID, hostID, restartPolicy string) error {
	if tx == nil {
		return ErrNotReady
	}
	return updateHostWithDB(ctx, tx, sandboxID, hostID, restartPolicy)
}

func updateHostWithDB(ctx context.Context, client *gorm.DB, sandboxID, hostID, restartPolicy string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	if sandboxID == "" || hostID == "" {
		return errors.New("sandboxstatus.UpdateHost: sandbox_id and host_id are required")
	}
	rows, err := applyHostUpdate(ctx, client, sandboxID, hostID)
	if err != nil {
		return err
	}
	if rows > 0 {
		return nil
	}

	var existing models.SandboxStatus
	err = client.WithContext(ctx).Unscoped().
		Where("sandbox_id = ?", sandboxID).
		First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		policy := ""
		if strings.TrimSpace(restartPolicy) != "" {
			policy = DisplayPolicy(restartPolicy)
		}
		rec := &models.SandboxStatus{
			SandboxID:     sandboxID,
			HostID:        hostID,
			StatusSeq:     -1,
			RestartCount:  1,
			RestartPolicy: policy,
			ReportedAt:    time.Now(),
		}
		if cerr := client.WithContext(ctx).Create(rec).Error; cerr != nil {
			if !isDuplicateKey(cerr) {
				return cerr
			}
			// A concurrent writer created the row after the missing check.
			// Move that row instead of leaving it on the previous host.
			if rows, err := applyHostUpdate(ctx, client, sandboxID, hostID); err != nil || rows > 0 {
				return err
			}
			if err := client.WithContext(ctx).Unscoped().
				Where("sandbox_id = ?", sandboxID).
				First(&existing).Error; err != nil {
				return err
			}
			if existing.DeletedAt.Valid {
				return errors.New("sandbox status is deleted; refusing to revive it")
			}
			return nil
		}
		return nil
	}
	if err != nil {
		return err
	}
	if existing.DeletedAt.Valid {
		return errors.New("sandbox status is deleted; refusing to revive it")
	}
	return nil
}

func applyHostUpdate(ctx context.Context, client *gorm.DB, sandboxID, hostID string) (int64, error) {
	tx := client.WithContext(ctx).Model(&models.SandboxStatus{}).
		Where("sandbox_id = ? AND deleted_at IS NULL", sandboxID).
		Updates(map[string]any{
			"host_id":       hostID,
			"status_seq":    int64(-1),
			"restart_count": gorm.Expr("restart_count + 1"),
			"reported_at":   time.Now(),
		})
	if tx.Error != nil {
		return 0, tx.Error
	}
	return tx.RowsAffected, nil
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

// BatchGetUnscoped returns rows for the given ids including soft-deleted
// tombstones. The ownership verdict uses DeletedAt to tell a deleted sandbox
// apart from one that never reported.
func BatchGetUnscoped(ctx context.Context, sandboxIDs []string) (map[string]*models.SandboxStatus, error) {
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
	if err := client.WithContext(ctx).Unscoped().
		Where("sandbox_id IN ?", ids).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].SandboxID] = &rows[i]
	}
	return out, nil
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
