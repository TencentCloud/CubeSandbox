// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package ownerreclaim owns the durable list of sandboxes a node still holds
// but no longer owns. Control-plane destroy cannot reach a lost node, so the
// intent is recorded here until the node acks it or the node is deleted.
package ownerreclaim

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrNotReady = errors.New("ownerreclaim store is not initialized")
)

var (
	dbMu sync.RWMutex
	db   *gorm.DB
)

// Init wires the shared gorm handle and the status-report lookup. Idempotent.
func Init(client *gorm.DB) error {
	if client == nil {
		return errors.New("ownerreclaim.Init: nil db")
	}
	dbMu.Lock()
	db = client
	dbMu.Unlock()
	// A node that still holds a reclaim row must never be allowed to bring
	// the sandbox back with a status report, even before it destroys it.
	sandboxstatus.SetPendingReclaimLookup(Get)
	return nil
}

func getDB() *gorm.DB {
	dbMu.RLock()
	defer dbMu.RUnlock()
	return db
}

// IsReady reports whether Init has run.
func IsReady() bool { return getDB() != nil }

// Record upserts the reclaim intent for (node, sandbox). A newer generation
// replaces an older intent; an older generation never rewrites a newer one,
// so a later legitimate instance is not revoked by a stale row.
func Record(ctx context.Context, rec *models.NodePendingReclaim) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	if rec == nil {
		return errors.New("ownerreclaim.Record: nil record")
	}
	rec.NodeID = strings.TrimSpace(rec.NodeID)
	rec.SandboxID = strings.TrimSpace(rec.SandboxID)
	if rec.NodeID == "" || rec.SandboxID == "" {
		return errors.New("ownerreclaim.Record: node_id and sandbox_id are required")
	}
	if rec.Kind == "" {
		rec.Kind = "sandbox"
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now()
	}
	// The first attempt and one retry cover the concurrent-insert race.
	for attempt := 0; attempt < 2; attempt++ {
		err := client.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var existing models.NodePendingReclaim
			ferr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("node_id = ? AND sandbox_id = ?", rec.NodeID, rec.SandboxID).
				First(&existing).Error
			if errors.Is(ferr, gorm.ErrRecordNotFound) {
				insert := *rec
				insert.ID = 0
				return tx.Create(&insert).Error
			}
			if ferr != nil {
				return ferr
			}
			if rec.OwnerEpoch < existing.OwnerEpoch {
				return nil
			}
			return tx.Model(&models.NodePendingReclaim{}).
				Where("id = ?", existing.ID).
				Updates(map[string]any{
					"owner_epoch": rec.OwnerEpoch,
					"reason":      rec.Reason,
					"kind":        rec.Kind,
					"volume_ids":  rec.VolumeIDs,
					"rootfs_name": rec.RootfsName,
					"backend":     rec.Backend,
					"created_at":  rec.CreatedAt,
				}).Error
		})
		if err == nil {
			return nil
		}
		if !isDuplicateKey(err) {
			return err
		}
	}
	return nil
}

// Get returns the reclaim row for one sandbox on one node.
func Get(ctx context.Context, nodeID, sandboxID string) (*models.NodePendingReclaim, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	var rec models.NodePendingReclaim
	err := client.WithContext(ctx).
		Where("node_id = ? AND sandbox_id = ?", strings.TrimSpace(nodeID), strings.TrimSpace(sandboxID)).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// ListByNodeAndSandboxes returns pending reclaim rows for one node filtered
// to sandboxIDs, keyed by sandbox_id.
func ListByNodeAndSandboxes(ctx context.Context, nodeID string, sandboxIDs []string) (map[string]*models.NodePendingReclaim, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	out := make(map[string]*models.NodePendingReclaim, len(sandboxIDs))
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	var rows []models.NodePendingReclaim
	if err := client.WithContext(ctx).
		Where("node_id = ? AND sandbox_id IN ?", strings.TrimSpace(nodeID), sandboxIDs).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		r := rows[i]
		out[r.SandboxID] = &r
	}
	return out, nil
}

