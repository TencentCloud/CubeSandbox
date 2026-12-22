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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
)

func newNodeCleanupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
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
		require.NoError(t, db.Create(&rep).Error)
	}
	for _, p := range []models.ArtifactNodePlacement{
		{ArtifactID: "art-1", NodeID: "node-a", NodeIP: "10.0.0.1", DeferredAt: 123},
		{ArtifactID: "art-1", NodeID: "node-b", NodeIP: "10.0.0.2"},
	} {
		require.NoError(t, db.Create(&p).Error)
	}
	for _, job := range []models.TemplateImageJob{
		{JobID: "job-pending", NodeID: "node-a", Status: JobStatusPending},
		{JobID: "job-running", NodeID: "node-a", Status: JobStatusRunning},
		{JobID: "job-ready", NodeID: "node-a", Status: JobStatusReady},
		{JobID: "job-other", NodeID: "node-b", Status: JobStatusPending},
	} {
		require.NoError(t, db.Create(&job).Error)
	}
	for _, snap := range []models.SnapshotRecord{
		{SnapshotID: "snap-xfs-ready", OriginNodeID: "node-a", Backend: constants.SnapshotBackendXFS, Status: StatusReady},
		{SnapshotID: "snap-xfs-creating", OriginNodeID: "node-a", Backend: constants.SnapshotBackendXFS, Status: StatusCreating},
		{SnapshotID: "snap-jfs-not-ready", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady},
		{SnapshotID: "snap-other", OriginNodeID: "node-b", Backend: constants.SnapshotBackendXFS, Status: StatusReady},
	} {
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

func TestCleanupDeletedNodeSharedTemplate(t *testing.T) {
	variantID, _, ok := hostcompat.TemplateVariantID("tpl-shared", "cpu-a", "6.6")
	require.True(t, ok)

	cases := []struct {
		name           string
		backend        string
		nodeARep       models.TemplateReplica
		seedPeerNode   bool
		seedPeerRow    func(t *testing.T, db *gorm.DB)
		wantStatus     string
		wantRows       int
		wantNodeID     string
		wantPlacements int64
	}{
		{
			name:    "reanchor_to_compatible_peer",
			backend: constants.SnapshotBackendCubestor,
			nodeARep: models.TemplateReplica{
				TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
				Status: ReplicaStatusReady, TemplateVariantID: variantID,
				GuestImageVersion: "guest-1", AgentVersion: "agent-1", KernelVersion: "kernel-1", ShimVersion: "shim-1",
			},
			seedPeerNode: true, wantStatus: StatusReady, wantRows: 1, wantNodeID: "node-b", wantPlacements: 1,
		},
		{
			name:    "preserve_without_peer",
			backend: constants.SnapshotBackendJFS,
			nodeARep: models.TemplateReplica{
				TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
				Status: ReplicaStatusReady, TemplateVariantID: variantID, GuestImageVersion: "guest-1",
			},
			wantStatus: StatusReady, wantRows: 1, wantNodeID: "node-a",
		},
		{
			name:    "overwrite_failed_anchor_row",
			backend: constants.SnapshotBackendCubestor,
			nodeARep: models.TemplateReplica{
				TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
				Status: ReplicaStatusReady, TemplateVariantID: variantID,
				GuestImageVersion: "guest-1", AgentVersion: "agent-1", KernelVersion: "kernel-1", ShimVersion: "shim-1",
			},
			seedPeerNode: true,
			seedPeerRow: func(t *testing.T, db *gorm.DB) {
				require.NoError(t, db.Create(&models.TemplateReplica{
					TemplateID: "tpl-shared", NodeID: "node-b", NodeIP: "10.0.0.2", InstanceType: "cubebox",
					Status: ReplicaStatusFailed, CleanupRequired: true, TemplateVariantID: variantID,
					GuestImageVersion: "guest-stale", ErrorMessage: "previous failure",
				}).Error)
			},
			wantStatus: StatusReady, wantRows: 1, wantNodeID: "node-b",
		},
		{
			name:    "overwrite_soft_deleted_anchor_row",
			backend: constants.SnapshotBackendCubestor,
			nodeARep: models.TemplateReplica{
				TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
				Status: ReplicaStatusReady, TemplateVariantID: variantID, GuestImageVersion: "guest-1",
			},
			seedPeerNode: true,
			seedPeerRow: func(t *testing.T, db *gorm.DB) {
				soft := models.TemplateReplica{
					TemplateID: "tpl-shared", NodeID: "node-b", NodeIP: "10.0.0.2", InstanceType: "cubebox",
					Status: ReplicaStatusReady, TemplateVariantID: variantID,
				}
				require.NoError(t, db.Create(&soft).Error)
				require.NoError(t, db.Model(&models.TemplateReplica{}).Where("id = ?", soft.ID).Update("deleted_at", time.Now()).Error)
			},
			wantStatus: StatusReady, wantRows: 1, wantNodeID: "node-b",
		},
		{
			name:    "fail_with_only_failed_replica",
			backend: constants.SnapshotBackendCubestor,
			nodeARep: models.TemplateReplica{
				TemplateID: "tpl-shared", NodeID: "node-a", NodeIP: "10.0.0.1",
				Status: ReplicaStatusFailed, CleanupRequired: true,
			},
			wantStatus: StatusFailed, wantRows: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newNodeCleanupTestDB(t)
			ctx := context.Background()
			require.NoError(t, db.Create(&models.TemplateDefinition{
				TemplateID: "tpl-shared", Status: StatusReady, StorageBackend: tc.backend, InstanceType: "cubebox",
			}).Error)
			rep := tc.nodeARep
			require.NoError(t, db.Create(&rep).Error)
			if tc.wantPlacements > 0 {
				require.NoError(t, db.Create(&models.ArtifactNodePlacement{
					ArtifactID: "art-1", NodeID: "node-a", NodeIP: "10.0.0.1",
				}).Error)
			}
			if tc.seedPeerRow != nil {
				tc.seedPeerRow(t, db)
			}
			if tc.seedPeerNode {
				localcache.SetNodeForTest(&node.Node{
					InsID: "node-b", IP: "10.0.0.2", Healthy: true, InstanceType: "cubebox",
					HostFacts: &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "6.6"},
				})
			}
			t.Cleanup(func() { invalidateTemplateCaches("tpl-shared") })

			res, err := CleanupDeletedNode(ctx, "node-a")
			require.NoError(t, err)
			require.Equal(t, tc.wantPlacements, res.PlacementsDeleted)

			var def models.TemplateDefinition
			require.NoError(t, db.Where("template_id = ?", "tpl-shared").First(&def).Error)
			require.Equal(t, tc.wantStatus, def.Status)

			var rows []models.TemplateReplica
			require.NoError(t, db.Where("template_id = ?", "tpl-shared").Find(&rows).Error)
			require.Len(t, rows, tc.wantRows)
			if tc.wantRows == 1 {
				require.Equal(t, tc.wantNodeID, rows[0].NodeID)
				require.Equal(t, ReplicaStatusReady, rows[0].Status)
				require.False(t, rows[0].CleanupRequired)
				require.Equal(t, variantID, rows[0].TemplateVariantID)
				require.Equal(t, "guest-1", rows[0].GuestImageVersion)
				require.NoError(t, EnsureReadyReplica(ctx, "tpl-shared"))
				resolved, err := resolveReadyJFSTemplateVariant(ctx, "tpl-shared", nil)
				require.NoError(t, err)
				require.Equal(t, variantID, resolved)
				if rep.ShimVersion != "" {
					versions, found, err := resolveReadyTemplateReplicaComponents(ctx, "tpl-shared", tc.wantNodeID, "", false)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, "shim-1", versions.Shim)
				}
			}
		})
	}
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

