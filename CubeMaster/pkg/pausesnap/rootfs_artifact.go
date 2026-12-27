// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pausesnap

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
)

// rootfsBackfillBatch bounds one backfill query and its sandbox spec lookup.
var rootfsBackfillBatch = 200

// maxLoggedUnresolvedPins bounds how many unresolved bindings one backfill
// names in its log line; the count is always logged in full.
const maxLoggedUnresolvedPins = 20

// unresolvedPinsMu guards unresolvedPinsReported: the bindings the previous
// backfill already reported as unresolved. The backfill runs on every artifact
// GC pass, so a binding is reported at Warn once and at Debug afterwards.
var (
	unresolvedPinsMu       sync.Mutex
	unresolvedPinsReported = map[string]struct{}{}
)

// RootfsBackfillResult summarizes one BackfillRootfsArtifacts run.
type RootfsBackfillResult struct {
	// Resolved counts bindings this run pinned: to an artifact id, or to ""
	// when the sandbox spec names no Master-managed artifact.
	Resolved int
	// Unresolved counts bindings left NULL because Master holds no readable
	// sandbox spec for them. They pin no artifact; the next run tries them
	// again.
	Unresolved int
	// NewlyUnresolved counts the unresolved bindings the previous run did
	// not report; only these are logged at Warn, the rest at Debug.
	NewlyUnresolved int
}

func rootfsArtifactIDValue(pin *string) string {
	if pin == nil {
		return ""
	}
	return strings.TrimSpace(*pin)
}

// rootfsArtifactPinAtPause resolves the pin Begin writes. It never fails the
// pause: when the spec cannot be read now it returns nil (NULL), and the
// backfill of the next artifact GC pass resolves the binding.
func rootfsArtifactPinAtPause(ctx context.Context, db *gorm.DB, sandboxID string) *string {
	pins, err := lookupRootfsArtifactPins(ctx, db, []string{sandboxID})
	if err != nil {
		log.G(ctx).Warnf("pausesnap.Begin sandbox=%s: read sandbox spec for rootfs pin: %v", sandboxID, err)
		return nil
	}
	pin, ok := pins[sandboxID]
	if !ok {
		log.G(ctx).Warnf("pausesnap.Begin sandbox=%s: no readable sandbox spec, rootfs artifact pin left to backfill", sandboxID)
		return nil
	}
	return &pin
}

// lookupRootfsArtifactPins maps each sandbox with a readable create spec to
// the rootfs artifact the spec names ("" when none). Sandboxes without a live
// spec, or whose spec does not decode, are absent from the result.
func lookupRootfsArtifactPins(ctx context.Context, db *gorm.DB, sandboxIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(sandboxIDs))
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	var specs []models.SandboxSpec
	if err := freshSession(ctx, db).Table(constants.SandboxSpecTableName).
		Select("sandbox_id", "request_json").
		Where("sandbox_id IN ?", sandboxIDs).
		Find(&specs).Error; err != nil {
		return nil, err
	}
	for i := range specs {
		var req sandboxtypes.CreateCubeSandboxReq
		if err := json.Unmarshal([]byte(specs[i].RequestJSON), &req); err != nil {
			continue
		}
		out[specs[i].SandboxID] = sandboxspec.RootfsArtifactID(&req)
	}
	return out, nil
}

