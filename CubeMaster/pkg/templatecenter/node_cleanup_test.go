// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func newNodeCleanupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&models.TemplateDefinition{},
		&models.TemplateReplica{},
		&models.ArtifactNodePlacement{},
		&models.TemplateImageJob{},
		&models.SnapshotRecord{},
		&models.SnapshotRuntimeActive{},
		&models.SnapshotRuntimeRef{},
	))
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	oldDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldDB })
	return db
}

func TestCleanupDeletedNodeRemovesReplicasAndRefreshesTemplateStatus(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()

	for _, def := range []models.TemplateDefinition{
		{TemplateID: "tpl-multi", Status: StatusReady},
		{TemplateID: "tpl-only", Status: StatusReady},
		{TemplateID: "tpl-remain-failed", Status: StatusReady},
		{TemplateID: "tpl-tomb", Status: StatusFailed},
	} {
		def = def
		require.NoError(t, db.Create(&def).Error)
	}
	for _, rep := range []models.TemplateReplica{
		{TemplateID: "tpl-multi", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		{TemplateID: "tpl-multi", NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusReady},
		{TemplateID: "tpl-only", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		{TemplateID: "tpl-remain-failed", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		{TemplateID: "tpl-remain-failed", NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusFailed, CleanupRequired: true},
		{TemplateID: "tpl-tomb", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusFailed, CleanupRequired: true},
	} {
		rep = rep
		require.NoError(t, db.Create(&rep).Error)
	}
	require.NoError(t, db.Create(&models.ArtifactNodePlacement{
		ArtifactID: "art-1", NodeID: "node-a", NodeIP: "10.0.0.1", DeferredAt: 123,
	}).Error)
	require.NoError(t, db.Create(&models.ArtifactNodePlacement{
		ArtifactID: "art-1", NodeID: "node-b", NodeIP: "10.0.0.2",
	}).Error)
	for _, job := range []models.TemplateImageJob{
		{JobID: "job-pending", NodeID: "node-a", Status: JobStatusPending},
		{JobID: "job-running", NodeID: "node-a", Status: JobStatusRunning},
		{JobID: "job-ready", NodeID: "node-a", Status: JobStatusReady},
		{JobID: "job-other", NodeID: "node-b", Status: JobStatusPending},
	} {
		job = job
		require.NoError(t, db.Create(&job).Error)
	}
	for _, snap := range []models.SnapshotRecord{
		{SnapshotID: "snap-xfs-ready", OriginNodeID: "node-a", Backend: constants.SnapshotBackendXFS, Status: StatusReady},
		{SnapshotID: "snap-xfs-creating", OriginNodeID: "node-a", Backend: constants.SnapshotBackendXFS, Status: StatusCreating},
		{SnapshotID: "snap-jfs-not-ready", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady},
		{SnapshotID: "snap-other", OriginNodeID: "node-b", Backend: constants.SnapshotBackendXFS, Status: StatusReady},
	} {
		snap = snap
		require.NoError(t, db.Create(&snap).Error)
	}

	t.Cleanup(func() {
		for _, id := range []string{"tpl-multi", "tpl-only", "tpl-remain-failed", "tpl-tomb"} {
			invalidateTemplateCaches(id)
		}
	})

	res, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, int64(4), res.ReplicasDeleted)
	require.Equal(t, int64(1), res.PlacementsDeleted)
	require.Equal(t, int64(2), res.JobsFailed)
	require.Equal(t, int64(3), res.LocalSnapshotsFailed)
	require.Equal(t, 3, res.TemplatesRefreshed)

	var left int64
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("node_id = ?", "node-a").Count(&left).Error)
	require.Zero(t, left)
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("node_id = ?", "node-b").Count(&left).Error)
	require.Equal(t, int64(2), left)
	require.NoError(t, db.Table(constants.ArtifactNodePlacementTableName).Where("node_id = ?", "node-a").Count(&left).Error)
	require.Zero(t, left)
	require.NoError(t, db.Table(constants.ArtifactNodePlacementTableName).Where("node_id = ?", "node-b").Count(&left).Error)
	require.Equal(t, int64(1), left)

	statusOf := func(id string) models.TemplateDefinition {
		t.Helper()
		var def models.TemplateDefinition
		require.NoError(t, db.Where("template_id = ?", id).First(&def).Error)
		return def
	}
	require.Equal(t, StatusReady, statusOf("tpl-multi").Status)
	only := statusOf("tpl-only")
	require.Equal(t, StatusFailed, only.Status)
	require.Contains(t, only.LastError, "no ready replicas remaining")
	require.Equal(t, StatusFailed, statusOf("tpl-remain-failed").Status)
	require.Equal(t, StatusFailed, statusOf("tpl-tomb").Status)
	require.False(t, statusOf("tpl-tomb").DeletedAt.Valid)

	jobStatus := func(jobID string) models.TemplateImageJob {
		t.Helper()
		var job models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
		return job
	}
	require.Equal(t, JobStatusFailed, jobStatus("job-pending").Status)
	require.Equal(t, "node deleted", jobStatus("job-pending").ErrorMessage)
	require.Equal(t, JobStatusFailed, jobStatus("job-running").Status)
	require.Equal(t, JobStatusReady, jobStatus("job-ready").Status)
	require.Equal(t, JobStatusPending, jobStatus("job-other").Status)

	snapStatus := func(id string) models.SnapshotRecord {
		t.Helper()
		var snap models.SnapshotRecord
		require.NoError(t, db.Where("snapshot_id = ?", id).First(&snap).Error)
		return snap
	}
	require.Equal(t, StatusFailed, snapStatus("snap-xfs-ready").Status)
	require.Equal(t, "origin node deleted", snapStatus("snap-xfs-ready").LastError)
	require.Equal(t, StatusFailed, snapStatus("snap-xfs-creating").Status)
	// Shared snapshot without a Ready remote publish cannot be restored
	// anywhere once its origin node is gone.
	require.Equal(t, StatusFailed, snapStatus("snap-jfs-not-ready").Status)
	require.Equal(t, StatusReady, snapStatus("snap-other").Status)

	// Idempotent second call removes nothing and changes no status.
	res2, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Zero(t, res2.ReplicasDeleted)
	require.Zero(t, res2.PlacementsDeleted)
	require.Zero(t, res2.JobsFailed)
	require.Zero(t, res2.LocalSnapshotsFailed)
	require.Zero(t, res2.TemplatesRefreshed)
	require.Equal(t, StatusReady, statusOf("tpl-multi").Status)
}