// TakeByNode atomically reads and deletes every pending reclaim row for one
// node. Concurrent or retried purges must not decrement volume references
// twice.
func TakeByNode(ctx context.Context, nodeID string) ([]models.NodePendingReclaim, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	nodeID = strings.TrimSpace(nodeID)
	var rows []models.NodePendingReclaim
	err := client.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("node_id = ?", nodeID).Order("id ASC").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]uint64, 0, len(rows))
		for i := range rows {
			ids = append(ids, rows[i].ID)
		}
		return tx.Where("id IN ?", ids).Delete(&models.NodePendingReclaim{}).Error
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// ListByNode returns every row for a node, oldest first.
func ListByNode(ctx context.Context, nodeID string) ([]models.NodePendingReclaim, error) {
	client := getDB()
	if client == nil {
		return nil, ErrNotReady
	}
	var rows []models.NodePendingReclaim
	if err := client.WithContext(ctx).
		Where("node_id = ?", strings.TrimSpace(nodeID)).
		Order("id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// Count reports how many rows a node still has.
func Count(ctx context.Context, nodeID string) (int64, error) {
	client := getDB()
	if client == nil {
		return 0, ErrNotReady
	}
	var n int64
	err := client.WithContext(ctx).
		Model(&models.NodePendingReclaim{}).
		Where("node_id = ?", strings.TrimSpace(nodeID)).
		Count(&n).Error
	return n, err
}

// Ack clears the intent after the node proved it reclaimed the instance.
// Any row at or below the acked generation is obsolete: a newer ack clears an
// older intent, while a newer row (a later move) is preserved.
func Ack(ctx context.Context, nodeID, sandboxID string, epoch int64) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	return client.WithContext(ctx).
		Where("node_id = ? AND sandbox_id = ? AND owner_epoch <= ?",
			strings.TrimSpace(nodeID), strings.TrimSpace(sandboxID), epoch).
		Delete(&models.NodePendingReclaim{}).Error
}

// Transaction runs fn on the shared database. Callers use it to delete a
// claim and apply its volume events atomically.
func Transaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	return client.WithContext(ctx).Transaction(fn)
}

// ClaimAndDelete atomically removes the intent for (node, sandbox) at or below
// epoch and returns it. Only the caller that actually deleted the row may
// apply its volume events, so retries and ack/purge races are exactly-once.
func ClaimAndDelete(ctx context.Context, nodeID, sandboxID string, epoch int64) (*models.NodePendingReclaim, error) {
	var claimed *models.NodePendingReclaim
	err := Transaction(ctx, func(tx *gorm.DB) error {
		row, err := ClaimAndDeleteTx(tx, nodeID, sandboxID, epoch)
		claimed = row
		return err
	})
	return claimed, err
}

// ClaimAndDeleteTx is ClaimAndDelete inside a caller-owned transaction.
func ClaimAndDeleteTx(tx *gorm.DB, nodeID, sandboxID string, epoch int64) (*models.NodePendingReclaim, error) {
	if tx == nil {
		return nil, ErrNotReady
	}
	var row models.NodePendingReclaim
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("node_id = ? AND sandbox_id = ? AND owner_epoch <= ?",
			strings.TrimSpace(nodeID), strings.TrimSpace(sandboxID), epoch).
		Order("owner_epoch DESC").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res := tx.Where("id = ? AND owner_epoch = ?", row.ID, row.OwnerEpoch).
		Delete(&models.NodePendingReclaim{})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, nil
	}
	return &row, nil
}

// ClaimByNodeTx removes every intent for a node inside a caller-owned
// transaction. Only the caller that deletes a row applies its volume events.
func ClaimByNodeTx(tx *gorm.DB, nodeID string) ([]models.NodePendingReclaim, error) {
	if tx == nil {
		return nil, ErrNotReady
	}
	var rows []models.NodePendingReclaim
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("node_id = ?", strings.TrimSpace(nodeID)).
		Order("id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]uint64, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	if err := tx.Where("id IN ?", ids).Delete(&models.NodePendingReclaim{}).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// DeleteNode drops every row for a node. Called only when the operator deletes
// the node; the caller must first apply each row's volume 1→0 transition.
func DeleteNode(ctx context.Context, nodeID string) error {
	client := getDB()
	if client == nil {
		return ErrNotReady
	}
	return client.WithContext(ctx).
		Where("node_id = ?", strings.TrimSpace(nodeID)).
		Delete(&models.NodePendingReclaim{}).Error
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
