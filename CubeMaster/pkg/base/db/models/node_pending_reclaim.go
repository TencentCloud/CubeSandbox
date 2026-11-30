// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package models

import (
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
)

// NodePendingReclaim is a sandbox a node still holds but no longer owns.
// Control-plane destroy cannot reach a lost node, so the intent is recorded
// here until the node acks it or the node is deleted.
type NodePendingReclaim struct {
	ID         uint64    `json:"id" gorm:"column:id;primaryKey"`
	NodeID     string    `json:"node_id" gorm:"column:node_id;uniqueIndex:uk_pending_reclaim_node_sandbox"`
	SandboxID  string    `json:"sandbox_id" gorm:"column:sandbox_id;uniqueIndex:uk_pending_reclaim_node_sandbox"`
	OwnerEpoch int64     `json:"owner_epoch" gorm:"column:owner_epoch"`
	Reason     string    `json:"reason" gorm:"column:reason"` // moved | deleted
	Kind       string    `json:"kind" gorm:"column:kind"`     // sandbox | pause_package
	VolumeIDs  string    `json:"volume_ids" gorm:"column:volume_ids"`
	RootfsName string    `json:"rootfs_name" gorm:"column:rootfs_name"`
	Backend    string    `json:"backend" gorm:"column:backend"`
	CreatedAt  time.Time `json:"created_at" gorm:"column:created_at"`
}

func (NodePendingReclaim) TableName() string {
	return constants.NodePendingReclaimTableName
}