func TestSnapshotRuntimeRefsByNodeCountAndRelease(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()

	for _, ref := range []models.SnapshotRuntimeActive{
		{SnapshotID: "snap-1", SandboxID: "sb-1", BindingType: SnapshotRuntimeBindingMemoryBacking, NodeID: "node-a", NodeIP: "10.0.0.1", AttachedAt: time.Now()},
		{SnapshotID: "snap-2", SandboxID: "sb-2", BindingType: "create_pending", NodeID: "node-a", NodeIP: "10.0.0.1", AttachedAt: time.Now()},
		{SnapshotID: "snap-3", SandboxID: "sb-3", BindingType: SnapshotRuntimeBindingMemoryBacking, NodeID: "node-b", NodeIP: "10.0.0.2", AttachedAt: time.Now()},
	} {
		ref = ref
		require.NoError(t, db.Create(&ref).Error)
	}

	count, err := CountActiveSnapshotRuntimeRefsByNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, int64(2), count)

	released, err := ReleaseSnapshotRuntimeRefsByNode(ctx, "node-a", "node force-deleted")
	require.NoError(t, err)
	require.Equal(t, 2, released)
	count, err = CountActiveSnapshotRuntimeRefsByNode(ctx, "node-a")
	require.NoError(t, err)
	require.Zero(t, count)

	var bCount int64
	require.NoError(t, db.Table(constants.SnapshotRuntimeActiveTableName).Where("node_id = ?", "node-b").Count(&bCount).Error)
	require.Equal(t, int64(1), bCount)
	var history int64
	require.NoError(t, db.Table(constants.SnapshotRuntimeRefTableName).
		Where("node_id = ? AND status = ? AND last_error = ?", "node-a", SnapshotRuntimeRefStatusReleased, "node force-deleted").
		Count(&history).Error)
	require.Equal(t, int64(2), history)
}

