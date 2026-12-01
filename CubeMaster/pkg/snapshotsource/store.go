// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package snapshotsource is the read-only view of the snapshot catalog that
// cross-node rebuild uses to pick a restore source. It is separate from
// templatecenter to avoid a dependency cycle.
package snapshotsource

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
	"gorm.io/gorm"
)

// ErrStoreNotReady is returned before Init has been called.
var ErrStoreNotReady = errors.New("snapshot source store is not initialized")

// Snapshot is the part of a snapshot record a rebuild needs: what the artifact
// is, and what to hand Cubelet to restore it.
type Snapshot struct {
	SnapshotID     string
	Mode           snapshotmode.Mode
	Backend        string
	RemoteStatus   string
	RootfsCapture  snapshotmode.Capture
	ExportUUIDs    string
	ContainerCount int
	CreatedAt      time.Time
}

// snapshotStatusReady is the terminal status of a consumable snapshot. It is
// the stored literal (templatecenter.StatusReady) rather than an import,
// because this package must not depend on templatecenter.
const snapshotStatusReady = "READY"

// snapshotLimit bounds one lookup. A sandbox can hold many snapshots, but only
// the newest few are ever candidate sources and the query is ordered newest
// first.
const snapshotLimit = 50

var (
	dbMu sync.RWMutex
	db   *gorm.DB
)

// Init wires the shared gorm handle. It is idempotent.
func Init(client *gorm.DB) error {
	if client == nil {
		return errors.New("snapshotsource.Init: nil db")
	}
	dbMu.Lock()
	db = client
	dbMu.Unlock()
	return nil
}

func client() *gorm.DB {
	dbMu.RLock()
	defer dbMu.RUnlock()
	return db
}

// GetByID returns one usable snapshot by snapshot_id, or (nil, nil) when it
// does not exist, is not READY, or has expired. Used when evacuation falls back
// to the sandbox's original launch source and needs to tell a historical
// snapshot apart from a regular template.
func GetByID(ctx context.Context, snapshotID string) (*Snapshot, error) {
	conn := client()
	if conn == nil {
		return nil, ErrStoreNotReady
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return nil, nil
	}
	var rec models.SnapshotRecord
	err := conn.WithContext(ctx).Table(constants.SnapshotTableName).
		Where("snapshot_id = ?", snapshotID).
		Where("status = ?", snapshotStatusReady).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	snap := Snapshot{
		SnapshotID:     rec.SnapshotID,
		Mode:           snapshotmode.Normalize(rec.Mode),
		Backend:        strings.TrimSpace(rec.Backend),
		RemoteStatus:   strings.TrimSpace(rec.RemoteStatus),
		RootfsCapture:  snapshotmode.NormalizeCapture(rec.RootfsCapture),
		ExportUUIDs:    strings.TrimSpace(rec.ExportUUIDs),
		ContainerCount: containerCount(rec.RequestJSON),
		CreatedAt:      rec.CreatedAt,
	}
	return &snap, nil
}

// ListByOrigin returns the usable snapshots taken from sandboxID, newest
// first. Whether a returned snapshot may be used for a particular move is the
// caller's policy decision.
func ListByOrigin(ctx context.Context, sandboxID string) ([]Snapshot, error) {
	conn := client()
	if conn == nil {
		return nil, ErrStoreNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, nil
	}
	var rows []models.SnapshotRecord
	err := conn.WithContext(ctx).Table(constants.SnapshotTableName).
		Where("origin_sandbox_id = ?", sandboxID).
		Where("status = ?", snapshotStatusReady).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Order("created_at desc, id desc").
		Limit(snapshotLimit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]Snapshot, 0, len(rows))
	for i := range rows {
		rec := &rows[i]
		out = append(out, Snapshot{
			SnapshotID:     rec.SnapshotID,
			Mode:           snapshotmode.Normalize(rec.Mode),
			Backend:        strings.TrimSpace(rec.Backend),
			RemoteStatus:   strings.TrimSpace(rec.RemoteStatus),
			RootfsCapture:  snapshotmode.NormalizeCapture(rec.RootfsCapture),
			ExportUUIDs:    strings.TrimSpace(rec.ExportUUIDs),
			ContainerCount: containerCount(rec.RequestJSON),
			CreatedAt:      rec.CreatedAt,
		})
	}
	return out, nil
}

