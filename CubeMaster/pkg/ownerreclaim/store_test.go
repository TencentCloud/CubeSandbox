// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ownerreclaim

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newReclaimTestDB(t *testing.T) {
	t.Helper()
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(&models.NodePendingReclaim{}))
	require.NoError(t, Init(client))
	t.Cleanup(func() {
		dbMu.Lock()
		db = nil
		dbMu.Unlock()
	})
}

func TestRecordKeepsNewestEpochAndClaimIsExactlyOnce(t *testing.T) {
	newReclaimTestDB(t)
	ctx := context.Background()
	base := models.NodePendingReclaim{
		NodeID: "node-a", SandboxID: "sb", Reason: "moved", Kind: "sandbox",
		CreatedAt: time.Now(),
	}
	first := base
	first.OwnerEpoch = 1
	require.NoError(t, Record(ctx, &first))
	newer := base
	newer.OwnerEpoch = 3
	require.NoError(t, Record(ctx, &newer))
	older := base
	older.OwnerEpoch = 2
	require.NoError(t, Record(ctx, &older))

	got, err := Get(ctx, "node-a", "sb")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, int64(3), got.OwnerEpoch)

	row, err := ClaimAndDelete(ctx, "node-a", "sb", 2)
	require.NoError(t, err)
	require.Nil(t, row)

	row, err = ClaimAndDelete(ctx, "node-a", "sb", 3)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, int64(3), row.OwnerEpoch)

	row, err = ClaimAndDelete(ctx, "node-a", "sb", 3)
	require.NoError(t, err)
	require.Nil(t, row)
}

func TestAckRemovesOnlyAtOrBelowEpoch(t *testing.T) {
	newReclaimTestDB(t)
	ctx := context.Background()
	for _, epoch := range []int64{1, 4} {
		row := models.NodePendingReclaim{
			NodeID: "node-b", SandboxID: "sb", OwnerEpoch: epoch,
			Reason: "moved", Kind: "sandbox", CreatedAt: time.Now(),
		}
		require.NoError(t, Record(ctx, &row))
	}
	require.NoError(t, Ack(ctx, "node-b", "sb", 1))
	got, err := Get(ctx, "node-b", "sb")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, int64(4), got.OwnerEpoch)

	require.NoError(t, Ack(ctx, "node-b", "sb", 4))
	got, err = Get(ctx, "node-b", "sb")
	require.NoError(t, err)
	require.Nil(t, got)
}