func TestReconcileSnapshotReplicaPresenceSkipsRemovedNode(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.Create(&models.SnapshotRecord{
		SnapshotID: "snap-removed", OriginNodeID: "node-gone", OriginNodeIP: "10.0.0.9",
		Backend: constants.SnapshotBackendXFS, Status: StatusReady,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "snap-removed", NodeID: "node-gone", NodeIP: "10.0.0.9", Status: ReplicaStatusReady,
	}).Error)

	// A loaded view containing only another node.
	localcache.SetNodeForTest(&node.Node{InsID: "node-other", IP: "10.0.0.8", Healthy: true})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	calls := 0
	patches.ApplyFunc(getLocalSnapshotOnCubelet, func(context.Context, string, *cubeboxv1.GetLocalSnapshotRequest) (*cubeboxv1.GetLocalSnapshotResponse, error) {
		calls++
		return &cubeboxv1.GetLocalSnapshotResponse{}, nil
	})

	require.NoError(t, reconcileSnapshotReplicaPresence(ctx))
	require.Zero(t, calls, "removed node must not be dialed")
}

func TestEvictSnapshotStorageStateClearsCaches(t *testing.T) {
	resetSnapshotStorageCachesForTest(t)
	cacheSnapshotStorageState("node-1", "10.0.0.1", snapshotStorageState{
		NodeID: "node-1", NodeIP: "10.0.0.1", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	evictSnapshotStorageState("node-1", "10.0.0.1")
	snapshotStorageCache.RLock()
	_, byID := snapshotStorageCache.byNode["node-1"]
	_, byIP := snapshotStorageCache.byNode["10.0.0.1"]
	snapshotStorageCache.RUnlock()
	require.False(t, byID)
	require.False(t, byIP)
}

func TestWarmReadyTemplateLocalitySkipsRemovedNode(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-warm-gone", NodeID: "node-gone", NodeIP: "10.0.0.9", Status: ReplicaStatusReady,
	}).Error)
	t.Cleanup(func() { invalidateTemplateCaches("tpl-warm-gone") })

	localcache.SetNodeForTest(&node.Node{InsID: "node-other", IP: "10.0.0.8", Healthy: true})
	require.NoError(t, warmReadyTemplateLocality(ctx))
	if _, ok := getCachedTemplateLocality("tpl-warm-gone"); ok {
		t.Fatal("warm locality must skip replicas of nodes missing from the cluster view")
	}
}