func TestCleanupDeletedNodeSnapshots(t *testing.T) {
	cases := []struct {
		name              string
		backend           string
		status            string
		remoteStatus      string
		seedCaches        bool
		wantStatus        string
		wantRemoteStatus  string
		wantReplicas      int64
		checkRemoteSettle bool
	}{
		{
			name: "preserve_ready_cross_node_shared", backend: constants.SnapshotBackendCubestor,
			status: StatusReady, remoteStatus: constants.RemoteStatusReady,
			wantStatus: StatusReady, wantRemoteStatus: constants.RemoteStatusReady, wantReplicas: 1,
		},
		{
			name: "fail_shared_remote_failed", backend: constants.SnapshotBackendCubestor,
			status: StatusReady, remoteStatus: constants.RemoteStatusFailed,
			wantStatus: StatusFailed, wantRemoteStatus: constants.RemoteStatusFailed, wantReplicas: 0,
		},
		{
			name: "converge_jfs_inprogress", backend: constants.SnapshotBackendJFS,
			status: StatusReady, remoteStatus: constants.RemoteStatusInProgress,
			wantStatus: StatusFailed, wantRemoteStatus: constants.RemoteStatusFailed, wantReplicas: 0,
			checkRemoteSettle: true,
		},
		{
			name: "converge_cubestor_pending", backend: constants.SnapshotBackendCubestor,
			status: StatusReady, remoteStatus: constants.RemoteStatusPending,
			wantStatus: StatusFailed, wantRemoteStatus: constants.RemoteStatusFailed, wantReplicas: 0,
			checkRemoteSettle: true,
		},
		{
			name: "fail_xfs_and_invalidate_caches", backend: constants.SnapshotBackendXFS,
			status: StatusReady, seedCaches: true,
			wantStatus: StatusFailed, wantReplicas: 0,
		},
		{
			name: "remove_replica_for_deleted_tombstone", backend: constants.SnapshotBackendCubestor,
			status: StatusDeleted, remoteStatus: constants.RemoteStatusReady,
			wantStatus: StatusDeleted, wantRemoteStatus: constants.RemoteStatusReady, wantReplicas: 0,
		},
		{
			name: "remove_replica_for_deleting_tombstone", backend: constants.SnapshotBackendCubestor,
			status: StatusDeleting, remoteStatus: constants.RemoteStatusReady,
			wantStatus: StatusDeleting, wantRemoteStatus: constants.RemoteStatusReady, wantReplicas: 0,
		},
		{
			name: "remove_replica_for_failed_snapshot", backend: constants.SnapshotBackendCubestor,
			status: StatusFailed, remoteStatus: constants.RemoteStatusReady,
			wantStatus: StatusFailed, wantRemoteStatus: constants.RemoteStatusReady, wantReplicas: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newNodeCleanupTestDB(t)
			ctx := context.Background()
			require.NoError(t, db.Create(&models.SnapshotRecord{
				SnapshotID: "snap-1", OriginNodeID: "node-a", OriginNodeIP: "10.0.0.1",
				Backend: tc.backend, RemoteStatus: tc.remoteStatus, Status: tc.status,
			}).Error)
			require.NoError(t, db.Create(&models.TemplateReplica{
				TemplateID: "snap-1", NodeID: "node-a", NodeIP: "10.0.0.1",
				Status: ReplicaStatusReady, GuestImageVersion: "guest-1",
			}).Error)
			if tc.seedCaches {
				templateInfoCache.Set("snap-1", &TemplateInfo{TemplateID: "snap-1"}, time.Minute)
				templateKindCache.Set("snap-1", TemplateKindSnapshot, time.Minute)
				templateDefinitionCache.Set("snap-1", struct{}{}, time.Minute)
				templateListCache.Set(templateListCacheKey, []TemplateInfo{{TemplateID: "snap-1"}}, time.Minute)
			}
			t.Cleanup(func() { invalidateTemplateCaches("snap-1") })

			_, err := CleanupDeletedNode(ctx, "node-a")
			require.NoError(t, err)

			rec, err := getSnapshotRecord(ctx, "snap-1")
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, rec.Status)
			require.Equal(t, tc.wantRemoteStatus, rec.RemoteStatus)
			if tc.checkRemoteSettle {
				require.NoError(t, ensureSnapshotRemoteSettled(rec, rec.SnapshotID))
			}

			var left int64
			require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("template_id = ?", "snap-1").Count(&left).Error)
			require.Equal(t, tc.wantReplicas, left)
			if tc.seedCaches {
				_, hasInfo := templateInfoCache.Get("snap-1")
				_, hasKind := templateKindCache.Get("snap-1")
				_, hasDef := templateDefinitionCache.Get("snap-1")
				_, hasList := templateListCache.Get(templateListCacheKey)
				require.False(t, hasInfo || hasKind || hasDef || hasList, "failed snapshot caches must be invalidated")
			}
		})
	}
}

