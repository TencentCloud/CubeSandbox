// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package createoperation

import (
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
)

func TestPendingLeaseRenewalOnlyExtendsLiveOwner(t *testing.T) {
	ctx := t.Context()
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/create-op.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&Record{}))
	req := &types.CreateCubeSandboxReq{Request: &types.Request{RequestID: "req"}}
	attempt, _, code, err := Claim(ctx, db, "scope", "key", "/sandboxes", req, 10*time.Minute)
	require.NoError(t, err)
	require.Zero(t, code)
	now, err := databaseTime(ctx, db)
	require.NoError(t, err)
	require.InDelta(t, seconds(pendingLease), attempt.row.ExpiresAt-now, 2)

	require.NoError(t, attempt.owned(ctx, pending).Update("expires_at", now+10).Error)
	renewed, err := attempt.renewPending(ctx)
	require.NoError(t, err)
	require.True(t, renewed)
	var row Record
	require.NoError(t, db.Take(&row, "key_hash = ?", attempt.row.KeyHash).Error)
	require.Greater(t, row.ExpiresAt, now+10)

	require.NoError(t, attempt.owned(ctx, pending).Update("expires_at", 1).Error)
	renewed, err = attempt.renewPending(ctx)
	require.NoError(t, err)
	require.False(t, renewed)
	replacement, _, code, err := Claim(ctx, db, "scope", "key", "/sandboxes", req, 10*time.Minute)
	require.NoError(t, err)
	require.Zero(t, code)
	require.NotEqual(t, attempt.SandboxID(), replacement.SandboxID())
	require.Error(t, attempt.Dispatch(ctx, "node-one", "10.0.0.1"))
	require.NoError(t, replacement.Dispatch(ctx, "node-two", "10.0.0.2"))
	renewed, err = replacement.renewPending(ctx)
	require.NoError(t, err)
	require.False(t, renewed)
}