func TestCleanupDeletedNodeReanchorsSharedTemplateReplica(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	variantID, _, ok := hostcompat.TemplateVariantID("tpl-shared", "cpu-a", "6.6")
	require.True(t, ok)
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-shared", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
		Status: ReplicaStatusReady, TemplateVariantID: variantID,
		GuestImageVersion: "guest-1", AgentVersion: "agent-1", KernelVersion: "kernel-1", ShimVersion: "shim-1",
	}).Error)
	require.NoError(t, db.Create(&models.ArtifactNodePlacement{
		ArtifactID: "art-1", NodeID: "node-a", NodeIP: "10.0.0.1",
	}).Error)
	localcache.SetNodeForTest(&node.Node{
		InsID: "node-b", IP: "10.0.0.2", Healthy: true, InstanceType: "cubebox",
		HostFacts: &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "6.6"},
	})
	t.Cleanup(func() { invalidateTemplateCaches("tpl-shared") })

	res, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Zero(t, res.ReplicasDeleted)
	require.Equal(t, int64(1), res.PlacementsDeleted)
	require.Equal(t, 1, res.TemplatesRefreshed)

	var def models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").First(&def).Error)
	require.Equal(t, StatusReady, def.Status)
	var row models.TemplateReplica
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").First(&row).Error)
	require.Equal(t, "node-b", row.NodeID)
	require.Equal(t, "10.0.0.2", row.NodeIP)
	require.Equal(t, variantID, row.TemplateVariantID)
	require.Equal(t, "guest-1", row.GuestImageVersion)
	require.Equal(t, "agent-1", row.AgentVersion)
	require.NoError(t, EnsureReadyReplica(ctx, "tpl-shared"))
	resolved, err := resolveReadyJFSTemplateVariant(ctx, "tpl-shared", "")
	require.NoError(t, err)
	require.Equal(t, variantID, resolved)
	versions, found, err := resolveReadyTemplateReplicaComponents(ctx, "tpl-shared", "node-b", "", false)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "guest-1", versions.GuestImage)
	require.Equal(t, "shim-1", versions.Shim)
}

func TestCleanupDeletedNodePreservesSharedTemplateWithoutPeer(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	variantID, _, ok := hostcompat.TemplateVariantID("tpl-shared", "cpu-a", "6.6")
	require.True(t, ok)
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-shared", Status: StatusReady, StorageBackend: constants.SnapshotBackendJFS, InstanceType: "cubebox",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
		Status: ReplicaStatusReady, TemplateVariantID: variantID, GuestImageVersion: "guest-1",
	}).Error)
	t.Cleanup(func() { invalidateTemplateCaches("tpl-shared") })

	res, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Zero(t, res.ReplicasDeleted)

	var def models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").First(&def).Error)
	require.Equal(t, StatusReady, def.Status)
	var rows []models.TemplateReplica
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, variantID, rows[0].TemplateVariantID)
	require.Equal(t, "guest-1", rows[0].GuestImageVersion)
	require.NoError(t, EnsureReadyReplica(ctx, "tpl-shared"))
	resolved, err := resolveReadyJFSTemplateVariant(ctx, "tpl-shared", "")
	require.NoError(t, err)
	require.Equal(t, variantID, resolved)
}

func TestCleanupDeletedNodeSkipsTransientTemplateStates(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	states := map[string]string{
		"tpl-deleting": StatusDeleting,
		"tpl-creating": StatusCreating,
		"tpl-pending":  StatusPending,
	}
	for templateID, status := range states {
		require.NoError(t, db.Create(&models.TemplateDefinition{TemplateID: templateID, Status: status}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: templateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady,
		}).Error)
	}
	res, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, int64(3), res.ReplicasDeleted)
	require.Zero(t, res.TemplatesRefreshed)
	for templateID, status := range states {
		var def models.TemplateDefinition
		require.NoError(t, db.Where("template_id = ?", templateID).First(&def).Error)
		require.Equal(t, status, def.Status)
		require.Empty(t, def.LastError)
	}
}

func TestCleanupDeletedNodePreservesCrossNodeSharedSnapshotMetadata(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.SnapshotRecord{
		SnapshotID: "snap-shared-ok", OriginNodeID: "node-a", OriginNodeIP: "10.0.0.1",
		Backend: constants.SnapshotBackendCubestor, RemoteStatus: constants.RemoteStatusReady, Status: StatusReady,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "snap-shared-ok", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady,
		GuestImageVersion: "guest-1", AgentVersion: "agent-1",
	}).Error)
	require.NoError(t, db.Create(&models.SnapshotRecord{
		SnapshotID: "snap-shared-failed", OriginNodeID: "node-a", OriginNodeIP: "10.0.0.1",
		Backend: constants.SnapshotBackendCubestor, RemoteStatus: constants.RemoteStatusFailed, Status: StatusReady,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "snap-shared-failed", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady,
	}).Error)

	res, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, int64(1), res.ReplicasDeleted)
	require.Equal(t, int64(1), res.LocalSnapshotsFailed)

	var okSnap models.SnapshotRecord
	require.NoError(t, db.Where("snapshot_id = ?", "snap-shared-ok").First(&okSnap).Error)
	require.Equal(t, StatusReady, okSnap.Status)
	var okRows []models.TemplateReplica
	require.NoError(t, db.Where("template_id = ?", "snap-shared-ok").Find(&okRows).Error)
	require.Len(t, okRows, 1)
	require.Equal(t, "guest-1", okRows[0].GuestImageVersion)

	var failedSnap models.SnapshotRecord
	require.NoError(t, db.Where("snapshot_id = ?", "snap-shared-failed").First(&failedSnap).Error)
	require.Equal(t, StatusFailed, failedSnap.Status)
	var left int64
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("template_id = ?", "snap-shared-failed").Count(&left).Error)
	require.Zero(t, left)
}

