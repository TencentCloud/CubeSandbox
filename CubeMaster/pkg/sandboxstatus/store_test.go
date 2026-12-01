// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxstatus

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/sandboxrestart"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newTestDB(t *testing.T) {
	t.Helper()
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	client, err := gorm.Open(sqlite.Open(name), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, client.AutoMigrate(&models.SandboxStatus{}))
	require.NoError(t, Init(client))
	t.Cleanup(func() {
		dbMu.Lock()
		db = nil
		dbMu.Unlock()
	})
}

func TestUpsertIgnoresOlderSeqAndSoftDelete(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	code := int32(1)
	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-1", HostID: "host-a", Phase: "Failed",
		RestartPolicy: "OnFailure", RestartState: "BackOff",
		RestartCount: 1, LastExitCode: &code, LastExitReason: "Error",
		StatusSeq: 2, ReportedAt: now,
	})
	require.NoError(t, err)
	require.True(t, res.Applied)

	res, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-1", HostID: "host-stale", RestartState: "Running",
		StatusSeq: 1, ReportedAt: now,
	})
	require.NoError(t, err)
	require.False(t, res.Applied)
	got, err := Get(ctx, "sb-1")
	require.NoError(t, err)
	require.Equal(t, "host-a", got.HostID)
	require.Equal(t, int64(2), got.StatusSeq)
	require.Equal(t, "BackOff", got.RestartState)

	require.NoError(t, SoftDelete(ctx, "sb-1"))
	_, err = Get(ctx, "sb-1")
	require.ErrorIs(t, err, ErrNotFound)

	res, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-1", HostID: "host-b", RestartState: "Running",
		StatusSeq: 3, ReportedAt: now.Add(time.Second),
	})
	require.NoError(t, err)
	require.False(t, res.Applied)
	require.Equal(t, "deleted", res.Revoked)
	_, err = Get(ctx, "sb-1")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestSoftDeleteWithoutRowBlocksLaterReport(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	require.NoError(t, SoftDelete(ctx, "sb-gone"))
	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-gone", HostID: "host-a", RestartState: "BackOff",
		StatusSeq: 3, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.False(t, res.Applied)
	_, err = Get(ctx, "sb-gone")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestUpsertClearsExitCode(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	code := int32(0)
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", StatusSeq: 1, LastExitCode: &code, LastExitReason: "Error", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	_, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", StatusSeq: 2, LastExitReason: "LivenessProbeFailed", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	got, err := Get(ctx, "sb")
	require.NoError(t, err)
	require.Nil(t, got.LastExitCode)
	require.Equal(t, "LivenessProbeFailed", got.LastExitReason)
}

func TestDisplayPolicyUsesK8sNames(t *testing.T) {
	for _, raw := range []string{"RESTART_POLICY_ON_FAILURE", "always", "", "nope"} {
		if got, want := DisplayPolicy(raw), sandboxrestart.Display(raw); got != want {
			t.Fatalf("DisplayPolicy(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestBatchGetOmitsMissing(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{SandboxID: "sb-1", StatusSeq: 1, ReportedAt: time.Now()})
	require.NoError(t, err)
	_, err = Upsert(ctx, &models.SandboxStatus{SandboxID: "sb-2", StatusSeq: 1, ReportedAt: time.Now()})
	require.NoError(t, err)
	got, err := BatchGet(ctx, []string{"sb-2", "missing", "sb-1"})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Contains(t, got, "sb-1")
	require.Contains(t, got, "sb-2")
}

func TestSetPlacementIncrementsRestartCountAndResetsSeq(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-move", HostID: "host-a", OwnerEpoch: 0,
		RestartPolicy: "OnFailure", RestartState: "Running",
		RestartCount: 2, StatusSeq: 11, ReportedAt: time.Now(),
	})
	require.NoError(t, err)

	require.NoError(t, SetPlacement(ctx, "sb-move", "host-b", 1, "snapshot", "host-a", "OnFailure"))
	got, err := Get(ctx, "sb-move")
	require.NoError(t, err)
	require.Equal(t, "host-b", got.HostID)
	require.Equal(t, int64(1), got.OwnerEpoch)
	require.Equal(t, int32(3), got.RestartCount)
	require.Equal(t, int64(-1), got.StatusSeq)

	// New node's first report starts at seq=0, restart_count=0: must be
	// accepted and must not regress the incremented restart_count.
	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-move", HostID: "host-b", OwnerEpoch: 1,
		RestartPolicy: "OnFailure", RestartState: "Running",
		RestartCount: 0, StatusSeq: 0, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.True(t, res.Applied)
	got, err = Get(ctx, "sb-move")
	require.NoError(t, err)
	require.Equal(t, int32(3), got.RestartCount)
	require.Equal(t, int64(0), got.StatusSeq)

	// Sandbox that never reported before evacuation gets RestartCount=1.
	require.NoError(t, SetPlacement(ctx, "sb-fresh", "host-b", 1, "template", "host-a", "OnFailure"))
	fresh, err := Get(ctx, "sb-fresh")
	require.NoError(t, err)
	require.Equal(t, int32(1), fresh.RestartCount)
	require.Equal(t, "OnFailure", fresh.RestartPolicy)
}

func TestSetPlacementIsConditionalAndTombstoneAware(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	require.NoError(t, SetPlacement(ctx, "sb-cas", "host-b", 2, "snapshot", "host-a", "OnFailure"))
	// Same move replayed is idempotent.
	require.NoError(t, SetPlacement(ctx, "sb-cas", "host-b", 2, "snapshot", "host-a", "OnFailure"))
	// An older writer must not regress the row.
	require.ErrorIs(t, SetPlacement(ctx, "sb-cas", "host-c", 1, "snapshot", "host-a", "OnFailure"), ErrStaleMove)
	// The same generation cannot silently change host.
	require.ErrorIs(t, SetPlacement(ctx, "sb-cas", "host-c", 2, "snapshot", "host-a", "OnFailure"), ErrStaleMove)

	require.NoError(t, SoftDelete(ctx, "sb-cas"))
	require.ErrorIs(t, SetPlacement(ctx, "sb-cas", "host-d", 3, "snapshot", "host-b", "OnFailure"), ErrTombstone)
}

func TestUpsertHigherEpochSelfHealsAndEqualEpochHostMismatchRevokes(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-ep", HostID: "host-a", OwnerEpoch: 0, StatusSeq: 5,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	})
	require.NoError(t, err)

	// A target created with a newer generation repairs the stale row even
	// before SetPlacement lands.
	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-ep", HostID: "host-b", OwnerEpoch: 1, StatusSeq: 0,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.True(t, res.Applied)
	got, err := Get(ctx, "sb-ep")
	require.NoError(t, err)
	require.Equal(t, "host-b", got.HostID)
	require.Equal(t, int64(1), got.OwnerEpoch)

	// A different host at the same non-zero generation is a stale copy.
	res, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-ep", HostID: "host-a", OwnerEpoch: 1, StatusSeq: 9,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.Equal(t, "moved", res.Revoked)
}

func TestUpsertStalePendingDoesNotRevokeNewerReport(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	old := pendingReclaim
	pendingReclaim = func(context.Context, string, string) (*models.NodePendingReclaim, error) {
		return &models.NodePendingReclaim{OwnerEpoch: 1, Reason: "moved"}, nil
	}
	t.Cleanup(func() { pendingReclaim = old })

	res, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-pending", HostID: "host-a", OwnerEpoch: 2, StatusSeq: 1,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.Empty(t, res.Revoked)
	require.True(t, res.Applied)

	pendingReclaim = func(context.Context, string, string) (*models.NodePendingReclaim, error) {
		return &models.NodePendingReclaim{OwnerEpoch: 2, Reason: "moved"}, nil
	}
	res, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-pending", HostID: "host-a", OwnerEpoch: 2, StatusSeq: 2,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.Equal(t, "moved", res.Revoked)
}
