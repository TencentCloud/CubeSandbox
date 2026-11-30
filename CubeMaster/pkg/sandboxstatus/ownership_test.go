// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxstatus

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newOwnershipTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := "file:" + t.Name() + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(&models.SandboxStatus{}))
	require.NoError(t, Init(client))
	t.Cleanup(func() {
		dbMu.Lock()
		db = nil
		dbMu.Unlock()
	})
	return client
}

// TestOwnerEpochOutranksStatusSeq locks the rule that makes the stale copy on
// a lost node harmless: the old owner may have a huge seq, but a lower epoch
// can never overwrite the new owner's row.
func TestOwnerEpochOutranksStatusSeq(t *testing.T) {
	newOwnershipTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-a", OwnerEpoch: 0, StatusSeq: 900,
		RestartState: "Running", RestartPolicy: "OnFailure", ReportedAt: now,
	})
	require.NoError(t, err)
	require.True(t, res.Applied)

	// The target node's first report: a tiny seq, but a newer generation.
	res, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-b", OwnerEpoch: 1, StatusSeq: 1,
		RestartState: "Running", RestartPolicy: "OnFailure", ReportedAt: now.Add(time.Second),
	})
	require.NoError(t, err)
	require.True(t, res.Applied, "a higher epoch must be accepted regardless of seq")

	got, err := Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", got.HostID)
	require.Equal(t, int64(1), got.OwnerEpoch)
	require.Equal(t, int64(1), got.StatusSeq)

	// The old node keeps reporting with its stale generation.
	res, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-a", OwnerEpoch: 0, StatusSeq: 5000,
		RestartState: "Running", RestartPolicy: "OnFailure", ReportedAt: now.Add(2 * time.Second),
	})
	require.NoError(t, err)
	require.False(t, res.Applied)
	require.Equal(t, "moved", res.Revoked)

	got, err = Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", got.HostID)
	require.Equal(t, int64(1), got.StatusSeq)
}

// TestOwnerEpochIgnoresStaleSeqWithinGeneration keeps the pre-existing seq
// behaviour for one owner.
func TestOwnerEpochIgnoresStaleSeqWithinGeneration(t *testing.T) {
	newOwnershipTestDB(t)
	ctx := context.Background()
	now := time.Now()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-a", OwnerEpoch: 3, StatusSeq: 10, ReportedAt: now,
	})
	require.NoError(t, err)
	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-a", OwnerEpoch: 3, StatusSeq: 9, ReportedAt: now,
	})
	require.NoError(t, err)
	require.False(t, res.Applied)
	require.Empty(t, res.Revoked)
}

// TestSoftDeletedRowRevokesReport makes a late report after destroy a reclaim
// signal instead of a resurrection.
func TestSoftDeletedRowRevokesReport(t *testing.T) {
	newOwnershipTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{SandboxID: "sb", HostID: "node-a", StatusSeq: 1, ReportedAt: time.Now()})
	require.NoError(t, err)
	require.NoError(t, SoftDelete(ctx, "sb"))

	res, err := Upsert(ctx, &models.SandboxStatus{SandboxID: "sb", HostID: "node-a", StatusSeq: 2, ReportedAt: time.Now()})
	require.NoError(t, err)
	require.False(t, res.Applied)
	require.Equal(t, "deleted", res.Revoked)
}

// TestSetPlacementMovesRow covers both the update and the create-fallback for
// a sandbox that never reported before the move.
func TestSetPlacementMovesRow(t *testing.T) {
	newOwnershipTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-a", OwnerEpoch: 0, StatusSeq: 4, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.NoError(t, SetPlacement(ctx, "sb", "node-b", 1, "template", "node-a", "OnFailure"))

	got, err := Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", got.HostID)
	require.Equal(t, int64(1), got.OwnerEpoch)
	require.Equal(t, "template", got.RestoreSource)
	require.Equal(t, "node-a", got.EvacuatedFrom)

	// No prior row: SetPlacement creates the minimum the batch needs without
	// forging "Never".
	require.NoError(t, SetPlacement(ctx, "sb-new", "node-b", 1, "template", "node-a", ""))
	got, err = Get(ctx, "sb-new")
	require.NoError(t, err)
	require.Equal(t, "node-b", got.HostID)
	require.Equal(t, int64(1), got.OwnerEpoch)
	require.Equal(t, "", got.RestartPolicy)
}

// TestPendingReclaimBlocksReport proves a node that was told to reclaim a
// sandbox cannot report it back to life, even before its local destroy ends.
func TestPendingReclaimBlocksReport(t *testing.T) {
	newOwnershipTestDB(t)
	ctx := context.Background()
	prev := pendingReclaim
	t.Cleanup(func() { pendingReclaim = prev })
	pendingReclaim = func(_ context.Context, nodeID, sandboxID string) (*models.NodePendingReclaim, error) {
		if nodeID == "node-a" && sandboxID == "sb" {
			return &models.NodePendingReclaim{NodeID: nodeID, SandboxID: sandboxID, Reason: "moved"}, nil
		}
		return nil, nil
	}

	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "node-a", StatusSeq: 1, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.False(t, res.Applied)
	require.Equal(t, "moved", res.Revoked)
	_, err = Get(ctx, "sb")
	require.ErrorIs(t, err, ErrNotFound)
}
