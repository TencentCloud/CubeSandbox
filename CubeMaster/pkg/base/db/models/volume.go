// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package models

import (
	"time"
)

// VolumeTableName is the canonical MySQL table name for volume records.
const VolumeTableName = "t_cube_volume"

// MaxVolumeNameLen is the maximum length of a customer-supplied volume name.
// Must match the varchar(128) columns for volume_id and name in t_cube_volume.
const MaxVolumeNameLen = 128

// MaxPrivateDataLen is the maximum length of Create-hook private_data in bytes
// (Go len()). The DB column is varchar(1024) under utf8mb4 (character-length),
// same as token; byte validation is a conservative upper bound for opaque
// plugin state (typically ASCII / short UTF-8).
const MaxPrivateDataLen = 1024

// VolumeRecord persists a single managed volume.
//
// Field layout:
//   - VolumeID    : stable business key (same as Name when the caller supplies a name)
//   - Name        : human-readable label; UNIQUE, cannot be reused while the row exists
//   - Driver      : plugin name (ControllerPlugin.Name()) used to create the volume
//   - Token       : legacy Create-hook credential retained for compatibility
//   - PrivateData : opaque plugin state from Create; forwarded to Attach and Content hooks; not API-visible
//   - RefCount    : number of nodes currently referencing (mounting) the volume
//
// Deletion is hard-delete (row removed). There is no deleted_at column.
type VolumeRecord struct {
	ID        uint      `gorm:"primaryKey"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
	VolumeID  string    `gorm:"column:volume_id;uniqueIndex:uniq_volume_id;not null;size:128"`
	Name      string    `gorm:"column:name;uniqueIndex:uniq_volume_name;not null;default:'';size:128"`
	Driver    string    `gorm:"column:driver;not null;default:''"`
	Token     string    `gorm:"column:token;not null;default:''"`
	// PrivateData is opaque plugin state returned by Create (max 1024 bytes).
	// CubeMaster stores it and forwards it to the Node Attach hook on sandbox
	// create. It is not exposed on the Volume HTTP/SDK response.
	PrivateData string `gorm:"column:private_data;not null;default:'';size:1024"`
	// RefCount tracks how many nodes currently have the volume attached
	// (mounted by at least one sandbox). It is maintained from the node-level
	// 0→1 / 1→0 transitions Cubelet reports on sandbox create/destroy. A
	// negative balance holds an early last detach until its +1 settles.
	// Delete requires a zero balance and no in-flight creates.
	RefCount        int64 `gorm:"column:refcount;not null;default:0"`
	InFlightCreates int64 `gorm:"column:in_flight_creates;not null;default:0"`
	Deleting        bool  `gorm:"column:deleting;not null;default:false"`
	// DeleteRetryable allows another Delete to claim a deleting row. A
	// possibly partially deleted volume stays blocked from Create.
	DeleteRetryable bool `gorm:"column:delete_retryable;not null;default:false"`
}

// TableName implements schema.Tabler so GORM uses the canonical table name.
func (VolumeRecord) TableName() string {
	return VolumeTableName
}