// BackfillRootfsArtifacts pins the bindings whose rootfs_artifact_id is NULL:
// rows written before the column existed, by an older CubeMaster, or by a
// Begin that could not read the spec. Each is resolved from the create spec
// Master persisted for its sandbox. A binding without a readable spec stays
// NULL and pins nothing. DELETE_FAILED bindings belong to deleted sandboxes
// and are skipped.
//
// All queries run on db, so a caller holding a session lock can pass its
// pinned connection. Every write is conditional on the column still being
// NULL, so repeated or concurrent runs converge to the same rows. An error
// means the run stopped early; the rows it already pinned stay pinned.
func BackfillRootfsArtifacts(ctx context.Context, db *gorm.DB) (RootfsBackfillResult, error) {
	var result RootfsBackfillResult
	if db == nil {
		return result, ErrNotReady
	}
	db = freshSession(ctx, db)
	var (
		cursor     uint
		unresolved []string
	)
	for {
		var rows []models.PauseSnapshotRecord
		if err := db.Table(constants.PauseSnapshotTableName).
			Select("id", "snapshot_id", "sandbox_id").
			Where("rootfs_artifact_id IS NULL AND status <> ? AND id > ?", StatusDeleteFailed, cursor).
			Order("id ASC").
			Limit(rootfsBackfillBatch).
			Find(&rows).Error; err != nil {
			return result, fmt.Errorf("list unpinned pause bindings: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		sandboxIDs := make([]string, 0, len(rows))
		for i := range rows {
			sandboxIDs = append(sandboxIDs, rows[i].SandboxID)
		}
		pins, err := lookupRootfsArtifactPins(ctx, db, sandboxIDs)
		if err != nil {
			return result, fmt.Errorf("read sandbox specs: %w", err)
		}
		for i := range rows {
			pin, ok := pins[rows[i].SandboxID]
			if !ok {
				result.Unresolved++
				unresolved = append(unresolved, fmt.Sprintf("%s(sandbox=%s)", rows[i].SnapshotID, rows[i].SandboxID))
				continue
			}
			// No model: updated_at is left alone, so the backfill does not
			// reorder bindings that List and GetBySandbox sort by it.
			res := db.Table(constants.PauseSnapshotTableName).
				Where("id = ? AND rootfs_artifact_id IS NULL", rows[i].ID).
				Update("rootfs_artifact_id", pin)
			if res.Error != nil {
				return result, fmt.Errorf("pin pause binding %s: %w", rows[i].SnapshotID, res.Error)
			}
			if res.RowsAffected > 0 {
				result.Resolved++
			}
		}
		cursor = rows[len(rows)-1].ID
		if len(rows) < rootfsBackfillBatch {
			break
		}
	}
	result.NewlyUnresolved = reportUnresolvedPins(ctx, unresolved)
	return result, nil
}

// freshSession derives a session from db that starts every chained query from
// an empty statement on db's connection pool, which is the pinned connection
// when the caller holds a session lock. WithContext alone would copy whatever
// statement state the lock query left on that connection.
func freshSession(ctx context.Context, db *gorm.DB) *gorm.DB {
	return db.Session(&gorm.Session{NewDB: true, Context: ctx})
}

// reportUnresolvedPins logs the bindings a completed backfill left NULL: at
// Warn when one was not reported by the previous run, otherwise at Debug.
// The reported set is replaced with this run's, so bindings that went away
// are forgotten. It returns how many bindings were reported for the first
// time.
func reportUnresolvedPins(ctx context.Context, unresolved []string) int {
	unresolvedPinsMu.Lock()
	fresh := 0
	current := make(map[string]struct{}, len(unresolved))
	for _, key := range unresolved {
		current[key] = struct{}{}
		if _, seen := unresolvedPinsReported[key]; !seen {
			fresh++
		}
	}
	unresolvedPinsReported = current
	unresolvedPinsMu.Unlock()
	if len(unresolved) == 0 {
		return 0
	}
	named := unresolved
	more := ""
	if len(named) > maxLoggedUnresolvedPins {
		more = fmt.Sprintf(" and %d more", len(named)-maxLoggedUnresolvedPins)
		named = named[:maxLoggedUnresolvedPins]
	}
	const format = "pause rootfs backfill: %d binding(s) have no readable sandbox spec and pin no artifact: %s%s"
	if fresh > 0 {
		log.G(ctx).Warnf(format, len(unresolved), strings.Join(named, ", "), more)
	} else {
		log.G(ctx).Debugf(format, len(unresolved), strings.Join(named, ", "), more)
	}
	return fresh
}
