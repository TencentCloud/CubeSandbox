// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
)

func newEvacuationSpecStore(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "evac.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxspec.Init(db))
	t.Cleanup(func() { _ = sandboxspec.Init(nil) })
	require.NoError(t, sandboxspec.Put(context.Background(), "sb", &types.CreateCubeSandboxReq{
		InstanceType:  "cubebox",
		RestartPolicy: "OnFailure",
		Backend:       "jfs",
	}, sandboxspec.PutOptions{HostID: "node-a"}))
	return db
}

func TestEvacuateNodeAbortsOnPrefetchFailure(t *testing.T) {
	newEvacuationSpecStore(t)
	orig := listEvacuationSnapshotsFn
	t.Cleanup(func() { listEvacuationSnapshotsFn = orig })
	listEvacuationSnapshotsFn = func(context.Context, []string) (map[string][]snapshotsource.Snapshot, error) {
		return nil, errors.New("db down")
	}

	_, err := EvacuateNode(context.Background(), EvacuateOptions{SourceNodeID: "node-a", DryRun: true})
	require.ErrorContains(t, err, "load snapshots")
	require.ErrorContains(t, err, "db down")
}

func TestEvacuateNodeFiltersRequestedSandboxes(t *testing.T) {
	newEvacuationSpecStore(t)
	for _, id := range []string{"sb-1", "sb-2", "sb-3"} {
		require.NoError(t, sandboxspec.Put(context.Background(), id, &types.CreateCubeSandboxReq{
			InstanceType:  "cubebox",
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
		}, sandboxspec.PutOptions{HostID: "node-a"}))
	}
	origList := listEvacuationSnapshotsFn
	origGet := getEvacuationSnapshotsFn
	t.Cleanup(func() {
		listEvacuationSnapshotsFn = origList
		getEvacuationSnapshotsFn = origGet
	})
	listEvacuationSnapshotsFn = func(context.Context, []string) (map[string][]snapshotsource.Snapshot, error) {
		return map[string][]snapshotsource.Snapshot{}, nil
	}
	getEvacuationSnapshotsFn = func(context.Context, []string) (map[string]*snapshotsource.Snapshot, error) {
		return map[string]*snapshotsource.Snapshot{}, nil
	}

	result, err := EvacuateNode(context.Background(), EvacuateOptions{
		SourceNodeID: "node-a",
		SandboxIDs:   []string{"sb-1"},
		DryRun:       true,
	})
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, "sb-1", result.Items[0].SandboxID)
	require.Equal(t, 1, result.Planned)
	require.Equal(t, 0, result.Skipped)
}

func TestEvacuateNodeDryRunCountsPlanned(t *testing.T) {
	newEvacuationSpecStore(t)
	origList := listEvacuationSnapshotsFn
	origGet := getEvacuationSnapshotsFn
	t.Cleanup(func() {
		listEvacuationSnapshotsFn = origList
		getEvacuationSnapshotsFn = origGet
	})
	listEvacuationSnapshotsFn = func(context.Context, []string) (map[string][]snapshotsource.Snapshot, error) {
		return map[string][]snapshotsource.Snapshot{}, nil
	}
	getEvacuationSnapshotsFn = func(context.Context, []string) (map[string]*snapshotsource.Snapshot, error) {
		return map[string]*snapshotsource.Snapshot{}, nil
	}

	result, err := EvacuateNode(context.Background(), EvacuateOptions{SourceNodeID: "node-a", DryRun: true})
	require.NoError(t, err)
	require.Equal(t, 1, result.Planned)
	require.Equal(t, 0, result.Skipped)
	require.Equal(t, 0, result.Succeeded)
	require.Equal(t, EvacuatePlanned, result.Items[0].State)
}

func TestEvacuateNodeUsesAuthoritativeSourceNodeForCordonCheck(t *testing.T) {
	newEvacuationSpecStore(t)
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)

	// localcache still thinks node-a is schedulable.
	localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: false})

	origHealthy := healthyNodeList
	origList := listEvacuationSnapshotsFn
	origGet := getEvacuationSnapshotsFn
	t.Cleanup(func() {
		healthyNodeList = origHealthy
		listEvacuationSnapshotsFn = origList
		getEvacuationSnapshotsFn = origGet
	})
	healthyNodeList = func() node.NodeList {
		return node.NodeList{{InsID: "node-b", IP: "10.0.0.2", Healthy: true}}
	}
	listEvacuationSnapshotsFn = func(context.Context, []string) (map[string][]snapshotsource.Snapshot, error) {
		return map[string][]snapshotsource.Snapshot{}, nil
	}
	getEvacuationSnapshotsFn = func(context.Context, []string) (map[string]*snapshotsource.Snapshot, error) {
		return map[string]*snapshotsource.Snapshot{}, nil
	}

	// Without SourceNode, stale localcache rejects evacuation.
	_, err := EvacuateNode(context.Background(), EvacuateOptions{
		SourceNodeID: "node-a",
		SandboxIDs:   []string{"missing-sb"},
	})
	require.ErrorContains(t, err, "still schedulable")

	// With an authoritative cordoned SourceNode, evacuation passes the cordon check.
	src := &node.Node{InsID: "node-a", IP: "10.0.0.1"}
	src.SetSchedulingDisabled(true)
	res, err := EvacuateNode(context.Background(), EvacuateOptions{
		SourceNodeID: "node-a",
		SourceNode:   src,
		SandboxIDs:   []string{"missing-sb"},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Skipped)

	// With an authoritative uncordoned SourceNode, evacuation is still rejected.
	uncordoned := &node.Node{InsID: "node-a", IP: "10.0.0.1"}
	_, err = EvacuateNode(context.Background(), EvacuateOptions{
		SourceNodeID: "node-a",
		SourceNode:   uncordoned,
		SandboxIDs:   []string{"missing-sb"},
	})
	require.ErrorContains(t, err, "still schedulable")
}
