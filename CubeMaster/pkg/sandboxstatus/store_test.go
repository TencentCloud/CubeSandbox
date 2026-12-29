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
	applied, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-1", HostID: "host-a", Phase: "Failed",
		RestartPolicy: "OnFailure", RestartState: "BackOff",
		RestartCount: 1, LastExitCode: &code, LastExitReason: "Error",
		StatusSeq: 2, ReportedAt: now,
	})
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-1", HostID: "host-a", RestartState: "Running",
		StatusSeq: 1, ReportedAt: now,
	})
	require.NoError(t, err)
	require.False(t, applied)
	got, err := Get(ctx, "sb-1")
	require.NoError(t, err)
	require.Equal(t, int64(2), got.StatusSeq)
	require.Equal(t, "BackOff", got.RestartState)

	require.NoError(t, SoftDelete(ctx, "sb-1"))
	_, err = Get(ctx, "sb-1")
	require.ErrorIs(t, err, ErrNotFound)

	applied, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-1", HostID: "host-b", RestartState: "Running",
		StatusSeq: 3, ReportedAt: now.Add(time.Second),
	})
	require.NoError(t, err)
	require.False(t, applied)
	_, err = Get(ctx, "sb-1")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestSoftDeleteWithoutRowBlocksLaterReport(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	require.NoError(t, SoftDelete(ctx, "sb-gone"))
	applied, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-gone", HostID: "host-a", RestartState: "BackOff",
		StatusSeq: 3, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.False(t, applied)
	_, err = Get(ctx, "sb-gone")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestUpsertIgnoresAnotherHostAndKeepsRestartCount(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "host-a", RestartCount: 4, StatusSeq: 1, ReportedAt: time.Now(),
	})
	require.NoError(t, err)

	// A stale owner cannot take the row back, even with a larger seq.
	applied, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "host-b", RestartState: "Running",
		RestartCount: 1, StatusSeq: 999, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.False(t, applied)
	got, err := Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "host-a", got.HostID)

	// The target's first report must not regress restart_count.
	require.NoError(t, UpdateHost(ctx, "sb", "host-b", "OnFailure"))
	applied, err = Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "host-b", RestartCount: 0, StatusSeq: 0, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.True(t, applied)
	got, err = Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "host-b", got.HostID)
	require.Equal(t, int32(5), got.RestartCount)
	for _, host := range []string{"host-a", ""} {
		applied, err = Upsert(ctx, &models.SandboxStatus{SandboxID: "sb", HostID: host, StatusSeq: 1000})
		require.NoError(t, err)
		require.False(t, applied, "a late source or empty owner must not replace the target")
	}
}

func TestUpsertAppliesStablePeriodReset(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "host-a", RestartCount: 1, RestartState: "Running",
		StatusSeq: 3, ReportedAt: time.Now(),
	})
	require.NoError(t, err)

	// The node clears the streak; that decrease must be applied.
	applied, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb", HostID: "host-a", RestartCount: 0, RestartState: "Running",
		StatusSeq: 4, ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.True(t, applied)
	got, err := Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, int32(0), got.RestartCount)
}

func TestUpdateHostMovesRowAndCreatesMissing(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-move", HostID: "host-a", RestartCount: 2,
		RestartPolicy: "OnFailure", RestartState: "Running", StatusSeq: 11, ReportedAt: time.Now(),
	})
	require.NoError(t, err)

	require.NoError(t, UpdateHost(ctx, "sb-move", "host-b", "OnFailure"))
	got, err := Get(ctx, "sb-move")
	require.NoError(t, err)
	require.Equal(t, "host-b", got.HostID)
	require.Equal(t, int32(3), got.RestartCount)
	require.Equal(t, int64(-1), got.StatusSeq)
	require.Equal(t, "OnFailure", got.RestartPolicy)

	// A missing row is created with the policy.
	require.NoError(t, UpdateHost(ctx, "sb-fresh", "host-b", "OnFailure"))
	fresh, err := Get(ctx, "sb-fresh")
	require.NoError(t, err)
	require.Equal(t, "host-b", fresh.HostID)
	require.Equal(t, int64(-1), fresh.StatusSeq)
	require.Equal(t, int32(1), fresh.RestartCount)
	require.Equal(t, "OnFailure", fresh.RestartPolicy)

	// A tombstone is never revived.
	require.NoError(t, SoftDelete(ctx, "sb-gone"))
	require.Error(t, UpdateHost(ctx, "sb-gone", "host-b", "OnFailure"))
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

func TestBatchGetUnscopedKeepsTombstones(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{SandboxID: "sb-live", HostID: "host-a", StatusSeq: 1, ReportedAt: time.Now()})
	require.NoError(t, err)
	require.NoError(t, SoftDelete(ctx, "sb-gone"))

	got, err := BatchGetUnscoped(ctx, []string{"sb-live", "sb-gone", "missing"})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.False(t, got["sb-live"].DeletedAt.Valid)
	require.True(t, got["sb-gone"].DeletedAt.Valid)
}

// TestUpdateHostAndSoftDeleteTargetPrimaryKey locks in the InnoDB index_merge
// deadlock fix: UPDATE statements on t_cube_sandbox_status must target PRIMARY
// (id = ?) instead of combining sandbox_id = ? with deleted_at IS NULL.
func TestUpdateHostAndSoftDeleteTargetPrimaryKey(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	_, err := Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-pk", HostID: "host-a", StatusSeq: 1, ReportedAt: time.Now(),
	})
	require.NoError(t, err)

	client := getDB()
	var writeSQLs []string
	const updateCB = "test:capture_status_updates"
	const deleteCB = "test:capture_status_deletes"
	require.NoError(t, client.Callback().Update().After("gorm:update").Register(updateCB, func(tx *gorm.DB) {
		writeSQLs = append(writeSQLs, tx.Statement.SQL.String())
	}))
	require.NoError(t, client.Callback().Delete().After("gorm:delete").Register(deleteCB, func(tx *gorm.DB) {
		writeSQLs = append(writeSQLs, tx.Statement.SQL.String())
	}))
	t.Cleanup(func() {
		_ = client.Callback().Update().Remove(updateCB)
		_ = client.Callback().Delete().Remove(deleteCB)
	})

	require.NoError(t, UpdateHost(ctx, "sb-pk", "host-b", "OnFailure"))
	require.NoError(t, SoftDelete(ctx, "sb-pk"))
	// Second SoftDelete on an already-tombstoned row should be a no-op without
	// issuing another UPDATE.
	require.NoError(t, SoftDelete(ctx, "sb-pk"))

	require.Len(t, writeSQLs, 2, "expected one UPDATE for UpdateHost and one soft-delete UPDATE for SoftDelete")
	for _, sql := range writeSQLs {
		lower := strings.ToLower(sql)
		whereIdx := strings.Index(lower, " where ")
		require.Greater(t, whereIdx, 0, "expected WHERE clause in %q", sql)
		where := lower[whereIdx:]
		require.Contains(t, where, "id = ?", "UPDATE must filter by primary key: %s", sql)
		require.NotContains(t, where, "sandbox_id", "UPDATE must not filter by sandbox_id alongside deleted_at IS NULL: %s", sql)
	}
}