func TestCleanupDeletedNodeAtomicReplicaRefreshAndRetry(t *testing.T) {
	t.Run("converges_template_before_placement_failure", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()
		require.NoError(t, db.Create(&models.TemplateDefinition{TemplateID: "tpl-retry", Status: StatusReady, InstanceType: "cubebox"}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{TemplateID: "tpl-retry", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady}).Error)
		require.NoError(t, db.Create(&models.ArtifactNodePlacement{ArtifactID: "art-1", NodeID: "node-a", NodeIP: "10.0.0.1"}).Error)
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
		require.ErrorContains(t, err, "injected placement failure")
		var def models.TemplateDefinition
		require.NoError(t, db.Where("template_id = ?", "tpl-retry").First(&def).Error)
		require.Equal(t, StatusFailed, def.Status)

		inject.Store(false)
		require.NoError(t, func() error { _, err := CleanupDeletedNode(ctx, "node-a"); return err }())
		var left int64
		require.NoError(t, db.Table(constants.ArtifactNodePlacementTableName).Where("node_id = ?", "node-a").Count(&left).Error)
		require.Zero(t, left)
	})

	t.Run("rolls_back_replica_delete_on_status_failure", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()
		require.NoError(t, db.Create(&models.TemplateDefinition{TemplateID: "tpl-rollback", Status: StatusReady, InstanceType: "cubebox"}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{TemplateID: "tpl-rollback", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady}).Error)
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
		require.ErrorContains(t, err, "injected status failure")
		require.Zero(t, res.ReplicasDeleted)
		var left int64
		require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("node_id = ?", "node-a").Count(&left).Error)
		require.Equal(t, int64(1), left)

		inject.Store(false)
		_, err = CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)
		require.NoError(t, db.Table(constants.TemplateReplicaTableName).Where("node_id = ?", "node-a").Count(&left).Error)
		require.Zero(t, left)
		var def models.TemplateDefinition
		require.NoError(t, db.Where("template_id = ?", "tpl-rollback").First(&def).Error)
		require.Equal(t, StatusFailed, def.Status)
	})
}