func TestEvictSnapshotStorageStateClearsOldIPAndRespectsReuse(t *testing.T) {
	resetSnapshotStorageCachesForTest(t)
	cacheSnapshotStorageState("node-1", "10.0.0.9", snapshotStorageState{
		NodeID: "node-1", NodeIP: "10.0.0.9", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	evictSnapshotStorageState("node-1", "")
	snapshotStorageCache.RLock()
	_, oldByID := snapshotStorageCache.byNode["node-1"]
	_, oldByIP := snapshotStorageCache.byNode["10.0.0.9"]
	snapshotStorageCache.RUnlock()
	require.False(t, oldByID)
	require.False(t, oldByIP)

	// A new node reusing the old IP must keep its cached state.
	cacheSnapshotStorageState("node-new", "10.0.0.9", snapshotStorageState{
		NodeID: "node-new", NodeIP: "10.0.0.9", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	evictSnapshotStorageState("node-1", "10.0.0.9")
	snapshotStorageCache.RLock()
	_, newByID := snapshotStorageCache.byNode["node-new"]
	_, newByIP := snapshotStorageCache.byNode["10.0.0.9"]
	snapshotStorageCache.RUnlock()
	require.True(t, newByID)
	require.True(t, newByIP)
	_, ok := localcache.GetSnapshotStorageState("node-new", "10.0.0.9")
	require.True(t, ok)
}

func TestCleanupDeletedNodeReanchorOverwritesFailedAnchorRow(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	variantID, _, ok := hostcompat.TemplateVariantID("tpl-shared", "cpu-a", "6.6")
	require.True(t, ok)
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-shared", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
		Status: ReplicaStatusReady, TemplateVariantID: variantID,
		GuestImageVersion: "guest-1", AgentVersion: "agent-1", KernelVersion: "kernel-1", ShimVersion: "shim-1",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-shared", NodeID: "node-b", NodeIP: "10.0.0.2", InstanceType: "cubebox",
		Status: ReplicaStatusFailed, CleanupRequired: true, TemplateVariantID: variantID,
		GuestImageVersion: "guest-stale", ErrorMessage: "previous failure",
	}).Error)
	localcache.SetNodeForTest(&node.Node{
		InsID: "node-b", IP: "10.0.0.2", Healthy: true, InstanceType: "cubebox",
		HostFacts: &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "6.6"},
	})
	t.Cleanup(func() { invalidateTemplateCaches("tpl-shared") })

	res, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, 1, res.TemplatesRefreshed)

	var def models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").First(&def).Error)
	require.Equal(t, StatusReady, def.Status)
	var rows []models.TemplateReplica
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, "node-b", rows[0].NodeID)
	require.Equal(t, ReplicaStatusReady, rows[0].Status)
	require.False(t, rows[0].CleanupRequired)
	require.Equal(t, variantID, rows[0].TemplateVariantID)
	require.Equal(t, "guest-1", rows[0].GuestImageVersion)
	require.Equal(t, "shim-1", rows[0].ShimVersion)
	require.NoError(t, EnsureReadyReplica(ctx, "tpl-shared"))
	resolved, err := resolveReadyJFSTemplateVariant(ctx, "tpl-shared", "")
	require.NoError(t, err)
	require.Equal(t, variantID, resolved)
}

