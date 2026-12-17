// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	protoerrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func newCleanupTestStores(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := newOwnershipStores(t)
	require.NoError(t, db.AutoMigrate(&models.PauseSnapshotRecord{}, &models.VolumeRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	return db
}

func stubNodeLifecycleHooks(t *testing.T) {
	t.Helper()
	origCount := countSnapshotRuntimeRefsByNodeFn
	origUploading := countUploadingSnapshotsByNodeFn
	origList := listNodeSandboxesFn
	origMetrics := getStorageMetricsFn
	origRelease := releaseSnapshotRuntimeRefsFn
	origCleanup := cleanupDeletedNodeFn
	t.Cleanup(func() {
		countSnapshotRuntimeRefsByNodeFn = origCount
		countUploadingSnapshotsByNodeFn = origUploading
		listNodeSandboxesFn = origList
		getStorageMetricsFn = origMetrics
		releaseSnapshotRuntimeRefsFn = origRelease
		cleanupDeletedNodeFn = origCleanup
	})
	countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	listNodeSandboxesFn = func(context.Context, *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes {
		return &sandboxtypes.ListCubeSandboxRes{Ret: &sandboxtypes.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
	}
	getStorageMetricsFn = func(context.Context, string, *cubebox.GetStorageMetricsRequest) (*cubebox.GetStorageMetricsResponse, error) {
		return &cubebox.GetStorageMetricsResponse{Ret: &protoerrorcode.Ret{RetCode: protoerrorcode.ErrorCode_Success}}, nil
	}
	releaseSnapshotRuntimeRefsFn = func(context.Context, string, string) (int, error) { return 0, nil }
	cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
		return &templatecenter.NodeCleanupResult{NodeID: nodeID}, nil
	}
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder, out any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
}

func callNodeDeleteCheck(t *testing.T, nodeID, checkLive string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/internal/v1/nodes/"+nodeID+"/delete-check?check_live="+checkLive, nil)
	c.Params = gin.Params{{Key: "node_id", Value: nodeID}}
	handleNodeDeleteCheck(c)
	return w
}

func callNodeCleanup(t *testing.T, nodeID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if reader != nil {
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/"+nodeID+"/cleanup", reader)
		c.Request.Header.Set("Content-Type", "application/json")
	} else {
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/"+nodeID+"/cleanup", nil)
	}
	c.Params = gin.Params{{Key: "node_id", Value: nodeID}}
	handleNodeCleanup(c)
	return w
}

func TestHandleNodeDeleteCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("control_plane_and_live_pause_dedup", func(t *testing.T) {
		newCleanupTestStores(t)
		stubNodeLifecycleHooks(t)
		require.NoError(t, sandboxspec.Put(ctx, "sb-spec", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
			sandboxspec.PutOptions{HostID: "node-d", HostIP: "10.0.0.1"}))
		pauseID, err := pausesnap.Begin(ctx, "sb-paused", "node-d", "10.0.0.1", "cubebox", "")
		require.NoError(t, err)
		countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 1, nil }

		w := callNodeDeleteCheck(t, "node-d", "false")
		require.Equal(t, http.StatusOK, w.Code)
		var got nodeDeleteCheckResult
		decodeJSON(t, w, &got)
		require.Equal(t, nodeDeleteCheckResult{
			NodeID: "node-d", CanDelete: false, SandboxSpecs: 1, PauseSnapshots: 1, SnapshotRuntimeRefs: 1,
		}, got)

		// Live check skips recorded paused rows and counts unrecorded local paused rows.
		require.NoError(t, sandboxspec.Delete(ctx, "sb-spec"))
		require.NoError(t, pausesnap.Delete(ctx, pauseID))
		_, err = pausesnap.Begin(ctx, "sb-2", "node-d", "10.0.0.1", "cubebox", "")
		require.NoError(t, err)
		countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
		skipPause := false
		listNodeSandboxesFn = func(_ context.Context, req *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes {
			skipPause = req.SkipPauseBindings
			return &sandboxtypes.ListCubeSandboxRes{
				Ret: &sandboxtypes.Ret{RetCode: int(errorcode.ErrorCode_Success)},
				Data: []*sandboxtypes.SandboxBriefData{
					{SandboxID: "sb-1", Status: int32(cubebox.ContainerState_CONTAINER_RUNNING)},
					{SandboxID: "sb-2", Status: int32(cubebox.ContainerState_CONTAINER_PAUSED)},
					{SandboxID: "sb-local-paused", Status: int32(cubebox.ContainerState_CONTAINER_PAUSED)},
				},
			}
		}
		w = callNodeDeleteCheck(t, "node-d", "true")
		require.Equal(t, http.StatusOK, w.Code)
		decodeJSON(t, w, &got)
		require.True(t, skipPause)
		require.False(t, got.CanDelete)
		require.Equal(t, 2, got.LiveSandboxes, "running + unrecorded local paused counted; recorded paused excluded")
		require.Equal(t, 1, got.PauseSnapshots)
	})

	t.Run("uploading_snapshots_and_jfs_staging_blocks", func(t *testing.T) {
		newCleanupTestStores(t)
		stubNodeLifecycleHooks(t)
		localcache.SetNodeForTest(&node.Node{InsID: "node-d", IP: "10.0.0.7", Healthy: true})
		countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 1, nil }
		metricsCalled := false
		getStorageMetricsFn = func(_ context.Context, addr string, req *cubebox.GetStorageMetricsRequest) (*cubebox.GetStorageMetricsResponse, error) {
			metricsCalled = true
			require.NotEmpty(t, addr)
			require.NotNil(t, req)
			return &cubebox.GetStorageMetricsResponse{
				Ret:     &protoerrorcode.Ret{RetCode: protoerrorcode.ErrorCode_Success},
				Metrics: map[string]uint64{"jfs_staging_blocks": 3},
			}, nil
		}

		w := callNodeDeleteCheck(t, "node-d", "true")
		require.Equal(t, http.StatusOK, w.Code)
		var got nodeDeleteCheckResult
		decodeJSON(t, w, &got)
		require.True(t, metricsCalled)
		require.Equal(t, int64(1), got.UploadingSnapshots)
		require.Equal(t, uint64(3), got.JFSStagingBlocks)
		require.False(t, got.CanDelete)

		countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
		w = callNodeDeleteCheck(t, "node-d", "true")
		require.Equal(t, http.StatusOK, w.Code)
		decodeJSON(t, w, &got)
		require.Zero(t, got.UploadingSnapshots)
		require.Equal(t, uint64(3), got.JFSStagingBlocks)
		require.False(t, got.CanDelete, "jfs staging blocks alone must block deletion")
	})

	t.Run("unreachable_cubelet_skips_live_and_db_error_fails_closed", func(t *testing.T) {
		newCleanupTestStores(t)
		stubNodeLifecycleHooks(t)
		listNodeSandboxesFn = func(context.Context, *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes {
			return &sandboxtypes.ListCubeSandboxRes{
				Ret: &sandboxtypes.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: "cubelet unreachable"},
			}
		}
		metricsCalled := false
		getStorageMetricsFn = func(context.Context, string, *cubebox.GetStorageMetricsRequest) (*cubebox.GetStorageMetricsResponse, error) {
			metricsCalled = true
			return &cubebox.GetStorageMetricsResponse{Ret: &protoerrorcode.Ret{RetCode: protoerrorcode.ErrorCode_Success}}, nil
		}

		w := callNodeDeleteCheck(t, "node-d", "true")
		require.Equal(t, http.StatusOK, w.Code)
		var got nodeDeleteCheckResult
		decodeJSON(t, w, &got)
		require.True(t, got.LiveCheckSkipped)
		require.True(t, got.CanDelete)
		require.False(t, metricsCalled)

		countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 1, nil }
		w = callNodeDeleteCheck(t, "node-d", "true")
		require.Equal(t, http.StatusOK, w.Code)
		decodeJSON(t, w, &got)
		require.True(t, got.LiveCheckSkipped)
		require.False(t, got.CanDelete)
		require.Equal(t, int64(1), got.UploadingSnapshots)

		countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, errors.New("db down") }
		w = callNodeDeleteCheck(t, "node-d", "false")
		require.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

func TestHandleNodeCleanup_ForceLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("destroys_sandboxes_releases_volumes_and_non_force_skips", func(t *testing.T) {
		db := newCleanupTestStores(t)
		stubNodeLifecycleHooks(t)
		require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-a", Name: "vol-a", RefCount: 1}).Error)
		require.NoError(t, sandboxspec.Put(ctx, "sb-1", &sandboxtypes.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Volumes:      []*sandboxtypes.Volume{{Name: "vol-a"}},
		}, sandboxspec.PutOptions{HostID: "node-x", HostIP: "10.0.0.9"}))

		releaseCalls := 0
		releaseSnapshotRuntimeRefsFn = func(_ context.Context, nodeID, reason string) (int, error) {
			releaseCalls++
			require.Equal(t, "node-x", nodeID)
			require.Equal(t, "node force-deleted", reason)
			return 1, nil
		}
		cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
			return &templatecenter.NodeCleanupResult{NodeID: nodeID, ReplicasDeleted: 3, TemplatesRefreshed: 1}, nil
		}
		p := gomonkey.NewPatches()
		defer p.Reset()
		p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
		p.ApplyFunc(task.DestroyNodeLostNow, func(ctx context.Context, sandboxID, _, _, _, _ string) error {
			return sandboxspec.Delete(ctx, sandboxID)
		})

		w := callNodeCleanup(t, "node-x", map[string]any{"host_ip": "10.0.0.9", "force": true})
		require.Equal(t, http.StatusOK, w.Code)
		var got templatecenter.NodeCleanupResult
		decodeJSON(t, w, &got)
		require.Equal(t, 1, got.ForceSandboxesDestroyed)
		require.Equal(t, int64(3), got.ReplicasDeleted)
		require.Equal(t, 1, releaseCalls)

		left, err := sandboxspec.ListByHost(ctx, "node-x")
		require.NoError(t, err)
		require.Empty(t, left)
		var vol models.VolumeRecord
		require.NoError(t, db.Where("volume_id = ?", "vol-a").First(&vol).Error)
		require.Zero(t, vol.RefCount)

		releaseCalls = 0
		w = callNodeCleanup(t, "node-x", map[string]any{"host_ip": "10.0.0.9", "force": false})
		require.Equal(t, http.StatusOK, w.Code)
		require.Zero(t, releaseCalls)
	})

	t.Run("deletes_orphan_pauses_and_preserves_cross_node_resuming", func(t *testing.T) {
		db := newCleanupTestStores(t)
		stubNodeLifecycleHooks(t)
		localcache.SetNodeForTest(&node.Node{InsID: "node-live", IP: "10.0.0.2", Healthy: true})
		require.NoError(t, db.Create(&models.PauseSnapshotRecord{
			SnapshotID: "snap-resuming", SandboxID: "sb-resuming",
			NodeID: "node-x", NodeIP: "10.0.0.9", InstanceType: "cubebox",
			Status:    pausesnap.StatusResuming,
			LastError: `{"resume_node_id":"node-live","resume_node_ip":"10.0.0.2","resume_request_id":"req-1"}`,
		}).Error)
		_, err := pausesnap.Begin(ctx, "sb-orphan", "node-x", "10.0.0.9", "cubebox", "")
		require.NoError(t, err)

		w := callNodeCleanup(t, "node-x", map[string]any{"host_ip": "10.0.0.9", "force": true})
		require.Equal(t, http.StatusOK, w.Code)
		var got templatecenter.NodeCleanupResult
		decodeJSON(t, w, &got)
		require.Equal(t, 1, got.ForcePauseBindingsDeleted)

		pauses, err := pausesnap.List(ctx, pausesnap.ListOptions{HostID: "node-x"})
		require.NoError(t, err)
		require.Len(t, pauses, 1)
		require.Equal(t, "sb-resuming", pauses[0].SandboxID)
	})

	t.Run("partial_destroy_failure_fails_closed", func(t *testing.T) {
		newCleanupTestStores(t)
		stubNodeLifecycleHooks(t)
		for _, id := range []string{"sb-good", "sb-bad"} {
			require.NoError(t, sandboxspec.Put(ctx, id, &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
				sandboxspec.PutOptions{HostID: "node-x", HostIP: "10.0.0.9"}))
		}
		releaseCalls := 0
		releaseSnapshotRuntimeRefsFn = func(context.Context, string, string) (int, error) {
			releaseCalls++
			return 0, nil
		}
		cleanupCalled := false
		cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
			cleanupCalled = true
			return &templatecenter.NodeCleanupResult{NodeID: nodeID}, nil
		}
		p := gomonkey.NewPatches()
		defer p.Reset()
		p.ApplyFunc(task.DestroyNodeLostNow, func(ctx context.Context, sandboxID, _, _, _, _ string) error {
			if sandboxID == "sb-bad" {
				return errors.New("destroy failed")
			}
			return sandboxspec.Delete(ctx, sandboxID)
		})

		w := callNodeCleanup(t, "node-x", map[string]any{"host_ip": "10.0.0.9", "force": true})
		require.Equal(t, http.StatusInternalServerError, w.Code)
		var body struct {
			FailedSandboxes []string `json:"failed_sandboxes"`
		}
		decodeJSON(t, w, &body)
		require.Equal(t, []string{"sb-bad"}, body.FailedSandboxes)
		require.Zero(t, releaseCalls)
		require.False(t, cleanupCalled)
	})
}

func TestHandleNodeCleanup_RefusesActiveSchedulableNode(t *testing.T) {
	newCleanupTestStores(t)
	stubNodeLifecycleHooks(t)
	localcache.SetNodeForTest(&node.Node{InsID: "node-active", IP: "10.0.0.1", Healthy: true})

	called := false
	cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
		called = true
		return &templatecenter.NodeCleanupResult{NodeID: nodeID}, nil
	}

	w := callNodeCleanup(t, "node-active", nil)
	require.Equal(t, http.StatusConflict, w.Code)
	require.False(t, called)
	require.Contains(t, w.Body.String(), "active schedulable node")

	active, ok := localcache.GetNode("node-active")
	require.True(t, ok)
	active.SetSchedulingDisabled(true)
	localcache.UpsertNode(active)
	w = callNodeCleanup(t, "node-active", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, called)
}