func TestSnapshotRuntimeRefsByNodeCountAndRelease(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()

	for _, ref := range []models.SnapshotRuntimeActive{
		{SnapshotID: "snap-1", SandboxID: "sb-1", BindingType: SnapshotRuntimeBindingMemoryBacking, NodeID: "node-a", NodeIP: "10.0.0.1", AttachedAt: time.Now()},
		{SnapshotID: "snap-2", SandboxID: "sb-2", BindingType: "create_pending", NodeID: "node-a", NodeIP: "10.0.0.1", AttachedAt: time.Now()},
		{SnapshotID: "snap-3", SandboxID: "sb-3", BindingType: SnapshotRuntimeBindingMemoryBacking, NodeID: "node-b", NodeIP: "10.0.0.2", AttachedAt: time.Now()},
	} {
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

	var bCount, history int64
	require.NoError(t, db.Table(constants.SnapshotRuntimeActiveTableName).Where("node_id = ?", "node-b").Count(&bCount).Error)
	require.Equal(t, int64(1), bCount)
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

func TestSnapshotStorageStateEvictionAndResurrectionGuard(t *testing.T) {
	resetSnapshotStorageCachesForTest(t)
	hasKey := func(k string) bool {
		snapshotStorageCache.RLock()
		defer snapshotStorageCache.RUnlock()
		_, ok := snapshotStorageCache.byNode[k]
		return ok
	}

	// Evict drops both ID and IP keys, while preserving a new node reusing the IP.
	cacheSnapshotStorageState("node-1", "10.0.0.9", snapshotStorageState{
		NodeID: "node-1", NodeIP: "10.0.0.9", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	evictSnapshotStorageState("node-1", "")
	require.False(t, hasKey("node-1") || hasKey("10.0.0.9"))

	cacheSnapshotStorageState("node-new", "10.0.0.9", snapshotStorageState{
		NodeID: "node-new", NodeIP: "10.0.0.9", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	evictSnapshotStorageState("node-1", "10.0.0.9")
	require.True(t, hasKey("node-new") && hasKey("10.0.0.9"))
	_, ok := localcache.GetSnapshotStorageState("node-new", "10.0.0.9")
	require.True(t, ok)

	// IP change drops the stale IP alias; a node absent from the ready view is not cached.
	localcache.SetNodeForTest(&node.Node{InsID: "node-x", IP: "10.0.0.1", Healthy: true})
	cacheSnapshotStorageState("node-x", "10.0.0.1", snapshotStorageState{
		NodeID: "node-x", NodeIP: "10.0.0.1", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	cacheSnapshotStorageState("node-x", "10.0.0.2", snapshotStorageState{
		NodeID: "node-x", NodeIP: "10.0.0.2", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	require.False(t, hasKey("10.0.0.1"))
	require.True(t, hasKey("10.0.0.2"))
	_, ok = localcache.GetSnapshotStorageState("", "10.0.0.1")
	require.False(t, ok)

	cacheSnapshotStorageState("node-gone", "10.0.0.8", snapshotStorageState{
		NodeID: "node-gone", NodeIP: "10.0.0.8", Mode: snapshotStorageModeHealthy, LastUpdatedAt: time.Now(),
	})
	require.False(t, hasKey("node-gone") || hasKey("10.0.0.8"))
	_, ok = localcache.GetSnapshotStorageState("node-gone", "10.0.0.8")
	require.False(t, ok)
}

func TestCountUploadingSnapshotsByNode(t *testing.T) {
	db := newNodeCleanupTestDB(t)
	ctx := context.Background()
	for _, row := range []models.SnapshotRecord{
		{SnapshotID: "jfs-pending", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusPending},
		{SnapshotID: "cubestor-progress", OriginNodeID: "node-a", Backend: constants.SnapshotBackendCubestor, Status: StatusCreating, RemoteStatus: constants.RemoteStatusInProgress},
		{SnapshotID: "ready", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusReady},
		{SnapshotID: "failed", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusFailed, RemoteStatus: constants.RemoteStatusPending},
		{SnapshotID: "xfs", OriginNodeID: "node-a", Backend: constants.SnapshotBackendXFS, Status: StatusReady},
		{SnapshotID: "other-node", OriginNodeID: "node-b", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusPending},
	} {
		require.NoError(t, db.Create(&row).Error)
	}
	deleted := models.SnapshotRecord{SnapshotID: "deleted", OriginNodeID: "node-a", Backend: constants.SnapshotBackendJFS, Status: StatusReady, RemoteStatus: constants.RemoteStatusPending}
	require.NoError(t, db.Create(&deleted).Error)
	require.NoError(t, db.Delete(&deleted).Error)

	count, err := CountUploadingSnapshotsByNode(ctx, "node-a")
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
}

func TestCleanupDeletedNodeSharedTemplateMachineTypeAnchor(t *testing.T) {
	ctx := context.Background()

	t.Run("reanchors frozen machine-type replica across kernels", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		builder := sharedNode("node-a", "6.6.1", "T")
		variantID, ok := jfsNodeVariantID("tpl-mt", builder)
		require.True(t, ok)
		factsJSON, mt := freezeReplicaOrigin(builder.HostFacts, "T")

		require.NoError(t, db.Create(&models.TemplateDefinition{
			TemplateID: "tpl-mt", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: "tpl-mt", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
			Status: ReplicaStatusReady, TemplateVariantID: variantID,
			OriginHostFactsJSON: factsJSON, OriginMachineType: mt,
		}).Error)

		peer := sharedNode("node-b", "6.6.2", "T")
		peer.IP = "10.0.0.2"
		localcache.SetNodeForTest(peer)
		wrongMT := sharedNode("node-c", "6.6.1", "U")
		wrongMT.IP = "10.0.0.3"
		localcache.SetNodeForTest(wrongMT)
		t.Cleanup(func() { invalidateTemplateCaches("tpl-mt") })

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-mt").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-b", rows[0].NodeID)
		require.Equal(t, factsJSON, rows[0].OriginHostFactsJSON)
		require.Equal(t, "T", rows[0].OriginMachineType)
	})

	t.Run("legacy replica does not reanchor onto labeled peer", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		variantID, _, ok := hostcompat.TemplateVariantID("tpl-legacy", "cpu-1", "6.6.1")
		require.True(t, ok)

		require.NoError(t, db.Create(&models.TemplateDefinition{
			TemplateID: "tpl-legacy", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: "tpl-legacy", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
			Status: ReplicaStatusReady, TemplateVariantID: variantID,
		}).Error)

		labeledPeer := sharedNode("node-b", "6.6.1", "T")
		labeledPeer.IP = "10.0.0.2"
		localcache.SetNodeForTest(labeledPeer)
		t.Cleanup(func() { invalidateTemplateCaches("tpl-legacy") })

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-legacy").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-a", rows[0].NodeID, "must not drift legacy replica into a labeled machine type")
	})

	t.Run("does not clobber distinct READY variant on anchor node", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		builder := sharedNode("node-a", "6.6.1", "T")
		variantA, ok := jfsNodeVariantID("tpl-keep", builder)
		require.True(t, ok)
		factsJSON, mt := freezeReplicaOrigin(builder.HostFacts, "T")

		require.NoError(t, db.Create(&models.TemplateDefinition{
			TemplateID: "tpl-keep", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: "tpl-keep", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
			Status: ReplicaStatusReady, TemplateVariantID: variantA,
			OriginHostFactsJSON: factsJSON, OriginMachineType: mt,
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: "tpl-keep", NodeID: "node-b", NodeIP: "10.0.0.2", InstanceType: "cubebox",
			Status: ReplicaStatusReady, TemplateVariantID: variantA + "-other",
			OriginHostFactsJSON: factsJSON, OriginMachineType: "U",
		}).Error)

		peer := sharedNode("node-b", "6.6.2", "T")
		peer.IP = "10.0.0.2"
		localcache.SetNodeForTest(peer)
		t.Cleanup(func() { invalidateTemplateCaches("tpl-keep") })

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-keep").Order("node_id asc").Find(&rows).Error)
		require.Len(t, rows, 2, "must preserve both distinct READY variants")
		require.Equal(t, variantA, rows[0].TemplateVariantID)
		require.Equal(t, variantA+"-other", rows[1].TemplateVariantID)
	})

	t.Run("does not clobber distinct CleanupRequired variant on anchor node", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		builder := sharedNode("node-a", "6.6.1", "T")
		variantA, ok := jfsNodeVariantID("tpl-uncleaned", builder)
		require.True(t, ok)
		factsJSON, mt := freezeReplicaOrigin(builder.HostFacts, "T")

		require.NoError(t, db.Create(&models.TemplateDefinition{
			TemplateID: "tpl-uncleaned", Status: StatusReady, StorageBackend: constants.SnapshotBackendCubestor, InstanceType: "cubebox",
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: "tpl-uncleaned", NodeID: "node-a", NodeIP: "10.0.0.1", InstanceType: "cubebox",
			Status: ReplicaStatusReady, TemplateVariantID: variantA,
			OriginHostFactsJSON: factsJSON, OriginMachineType: mt,
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID: "tpl-uncleaned", NodeID: "node-b", NodeIP: "10.0.0.2", InstanceType: "cubebox",
			Status: ReplicaStatusFailed, CleanupRequired: true, TemplateVariantID: variantA + "-orphan",
			OriginHostFactsJSON: factsJSON, OriginMachineType: "U",
		}).Error)

		peer := sharedNode("node-b", "6.6.2", "T")
		peer.IP = "10.0.0.2"
		localcache.SetNodeForTest(peer)
		t.Cleanup(func() { invalidateTemplateCaches("tpl-uncleaned") })

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-uncleaned").Order("node_id asc").Find(&rows).Error)
		require.Len(t, rows, 2, "must preserve distinct uncleaned variant locator")
		require.Equal(t, variantA, rows[0].TemplateVariantID)
		require.Equal(t, variantA+"-orphan", rows[1].TemplateVariantID)
	})
}

func TestCleanupDeletedNodeCommittedTemplateAnchor(t *testing.T) {
	origin := sharedNode("node-a", "6.6.1", "sa5")
	origin.IP = "10.0.0.1"
	origin.InstanceType = "cubebox"
	factsJSON, _ := freezeReplicaOrigin(origin.HostFacts, "sa5")

	seedCommitTemplate := func(t *testing.T, db *gorm.DB, templateID string) {
		t.Helper()
		require.NoError(t, db.Create(&models.TemplateDefinition{
			TemplateID:          templateID,
			Status:              StatusReady,
			StorageBackend:      constants.SnapshotBackendCubestor,
			InstanceType:        "cubebox",
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
		}).Error)
		require.NoError(t, db.Create(&models.TemplateReplica{
			TemplateID:          templateID,
			NodeID:              "node-a",
			NodeIP:              "10.0.0.1",
			InstanceType:        "cubebox",
			Status:              ReplicaStatusReady,
			OriginHostFactsJSON: factsJSON,
			OriginMachineType:   "sa5",
		}).Error)
	}

	t.Run("cross-kernel same machine type reanchors and preserves frozen metadata", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()
		seedCommitTemplate(t, db, "tpl-commit-clean")
		t.Cleanup(func() { invalidateTemplateCaches("tpl-commit-clean") })
		peer := sharedNode("node-b", "6.6.2", "sa5")
		peer.IP = "10.0.0.2"
		peer.InstanceType = "cubebox"
		localcache.SetNodeForTest(peer)
		wrongMT := sharedNode("node-c", "6.6.1", "sa6")
		wrongMT.IP = "10.0.0.3"
		wrongMT.InstanceType = "cubebox"
		localcache.SetNodeForTest(wrongMT)

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-commit-clean").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-b", rows[0].NodeID)
		require.Equal(t, "10.0.0.2", rows[0].NodeIP)
		require.Equal(t, factsJSON, rows[0].OriginHostFactsJSON)
		require.Equal(t, "sa5", rows[0].OriginMachineType)
		require.Equal(t, "", rows[0].TemplateVariantID)
	})

	t.Run("prefers same kernel among compatible peers", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()
		seedCommitTemplate(t, db, "tpl-commit-kernel")
		t.Cleanup(func() { invalidateTemplateCaches("tpl-commit-kernel") })
		crossKernel := sharedNode("node-b", "6.6.2", "sa5")
		crossKernel.IP = "10.0.0.2"
		crossKernel.InstanceType = "cubebox"
		localcache.SetNodeForTest(crossKernel)
		sameKernel := sharedNode("node-c", "6.6.1", "sa5")
		sameKernel.IP = "10.0.0.3"
		sameKernel.InstanceType = "cubebox"
		localcache.SetNodeForTest(sameKernel)

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-commit-kernel").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-c", rows[0].NodeID)
	})

	t.Run("only incompatible peers preserve row without reanchor", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()
		seedCommitTemplate(t, db, "tpl-commit-unanchored")
		t.Cleanup(func() { invalidateTemplateCaches("tpl-commit-unanchored") })
		badCPU := sharedNode("node-b", "6.6.2", "sa5")
		badCPU.IP = "10.0.0.2"
		badCPU.InstanceType = "cubebox"
		badCPU.HostFacts.CPUIDHash = "cpu-other"
		localcache.SetNodeForTest(badCPU)
		badMT := sharedNode("node-c", "6.6.1", "sa6")
		badMT.IP = "10.0.0.3"
		badMT.InstanceType = "cubebox"
		localcache.SetNodeForTest(badMT)

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-commit-unanchored").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-a", rows[0].NodeID)
		require.Equal(t, factsJSON, rows[0].OriginHostFactsJSON)
		require.Equal(t, "sa5", rows[0].OriginMachineType)
	})

	t.Run("corrupt frozen facts fail closed", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()
		seedCommitTemplate(t, db, "tpl-commit-corrupt")
		t.Cleanup(func() { invalidateTemplateCaches("tpl-commit-corrupt") })
		require.NoError(t, db.Model(&models.TemplateReplica{}).
			Where("template_id = ?", "tpl-commit-corrupt").
			Update("origin_host_facts_json", "{not-json").Error)
		peer := sharedNode("node-b", "6.6.2", "sa5")
		peer.IP = "10.0.0.2"
		peer.InstanceType = "cubebox"
		localcache.SetNodeForTest(peer)

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", "tpl-commit-corrupt").Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-a", rows[0].NodeID)
	})

	t.Run("commit freeze then node delete reanchor feeds shared scope", func(t *testing.T) {
		db := newNodeCleanupTestDB(t)
		ctx := context.Background()

		nodeA := sharedNode("node-a", "6.6.1", "sa5")
		nodeA.IP = "10.0.0.1"
		nodeA.InstanceType = "cubebox"
		nodeB := sharedNode("node-b", "6.6.2", "sa5")
		nodeB.IP = "10.0.0.2"
		nodeB.InstanceType = "cubebox"
		nodeC := sharedNode("node-c", "6.6.1", "sa5")
		nodeC.IP = "10.0.0.3"
		nodeC.InstanceType = "cubebox"
		nodeX := sharedNode("node-x", "6.6.2", "sa6")
		nodeX.IP = "10.0.0.9"
		nodeX.InstanceType = "cubebox"
		for _, n := range []*node.Node{nodeA, nodeB, nodeC, nodeX} {
			localcache.SetNodeForTest(n)
		}

		const templateID = "tpl-commit-e2e-2887"
		invalidateTemplateCaches(templateID)
		t.Cleanup(func() { invalidateTemplateCaches(templateID) })
		createReq, storedReq := newCommitFixtureRequests()
		createReq.Backend, storedReq.Backend = constants.SnapshotBackendCubestor, constants.SnapshotBackendCubestor
		createReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = templateID
		storedReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = templateID

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(originHostFactsJSON, func(context.Context, string) string { return factsJSON })
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.CommitSandbox, func(context.Context, string, *cubeboxv1.CommitSandboxRequest) (*cubeboxv1.CommitSandboxResponse, error) {
			return &cubeboxv1.CommitSandboxResponse{
				Ret:          &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
				SnapshotPath: "/data/cubelet/snap/" + templateID,
			}, nil
		})
		patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
			return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
		})

		runTemplateCommitJob(ctx, "job-commit-e2e", "sb-e2e", "node-a", "10.0.0.1", createReq, storedReq)

		var def models.TemplateDefinition
		require.NoError(t, db.Where("template_id = ?", templateID).First(&def).Error)
		require.Equal(t, StatusReady, def.Status)
		require.Equal(t, factsJSON, def.OriginHostFactsJSON)

		var rows []models.TemplateReplica
		require.NoError(t, db.Where("template_id = ?", templateID).Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-a", rows[0].NodeID)
		require.Equal(t, "", rows[0].TemplateVariantID)
		require.Equal(t, factsJSON, rows[0].OriginHostFactsJSON)
		require.Equal(t, "sa5", rows[0].OriginMachineType)

		_, err := CleanupDeletedNode(ctx, "node-a")
		require.NoError(t, err)
		rows = nil
		require.NoError(t, db.Where("template_id = ?", templateID).Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, "node-c", rows[0].NodeID)
		require.Equal(t, "sa5", rows[0].OriginMachineType)

		// Simulate origin node removed from the healthy view.
		localcache.ResetNodeCacheForTest()
		for _, n := range []*node.Node{nodeB, nodeC, nodeX} {
			localcache.SetNodeForTest(n)
		}
		scope, scoped, err := ResolveSharedCommittedTemplateScope(ctx, templateID, "cubebox", []string{"node-b", "node-x"})
		require.NoError(t, err)
		require.True(t, scoped)
		require.Equal(t, []string{"node-b"}, scope)
		_, _, err = ResolveSharedCommittedTemplateScope(ctx, templateID, "cubebox", []string{"node-x"})
		require.ErrorContains(t, err, "has no healthy host-compatible nodes")
	})
}