func TestCleanupDeletedNodeReanchorOverwritesSoftDeletedAnchorRow(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	variantID, _, ok := hostcompat.TemplateVariantID("tpl-shared", "cpu-a", "6.6")
	require.True(t, ok)
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-shared", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
		Status: ReplicaStatusReady, TemplateVariantID: variantID, GuestImageVersion: "guest-1",
	}).Error)
	soft := models.TemplateReplica{
		TemplateID: "tpl-shared", NodeID: "node-b", NodeIP: "10.0.0.2", InstanceType: "cubebox",
		Status: ReplicaStatusReady, TemplateVariantID: variantID,
	}
	require.NoError(t, db.Create(&soft).Error)
	require.NoError(t, db.Model(&models.TemplateReplica{}).Where("id = ?", soft.ID).Update("deleted_at", time.Now()).Error)
	localcache.SetNodeForTest(&node.Node{
		InsID: "node-b", IP: "10.0.0.2", Healthy: true, InstanceType: "cubebox",
		HostFacts: &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "6.6"},
	})
	t.Cleanup(func() { invalidateTemplateCaches("tpl-shared") })

	_, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	var rows []models.TemplateReplica
	require.NoError(t, db.Where("template_id = ?", "tpl-shared").Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, "node-b", rows[0].NodeID)
	require.Equal(t, "guest-1", rows[0].GuestImageVersion)
	require.Equal(t, variantID, rows[0].TemplateVariantID)
	require.NoError(t, EnsureReadyReplica(ctx, "tpl-shared"))
}

func TestCleanupDeletedNodeInvalidatesFailedSnapshotCaches(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.SnapshotRecord{
		SnapshotID: "snap-fail", OriginNodeID: "node-a", OriginNodeIP: "10.0.0.1",
		Backend: constants.SnapshotBackendXFS, Status: StatusReady,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "snap-fail", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady,
	}).Error)

	templateInfoCache.Set("snap-fail", &TemplateInfo{TemplateID: "snap-fail"}, time.Minute)
	templateKindCache.Set("snap-fail", TemplateKindSnapshot, time.Minute)
	templateDefinitionCache.Set("snap-fail", struct{}{}, time.Minute)
	templateListCache.Set(templateListCacheKey, []TemplateInfo{{TemplateID: "snap-fail"}}, time.Minute)
	t.Cleanup(func() { invalidateTemplateCaches("snap-fail") })

	_, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	if _, ok := templateInfoCache.Get("snap-fail"); ok {
		t.Fatal("templateInfoCache entry for failed snapshot must be invalidated")
	}
	if _, ok := templateKindCache.Get("snap-fail"); ok {
		t.Fatal("templateKindCache entry for failed snapshot must be invalidated")
	}
	if _, ok := templateDefinitionCache.Get("snap-fail"); ok {
		t.Fatal("templateDefinitionCache entry for failed snapshot must be invalidated")
	}
	if _, ok := templateListCache.Get(templateListCacheKey); ok {
		t.Fatal("templateListCache entry must be invalidated")
	}
}

func TestCleanupDeletedNodeConvergesTemplateBeforePlacementFailure(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-retry", Status: StatusReady, InstanceType: "cubebox",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-retry", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady,
	}).Error)
	require.NoError(t, db.Create(&models.ArtifactNodePlacement{
		ArtifactID: "art-1", NodeID: "node-a", NodeIP: "10.0.0.1",
	}).Error)
	t.Cleanup(func() { invalidateTemplateCaches("tpl-retry") })

	var inject atomic.Bool
	inject.Store(true)
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:fail_placement", func(tx *gorm.DB) {
		if inject.Load() && tx.Statement.Table == constants.ArtifactNodePlacementTableName {
			tx.AddError(errors.New("injected placement failure"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Delete().Remove("test:fail_placement") })

	_, err := CleanupDeletedNode(ctx, "node-a")
	require.Error(t, err)
	require.Contains(t, err.Error(), "injected placement failure")

	var def models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-retry").First(&def).Error)
	require.Equal(t, StatusFailed, def.Status, "template status must converge in the replica transaction")
	var replicaCount int64
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("template_id = ?", "tpl-retry").Count(&replicaCount).Error)
	require.Zero(t, replicaCount)

	inject.Store(false)
	_, err = CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	var placementCount int64
	require.NoError(t, db.Table(constants.ArtifactNodePlacementTableName).Where("node_id = ?", "node-a").Count(&placementCount).Error)
	require.Zero(t, placementCount)
}

