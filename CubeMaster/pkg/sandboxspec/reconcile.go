// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"gorm.io/gorm"
)

// ReconcilePlacementFromStatus repairs historical spec.host_id drift left by
// pre-ownership cross-node resumes: when the status row was updated after the
// spec and names a different live host, the status row is the truth. It never
// overwrites a spec that moved more recently.
func ReconcilePlacementFromStatus(ctx context.Context) (int, error) {
	client := getDB()
	if client == nil {
		return 0, ErrSandboxSpecStoreNotReady
	}
	fixed := 0
	var rows []models.SandboxStatus
	err := client.WithContext(ctx).
		Where("deleted_at IS NULL AND owner_epoch >= 0 AND host_id <> ''").
		FindInBatches(&rows, 500, func(tx *gorm.DB, _ int) error {
			for i := range rows {
				status := rows[i]
				var spec models.SandboxSpec
				if err := tx.Where("sandbox_id = ?", status.SandboxID).First(&spec).Error; err != nil {
					continue
				}
				host := strings.TrimSpace(status.HostID)
				if host == "" || host == strings.TrimSpace(spec.HostID) {
					continue
				}
				if !status.UpdatedAt.After(spec.UpdatedAt) {
					// The move may have updated the spec after the last status report.
					continue
				}
				if err := tx.Model(&models.SandboxSpec{}).
					Where("id = ? AND updated_at <= ?", spec.ID, status.UpdatedAt).
					Updates(map[string]any{"host_id": host}).Error; err != nil {
					return fmt.Errorf("repair spec placement %s: %w", status.SandboxID, err)
				}
				fixed++
			}
			return nil
		}).Error
	if err != nil {
		return fixed, err
	}
	if fixed > 0 {
		log.G(ctx).Warnf("sandboxspec: repaired %d historical placement row(s) from sandbox status", fixed)
	}
	return fixed, nil
}

// StartPlacementReconcile runs one repair pass in the background.
func StartPlacementReconcile(ctx context.Context) {
	go func() {
		passCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, err := ReconcilePlacementFromStatus(passCtx); err != nil {
			log.G(passCtx).Warnf("sandboxspec: placement reconcile: %v", err)
		}
	}()
}
