// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const SnapshotRuntimeBindingCreatePending = "create_pending"

// PromoteReservedSnapshotCreate publishes the already durable create pin as a
// runtime binding. The reservation was validated before the Cubelet RPC, and
// its row keeps deletion fenced throughout this transaction.
func PromoteReservedSnapshotCreate(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	if strings.TrimSpace(snapshotID) == "" || strings.TrimSpace(sandboxID) == "" {
		return errors.New("snapshot create promotion requires snapshot and sandbox identities")
	}
	return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return promoteReservedSnapshotCreateTx(tx, snapshotID, sandboxID, nodeID, nodeIP)
	})
}

// promoteReservedSnapshotCreateTx publishes the create pin on tx.
func promoteReservedSnapshotCreateTx(tx *gorm.DB, snapshotID, sandboxID, nodeID, nodeIP string) error {
	now := time.Now()
	result := tx.Table(constants.SnapshotRuntimeActiveTableName).
		Where("snapshot_id = ? AND sandbox_id = ? AND binding_type = ?", snapshotID, sandboxID, SnapshotRuntimeBindingCreatePending).
		Updates(map[string]any{
			"binding_type": SnapshotRuntimeBindingMemoryBacking,
			"node_id":      nodeID, "node_ip": nodeIP,
			"attached_at": now, "last_seen_at": now, "updated_at": now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		// Node reconciliation may have observed the VM and converted the
		// reservation before this create response reached Master.
		var existing models.SnapshotRuntimeActive
		err := tx.Table(constants.SnapshotRuntimeActiveTableName).
			Where("sandbox_id = ? AND binding_type = ? AND snapshot_id = ?", sandboxID, SnapshotRuntimeBindingMemoryBacking, snapshotID).
			First(&existing).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return fmt.Errorf("snapshot %s sandbox %s has no create reservation", snapshotID, sandboxID)
	}
	history := newActiveSnapshotRuntimeRefModel(SnapshotRuntimeRefInfo{
		SnapshotID: snapshotID, SandboxID: sandboxID, NodeID: nodeID, NodeIP: nodeIP,
		BindingType: SnapshotRuntimeBindingMemoryBacking,
	}, now, &now)
	history.LastError = "attached runtime ref"
	return tx.Table(constants.SnapshotRuntimeRefTableName).Create(history).Error
}

// PromotePendingSnapshotCreate promotes the create_pending pin of sandboxID,
// using whichever snapshot it was reserved for. It returns the promoted
// snapshot id, or ("", nil) when the sandbox has no pending pin.
func PromotePendingSnapshotCreate(ctx context.Context, sandboxID, nodeID, nodeIP string) (string, error) {
	if !isReady() {
		return "", ErrTemplateStoreNotInitialized
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return "", errors.New("snapshot create promotion requires a sandbox id")
	}
	var snapshotID string
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var pending models.SnapshotRuntimeActive
		err := tx.Table(constants.SnapshotRuntimeActiveTableName).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("sandbox_id = ? AND binding_type = ?", sandboxID, SnapshotRuntimeBindingCreatePending).
			First(&pending).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		snapshotID = pending.SnapshotID
		return promoteReservedSnapshotCreateTx(tx, pending.SnapshotID, sandboxID, nodeID, nodeIP)
	})
	return snapshotID, err
}