// ListByOrigins returns usable snapshots for multiple sandboxes, keyed by
// origin_sandbox_id and ordered newest first per sandbox. IDs are chunked and
// the query is bounded so one large node cannot load the whole snapshot table.
func ListByOrigins(ctx context.Context, sandboxIDs []string) (map[string][]Snapshot, error) {
	conn := client()
	if conn == nil {
		return nil, ErrStoreNotReady
	}
	out := make(map[string][]Snapshot, len(sandboxIDs))
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	const chunkSize = 500
	for start := 0; start < len(sandboxIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(sandboxIDs) {
			end = len(sandboxIDs)
		}
		chunk := sandboxIDs[start:end]
		var rows []models.SnapshotRecord
		err := conn.WithContext(ctx).Table(constants.SnapshotTableName).
			Where("origin_sandbox_id IN ?", chunk).
			Where("status = ?", snapshotStatusReady).
			Where("expires_at IS NULL OR expires_at > ?", time.Now()).
			Order("created_at desc, id desc").
			Limit(snapshotLimit * len(chunk)).
			Find(&rows).Error
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rec := &rows[i]
			origin := strings.TrimSpace(rec.OriginSandboxID)
			if len(out[origin]) >= snapshotLimit {
				continue
			}
			out[origin] = append(out[origin], Snapshot{
				SnapshotID:     rec.SnapshotID,
				Mode:           snapshotmode.Normalize(rec.Mode),
				Backend:        strings.TrimSpace(rec.Backend),
				RemoteStatus:   strings.TrimSpace(rec.RemoteStatus),
				RootfsCapture:  snapshotmode.NormalizeCapture(rec.RootfsCapture),
				ExportUUIDs:    strings.TrimSpace(rec.ExportUUIDs),
				ContainerCount: containerCount(rec.RequestJSON),
				CreatedAt:      rec.CreatedAt,
			})
		}
	}
	return out, nil
}

// BatchGetByIDs resolves usable snapshots by snapshot id in one query.
func BatchGetByIDs(ctx context.Context, snapshotIDs []string) (map[string]*Snapshot, error) {
	conn := client()
	if conn == nil {
		return nil, ErrStoreNotReady
	}
	out := make(map[string]*Snapshot, len(snapshotIDs))
	if len(snapshotIDs) == 0 {
		return out, nil
	}
	var rows []models.SnapshotRecord
	if err := conn.WithContext(ctx).Table(constants.SnapshotTableName).
		Where("snapshot_id IN ?", snapshotIDs).
		Where("status = ?", snapshotStatusReady).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rec := &rows[i]
		out[rec.SnapshotID] = &Snapshot{
			SnapshotID:     rec.SnapshotID,
			Mode:           snapshotmode.Normalize(rec.Mode),
			Backend:        strings.TrimSpace(rec.Backend),
			RemoteStatus:   strings.TrimSpace(rec.RemoteStatus),
			RootfsCapture:  snapshotmode.NormalizeCapture(rec.RootfsCapture),
			ExportUUIDs:    strings.TrimSpace(rec.ExportUUIDs),
			ContainerCount: containerCount(rec.RequestJSON),
			CreatedAt:      rec.CreatedAt,
		}
	}
	return out, nil
}

// containerCount reports how many containers the snapshotted sandbox had. A
// package records one writable layer, so only single-container sandboxes can
// be rebuilt from it; an unreadable request counts as unknown (zero).
func containerCount(requestJSON string) int {
	if strings.TrimSpace(requestJSON) == "" {
		return 0
	}
	var req struct {
		Containers []json.RawMessage `json:"containers"`
	}
	if err := json.Unmarshal([]byte(requestJSON), &req); err != nil {
		return 0
	}
	return len(req.Containers)
}
