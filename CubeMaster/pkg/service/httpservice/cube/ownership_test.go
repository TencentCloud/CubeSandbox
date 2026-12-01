// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func newOwnershipStores(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "own.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxStatus{}, &models.SandboxSpec{}, &models.NodePendingReclaim{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxstatus.Init(db))
	require.NoError(t, sandboxspec.Init(db))
	require.NoError(t, ownerreclaim.Init(db))
	return db
}

// TestDecideOwnershipVerdicts covers the design table in one place.
func TestDecideOwnershipVerdicts(t *testing.T) {
	newOwnershipStores(t)
	ctx := context.Background()

	// A sandbox whose status row points at another node.
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-moved", "node-b", 1, "template", "node-a", "OnFailure"))
	v := decideOwnership(ctx, "node-a", "sb-moved", 0)
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "moved", v.Reason)

	// The new owner is owned.
	v = decideOwnership(ctx, "node-b", "sb-moved", 1)
	require.Equal(t, "owned", v.Verdict)

	// Old node reporting a stale generation of a row still on itself: revoked.
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-epoch", "node-a", 5, "", "", "OnFailure"))
	v = decideOwnership(ctx, "node-a", "sb-epoch", 4)
	require.Equal(t, "revoked", v.Verdict)

	// A pending reclaim row outranks the status row.
	require.NoError(t, ownerreclaim.Record(ctx, &models.NodePendingReclaim{
		NodeID: "node-a", SandboxID: "sb-moved", OwnerEpoch: 0, Reason: "moved", Kind: "sandbox", CreatedAt: time.Now(),
	}))
	v = decideOwnership(ctx, "node-a", "sb-moved", 0)
	require.Equal(t, "revoked", v.Verdict)

	// Spec-only sandbox with no status row: still owned by the recorded host.
	require.NoError(t, sandboxspec.Put(ctx, "sb-spec", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
		sandboxspec.PutOptions{HostID: "node-c", HostIP: "10.0.0.3"}))
	v = decideOwnership(ctx, "node-c", "sb-spec", 0)
	require.Equal(t, "owned", v.Verdict)
	v = decideOwnership(ctx, "node-a", "sb-spec", 0)
	require.Equal(t, "revoked", v.Verdict)

	// Spec-only OnFailure sandbox with no status row must NOT be classified as no_restart.
	require.NoError(t, sandboxspec.Put(ctx, "sb-onfailure-no-status", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType:  "cubebox",
		RestartPolicy: "OnFailure",
		Backend:       "jfs",
	}, sandboxspec.PutOptions{HostID: "node-c", HostIP: "10.0.0.3"}))
	view := classifySandbox(ctx, sandboxspec.SpecRow{SandboxID: "sb-onfailure-no-status", Backend: "jfs"})
	require.Equal(t, "evacuable_template", view.Group)
	require.True(t, view.Evacuable)
	require.Equal(t, "OnFailure", view.RestartPolicy)

	// Verify atomic TakeByNode only returns rows once (purge idempotency).
	taken1, err := ownerreclaim.TakeByNode(ctx, "node-a")
	require.NoError(t, err)
	require.Len(t, taken1, 1)
	require.Equal(t, "sb-moved", taken1[0].SandboxID)
	taken2, err := ownerreclaim.TakeByNode(ctx, "node-a")
	require.NoError(t, err)
	require.Empty(t, taken2)

	// Nothing known anywhere: unknown, unless the node claims a generation.
	v = decideOwnership(ctx, "node-a", "sb-unknown", 0)
	require.Equal(t, "unknown", v.Verdict)
	v = decideOwnership(ctx, "node-a", "sb-unknown", 2)
	require.Equal(t, "owned", v.Verdict)
}

func TestOwnershipVerdictEpochOrdering(t *testing.T) {
	newOwnershipStores(t)
	ctx := context.Background()

	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-ep", "node-b", 1, "", "node-a", "OnFailure"))
	// A candidate newer than the stored row is the target of an in-flight
	// move: owned, so a restart before SetPlacement does not kill it.
	v := decideOwnership(ctx, "node-b", "sb-ep", 2)
	require.Equal(t, "owned", v.Verdict)
	// Same generation, different host: not owned.
	v = decideOwnership(ctx, "node-a", "sb-ep", 1)
	require.Equal(t, "revoked", v.Verdict)

	// A pending intent older than the report does not veto the newer copy.
	require.NoError(t, ownerreclaim.Record(ctx, &models.NodePendingReclaim{
		NodeID: "node-a", SandboxID: "sb-ep", OwnerEpoch: 0, Reason: "moved", Kind: "sandbox", CreatedAt: time.Now(),
	}))
	v = decideOwnership(ctx, "node-b", "sb-ep", 2)
	require.Equal(t, "owned", v.Verdict)

	// A pending intent at or above the report does.
	require.NoError(t, ownerreclaim.Record(ctx, &models.NodePendingReclaim{
		NodeID: "node-c", SandboxID: "sb-ep", OwnerEpoch: 3, Reason: "moved", Kind: "sandbox", CreatedAt: time.Now(),
	}))
	v = decideOwnership(ctx, "node-c", "sb-ep", 2)
	require.Equal(t, "revoked", v.Verdict)
}
