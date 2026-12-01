// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func newOwnershipStores(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "own.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxStatus{}, &models.SandboxSpec{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxstatus.Init(db))
	require.NoError(t, sandboxspec.Init(db))
	return db
}

func decideOwnership(t *testing.T, ctx context.Context, nodeID, sandboxID string, epoch int64) ownershipVerdict {
	t.Helper()
	statuses, err := sandboxstatus.BatchGetUnscoped(ctx, []string{sandboxID})
	require.NoError(t, err)
	placements, err := sandboxspec.BatchGetPlacement(ctx, []string{sandboxID})
	require.NoError(t, err)
	return decideOwnershipFromState(nodeID, sandboxID, epoch, statuses[sandboxID], placements[sandboxID])
}

// TestDecideOwnershipVerdicts covers the verdict table in one place.
func TestDecideOwnershipVerdicts(t *testing.T) {
	newOwnershipStores(t)
	ctx := context.Background()

	// A sandbox whose status row points at another node.
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-moved", "node-b", 1, "template", "node-a", "OnFailure"))
	v := decideOwnership(t, ctx, "node-a", "sb-moved", 0)
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "moved", v.Reason)

	// The new owner is owned.
	v = decideOwnership(t, ctx, "node-b", "sb-moved", 1)
	require.Equal(t, "owned", v.Verdict)

	// Old node reporting a stale generation of a row still on itself: revoked.
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-epoch", "node-a", 5, "", "", "OnFailure"))
	v = decideOwnership(t, ctx, "node-a", "sb-epoch", 4)
	require.Equal(t, "revoked", v.Verdict)

	// A tombstoned row revokes regardless of epoch.
	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-gone", "node-a", 1, "", "", "OnFailure"))
	require.NoError(t, sandboxstatus.SoftDelete(ctx, "sb-gone"))
	v = decideOwnership(t, ctx, "node-a", "sb-gone", 1)
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "deleted", v.Reason)

	// Spec-only sandbox with no status row: still owned by the recorded host.
	require.NoError(t, sandboxspec.Put(ctx, "sb-spec", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
		sandboxspec.PutOptions{HostID: "node-c", HostIP: "10.0.0.3"}))
	v = decideOwnership(t, ctx, "node-c", "sb-spec", 0)
	require.Equal(t, "owned", v.Verdict)
	v = decideOwnership(t, ctx, "node-a", "sb-spec", 0)
	require.Equal(t, "revoked", v.Verdict)

	// Spec-only OnFailure sandbox with no status row must NOT be classified as no_restart.
	require.NoError(t, sandboxspec.Put(ctx, "sb-onfailure-no-status", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType:  "cubebox",
		RestartPolicy: "OnFailure",
		Backend:       "jfs",
	}, sandboxspec.PutOptions{HostID: "node-c", HostIP: "10.0.0.3"}))
	row := sandboxspec.SpecRow{SandboxID: "sb-onfailure-no-status", Backend: "jfs"}
	classes := sandbox.ClassifyNodeSandboxes(context.Background(), []sandboxspec.SpecRow{row})
	require.Equal(t, "evacuable_template", classes[0].Group)
	require.True(t, classes[0].Evacuable)
	require.Equal(t, "OnFailure", classes[0].RestartPolicy)

	// Nothing known anywhere is unknown; the node is never killed from a
	// missing record.
	v = decideOwnership(t, ctx, "node-a", "sb-unknown", 0)
	require.Equal(t, "unknown", v.Verdict)
}

func TestOwnershipVerdictEpochOrdering(t *testing.T) {
	newOwnershipStores(t)
	ctx := context.Background()

	require.NoError(t, sandboxstatus.SetPlacement(ctx, "sb-ep", "node-b", 1, "", "node-a", "OnFailure"))
	// A candidate newer than the stored row is the target of an in-flight
	// move: owned, so a restart before SetPlacement lands does not kill it.
	v := decideOwnership(t, ctx, "node-b", "sb-ep", 2)
	require.Equal(t, "owned", v.Verdict)
	// Same generation, different host: not owned.
	v = decideOwnership(t, ctx, "node-a", "sb-ep", 1)
	require.Equal(t, "revoked", v.Verdict)
}