// EnsureSnapshotCreateReservation reserves the snapshot; a retry may reuse the pin.
func EnsureSnapshotCreateReservation(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error {
	origErr := ReserveSnapshotCreate(ctx, snapshotID, sandboxID, nodeID, nodeIP)
	if origErr == nil || !isReady() {
		return origErr
	}
	var ref models.SnapshotRuntimeActive
	err := store.db.WithContext(ctx).Table(constants.SnapshotRuntimeActiveTableName).
		Where("sandbox_id = ? AND binding_type = ?", strings.TrimSpace(sandboxID), SnapshotRuntimeBindingCreatePending).
		First(&ref).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return origErr
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(ref.SnapshotID) != strings.TrimSpace(snapshotID) {
		return fmt.Errorf("reserve snapshot create: sandbox already reserved for another snapshot")
	}
	return nil
}

// ReserveSnapshotCreate pins the source before issuing a create RPC. The caller
// gives Cubelet this exact sandbox ID. Unlike a process-local lock, the pin
// survives a lost response or a Master restart. Registration or authoritative
// node reconciliation turns it into the normal memory_backing binding.
func ReserveSnapshotCreate(ctx context.Context, snapshotID, sandboxID, nodeID, nodeIP string) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	if strings.TrimSpace(snapshotID) == "" || strings.TrimSpace(sandboxID) == "" ||
		(strings.TrimSpace(nodeID) == "" && strings.TrimSpace(nodeIP) == "") {
		return errors.New("snapshot create reservation requires snapshot, sandbox and node identities")
	}
	return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		rec, err := lockSnapshotRecordWithStrengthTx(tx, snapshotID, "SHARE")
		if err != nil {
			return err
		}
		if err := validateSnapshotNewUse(rec, time.Now()); err != nil {
			return err
		}
		now := time.Now()
		ref := normalizeSnapshotRuntimeRef(SnapshotRuntimeRefInfo{
			SnapshotID: snapshotID, SandboxID: sandboxID, NodeID: nodeID, NodeIP: nodeIP,
			BindingType: SnapshotRuntimeBindingCreatePending,
		})
		// A reservation is never an upsert: a reused sandbox identity must not
		// overwrite an existing operation's protection.
		return tx.Table(constants.SnapshotRuntimeActiveTableName).
			Create(newSnapshotRuntimeActiveModel(ref, now, &now, now)).Error
	})
}

func lockSnapshotRecordTx(tx *gorm.DB, snapshotID string) (*models.SnapshotRecord, error) {
	return lockSnapshotRecordWithStrengthTx(tx, snapshotID, "UPDATE")
}

func lockSnapshotRecordWithStrengthTx(tx *gorm.DB, snapshotID, strength string) (*models.SnapshotRecord, error) {
	var rec models.SnapshotRecord
	if err := tx.Clauses(clause.Locking{Strength: strength}).
		Where("snapshot_id = ?", snapshotID).First(&rec).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, wrapSnapshotNotFound(snapshotID)
		}
		return nil, err
	}
	return &rec, nil
}

// fenceSnapshotCleanupTx shares the source-row lock with create reservation.
// Once DELETING is committed, no new reservation can enter the physical phase.
func fenceSnapshotCleanupTx(tx *gorm.DB, snapshotID string) error {
	rec, err := lockSnapshotRecordTx(tx, snapshotID)
	if err != nil {
		return err
	}
	if strings.EqualFold(rec.Status, StatusDeleting) || strings.EqualFold(rec.Status, StatusCreating) {
		return ErrTemplateAttemptInProgress
	}
	if err := rejectActiveSnapshotJobTx(tx, snapshotID); err != nil {
		return err
	}
	var refs int64
	if err := tx.Table(constants.SnapshotRuntimeActiveTableName).
		Where("snapshot_id = ?", snapshotID).Count(&refs).Error; err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("%w: snapshot %s has %d runtime references", ErrTemplateInUse, snapshotID, refs)
	}
	return nil
}

func rejectActiveSnapshotJobTx(tx *gorm.DB, snapshotID string) error {
	var jobs int64
	if err := tx.Table(constants.TemplateImageJobTableName).
		Where("resource_id = ? AND operation IN ? AND status IN ?", snapshotID,
			[]string{JobOperationSnapshotCreate, JobOperationSnapshotRollback, JobOperationSnapshotDelete},
			[]string{JobStatusPending, JobStatusRunning}).Count(&jobs).Error; err != nil {
		return err
	}
	if jobs > 0 {
		return ErrTemplateAttemptInProgress
	}
	return nil
}