func TestCleanupDeletedNodeRollsBackReplicaDeleteOnStatusFailure(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-rollback", Status: StatusReady, InstanceType: "cubebox",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-rollback", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady,
	}).Error)
	t.Cleanup(func() { invalidateTemplateCaches("tpl-rollback") })

	var inject atomic.Bool
	inject.Store(true)
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail_template_status", func(tx *gorm.DB) {
		if inject.Load() && tx.Statement.Table == constants.TemplateDefinitionTableName {
			tx.AddError(errors.New("injected status failure"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:fail_template_status") })

	res, err := CleanupDeletedNode(ctx, "node-a")
	require.Error(t, err)
	require.Contains(t, err.Error(), "injected status failure")
	require.Zero(t, res.ReplicasDeleted, "rolled-back delete must not be counted")

	var replicaCount int64
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("node_id = ?", "node-a").Count(&replicaCount).Error)
	require.Equal(t, int64(1), replicaCount, "replica delete must roll back with the failed status update")

	inject.Store(false)
	_, err = CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("node_id = ?", "node-a").Count(&replicaCount).Error)
	require.Zero(t, replicaCount)
	var def models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-rollback").First(&def).Error)
	require.Equal(t, StatusFailed, def.Status)
}

func TestCleanupDeletedNodeRemovesSnapshotReplicaForTombstonedSnapshot(t *testing.T) {
	for _, status := range []string{StatusDeleted, StatusDeleting, StatusFailed} {
		t.Run(status, func(t *testing.T) {
			db := newNodeCleanupTestDB(t)
			ctx := context.Background()
			require.NoError(t, db.Create(&models.SnapshotRecord{
				SnapshotID: "snap-tomb", OriginNodeID: "node-a", Backend: constants.SnapshotBackendCubestor,
				RemoteStatus: constants.RemoteStatusReady, Status: status,
			}).Error)
			require.NoError(t, db.Create(&models.TemplateReplica{
				TemplateID: "snap-tomb", NodeID: "node-a", Status: ReplicaStatusReady,
			}).Error)

			_, err := CleanupDeletedNode(ctx, "node-a")
			require.NoError(t, err)
			var left int64
			require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("template_id = ?", "snap-tomb").Count(&left).Error)
			require.Zero(t, left)
		})
	}
}

func TestCleanupDeletedNodeFailsSharedTemplateWithNoReplicas(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID: "tpl-shared-zero", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor,
	}).Error)
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl-shared-zero", NodeID: "node-a", NodeIP: "10.0.0.1",
		Status: ReplicaStatusFailed, CleanupRequired: true,
	}).Error)
	t.Cleanup(func() { invalidateTemplateCaches("tpl-shared-zero") })

	_, err := CleanupDeletedNode(ctx, "node-a")
	require.NoError(t, err)
	var def models.TemplateDefinition
	require.NoError(t, db.Where("template_id = ?", "tpl-shared-zero").First(&def).Error)
	require.Equal(t, StatusFailed, def.Status)
}

