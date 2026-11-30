// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package disposition owns CubeOps' node-down detection, the persisted node
// disposition state machine, and the operator actions behind it. CubeMaster
// only reads the mirrored cube.ops/disposition label.
package disposition

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// Persisted states. healthy / suspect are computed and never stored.
const (
	StateCubeletDown = "cubelet_down"
	StateDown        = "down"
	StateReconciling = "reconciling"
)

// Record is the authoritative disposition row for one node.
type Record struct {
	NodeID            string     `json:"node_id" gorm:"column:node_id;primaryKey"`
	State             string     `json:"state" gorm:"column:state"`
	Since             time.Time  `json:"since" gorm:"column:since"`
	IncidentID        string     `json:"incident_id" gorm:"column:incident_id"`
	IsolatedByWatcher bool       `json:"isolated_by_watcher" gorm:"column:isolated_by_watcher"`
	LastAlertAt       *time.Time `json:"last_alert_at,omitempty" gorm:"column:last_alert_at"`
	Version           int64      `json:"version" gorm:"column:version"`
	UpdatedAt         time.Time  `json:"updated_at" gorm:"column:updated_at"`
}

func (Record) TableName() string { return "t_cube_node_disposition" }

var ErrNotInitialized = errors.New("disposition store is not initialized")

// Store is a thin data layer; every write is explicit about its precondition.
type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) *Store { return &Store{db: db} }

func (s *Store) ready() (*gorm.DB, error) {
	if s == nil || s.db == nil {
		return nil, ErrNotInitialized
	}
	return s.db, nil
}

func (s *Store) Get(ctx context.Context, nodeID string) (*Record, error) {
	db, err := s.ready()
	if err != nil {
		return nil, err
	}
	var rec Record
	err = db.WithContext(ctx).Where("node_id = ?", nodeID).First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) List(ctx context.Context) ([]Record, error) {
	db, err := s.ready()
	if err != nil {
		return nil, err
	}
	var out []Record
	if err := db.WithContext(ctx).Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// Put writes rec only if its version still matches. A prevVersion < 0 means
// the row must not exist yet.
func (s *Store) Put(ctx context.Context, rec *Record, prevVersion int64) (bool, error) {
	db, err := s.ready()
	if err != nil {
		return false, err
	}
	if rec == nil || rec.NodeID == "" {
		return false, errors.New("disposition: node_id is required")
	}
	rec.UpdatedAt = time.Now()
	if prevVersion < 0 {
		rec.Version = 1
		return true, db.WithContext(ctx).Create(rec).Error
	}
	rec.Version = prevVersion + 1
	tx := db.WithContext(ctx).Model(&Record{}).
		Where("node_id = ? AND version = ?", rec.NodeID, prevVersion).
		Updates(map[string]any{
			"state":               rec.State,
			"since":               rec.Since,
			"incident_id":         rec.IncidentID,
			"isolated_by_watcher": rec.IsolatedByWatcher,
			"last_alert_at":       rec.LastAlertAt,
			"version":             rec.Version,
			"updated_at":          rec.UpdatedAt,
		})
	if tx.Error != nil {
		return false, tx.Error
	}
	return tx.RowsAffected == 1, nil
}

func (s *Store) Delete(ctx context.Context, nodeID string, prevVersion int64) (bool, error) {
	db, err := s.ready()
	if err != nil {
		return false, err
	}
	tx := db.WithContext(ctx).Where("node_id = ? AND version = ?", nodeID, prevVersion).Delete(&Record{})
	if tx.Error != nil {
		return false, tx.Error
	}
	return tx.RowsAffected == 1, nil
}
