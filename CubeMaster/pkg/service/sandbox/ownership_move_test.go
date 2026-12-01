// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newOwnershipMoveTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(
		&models.SandboxStatus{}, &models.SandboxSpec{}, &models.NodePendingReclaim{},
	))
	require.NoError(t, client.Exec(
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)",
	).Error)
	require.NoError(t, sandboxstatus.Init(client))
	require.NoError(t, sandboxspec.Init(client))
	require.NoError(t, ownerreclaim.Init(client))
	return client
}

func TestCrossNodeMoveAdvancesEpochAndPlacement(t *testing.T) {
	db := newOwnershipMoveTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.SandboxStatus{
		SandboxID: "sb-move", HostID: "host-a", OwnerEpoch: 0, StatusSeq: 3,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	}).Error)
	require.NoError(t, db.Create(&models.SandboxSpec{
		SandboxID: "sb-move", HostID: "host-a", HostIP: "127.0.0.1",
		RequestJSON: "{}", Backend: "jfs",
	}).Error)

	newEpoch, sourceEpoch, err := PlanOwnerEpoch(ctx, "sb-move", 0, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), newEpoch)
	require.Equal(t, int64(0), sourceEpoch)

	warnings, err := CommitOwnershipMove(ctx, OwnershipMove{
		SandboxID:     "sb-move",
		SourceNodeID:  "host-a",
		TargetNodeID:  "host-b",
		TargetHostIP:  "127.0.0.2",
		OldEpoch:      0,
		RestoreSource: "snapshot",
	}, newEpoch, sourceEpoch)
	require.NoError(t, err)
	_ = warnings

	status, err := sandboxstatus.Get(ctx, "sb-move")
	require.NoError(t, err)
	require.Equal(t, "host-b", status.HostID)
	require.Equal(t, int64(1), status.OwnerEpoch)
	require.Equal(t, int64(-1), status.StatusSeq)

	placement, err := sandboxspec.GetPlacement(ctx, "sb-move")
	require.NoError(t, err)
	require.Equal(t, "host-b", placement.HostID)

	pending, err := ownerreclaim.Get(ctx, "host-a", "sb-move")
	require.NoError(t, err)
	require.NotNil(t, pending)
	require.Equal(t, int64(0), pending.OwnerEpoch)
}

func TestSameNodeResumeKeepsEpochAndDoesNotRecordReclaim(t *testing.T) {
	db := newOwnershipMoveTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.SandboxStatus{
		SandboxID: "sb-same", HostID: "host-a", OwnerEpoch: 4, StatusSeq: 9,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	}).Error)
	require.NoError(t, db.Create(&models.SandboxSpec{
		SandboxID: "sb-same", HostID: "host-a", HostIP: "127.0.0.1", RequestJSON: "{}",
	}).Error)

	newEpoch, sourceEpoch, err := PlanOwnerEpoch(ctx, "sb-same", 4, true)
	require.NoError(t, err)
	require.Equal(t, int64(4), newEpoch)
	require.Equal(t, int64(4), sourceEpoch)

	_, err = CommitOwnershipMove(ctx, OwnershipMove{
		SandboxID:    "sb-same",
		SourceNodeID: "host-a",
		TargetNodeID: "host-a",
		TargetHostIP: "127.0.0.1",
	}, newEpoch, sourceEpoch)
	require.NoError(t, err)

	status, err := sandboxstatus.Get(ctx, "sb-same")
	require.NoError(t, err)
	require.Equal(t, int64(4), status.OwnerEpoch)
	require.Equal(t, int64(9), status.StatusSeq)

	pending, err := ownerreclaim.Get(ctx, "host-a", "sb-same")
	require.NoError(t, err)
	require.Nil(t, pending)
}