func TestCleanupDeletedNodeConvergesSharedSnapshotRemoteStatus(t *testing.T) {
	for _, tc := range []struct {
		backend, remoteStatus string
	}{
		{constants.SnapshotBackendJFS, constants.RemoteStatusInProgress},
		{constants.SnapshotBackendCubestor, constants.RemoteStatusPending},
	} {
		t.Run(tc.backend+"-"+tc.remoteStatus, func(t *testing.T) {
			db := newNodeCleanupTestDB(t)
			ctx := context.Background()
			require.NoError(t, db.Create(&models.SnapshotRecord{
				SnapshotID: "snap-shared", OriginNodeID: "node-a", Backend: tc.backend,
				RemoteStatus: tc.remoteStatus, Status: StatusReady,
			}).Error)
			t.Cleanup(func() { invalidateTemplateCaches("snap-shared") })

			_, err := CleanupDeletedNode(ctx, "node-a")
			require.NoError(t, err)
			rec, err := getSnapshotRecord(ctx, "snap-shared")
			require.NoError(t, err)
			require.Equal(t, StatusFailed, rec.Status)
			require.Equal(t, constants.RemoteStatusFailed, rec.RemoteStatus)
			require.NoError(t, ensureSnapshotRemoteSettled(rec, rec.SnapshotID))
		})
	}
}

func TestCacheSnapshotStorageStateDropsOldIPAndSkipsRemovedNode(t *testing.T) {
	resetSnapshotStorageCachesForTest(t)
	localcache.SetNodeForTest(&node.Node{InsID: "node-x", IP: "10.0.0.1", Healthy: true})

	cacheSnapshotStorageState("node-x", "10.0.0.1", snapshotStorageState{
		NodeID: "node-x", NodeIP: "10.0.0.1", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	cacheSnapshotStorageState("node-x", "10.0.0.2", snapshotStorageState{
		NodeID: "node-x", NodeIP: "10.0.0.2", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	snapshotStorageCache.RLock()
	_, oldIPKey := snapshotStorageCache.byNode["10.0.0.1"]
	_, newIPKey := snapshotStorageCache.byNode["10.0.0.2"]
	snapshotStorageCache.RUnlock()
	require.False(t, oldIPKey)
	require.True(t, newIPKey)
	if _, ok := localcache.GetSnapshotStorageState("", "10.0.0.1"); ok {
		t.Fatal("localcache must drop stale IP alias")
	}

	// node-gone is not in the ready localcache view: in-flight refresh must not resurrect it.
	cacheSnapshotStorageState("node-gone", "10.0.0.9", snapshotStorageState{
		NodeID: "node-gone", NodeIP: "10.0.0.9", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	snapshotStorageCache.RLock()
	_, goneByID := snapshotStorageCache.byNode["node-gone"]
	_, goneByIP := snapshotStorageCache.byNode["10.0.0.9"]
	snapshotStorageCache.RUnlock()
	require.False(t, goneByID)
	require.False(t, goneByIP)
	if _, ok := localcache.GetSnapshotStorageState("node-gone", "10.0.0.9"); ok {
		t.Fatal("removed node must not be cached by snapshot storage refresh")
	}
}

func TestCountUploadingSnapshotsByNode(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	rows := []models.SnapshotRecord{
		{SnapshotID: "jfs-pending", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusPending},
		{SnapshotID: "cubestor-progress", OriginNodeID: "node-a", Backend: constants.SnapshotBackendCubestor, Status: StatusCreating, RemoteStatus: constants.RemoteStatusInProgress},
		{SnapshotID: "ready", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusReady},
		{SnapshotID: "failed", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusFailed, RemoteStatus: constants.RemoteStatusPending},
		{SnapshotID: "xfs", OriginNodeID: "node-a", Backend: constants.SnapshotBackendXFS, Status: StatusReady, RemoteStatus: ""},
		{SnapshotID: "other-node", OriginNodeID: "node-b", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusPending},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}
	deleted := models.SnapshotRecord{SnapshotID: "deleted", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusPending}
	require.NoError(t, db.Create(&deleted).Error)
	require.NoError(t, db.Delete(&deleted).Error)

	count, err := CountUploadingSnapshotsByNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
}
