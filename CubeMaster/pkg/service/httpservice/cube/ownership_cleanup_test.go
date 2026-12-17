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
	db := newOwnershipStores(t)
	require.NoError(t, db.AutoMigrate(&models.PauseSnapshotRecord{}, &models.VolumeRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	return db
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder, out any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
}

func TestHandleNodeDeleteCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	newCleanupTestStores(t)
	require.NoError(t, sandboxspec.Put(ctx, "sb-spec", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
		sandboxspec.PutOptions{HostID: "node-d", HostIP: "10.0.0.1"}))
	pauseID, err := pausesnap.Begin(ctx, "sb-paused", "node-d", "10.0.0.1", "cubebox", "")
	require.NoError(t, err)

	origCount := countSnapshotRuntimeRefsByNodeFn
	origUploading := countUploadingSnapshotsByNodeFn
	origList := listNodeSandboxesFn
	t.Cleanup(func() {
		countSnapshotRuntimeRefsByNodeFn = origCount
		countUploadingSnapshotsByNodeFn = origUploading
		listNodeSandboxesFn = origList
	})
	countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 1, nil }
	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }

	call := func(checkLive string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet,
			"/internal/v1/nodes/node-d/delete-check?check_live="+checkLive, nil)
		c.Params = gin.Params{{Key: "node_id", Value: "node-d"}}
		handleNodeDeleteCheck(c)
		return w
	}

	// Control-plane-only check reports spec, pause and runtime ref counts.
	w := call("false")
	require.Equal(t, http.StatusOK, w.Code)
	var got nodeDeleteCheckResult
	decodeJSON(t, w, &got)
	require.Equal(t, "node-d", got.NodeID)
	require.False(t, got.CanDelete)
	require.Zero(t, got.LiveSandboxes)
	require.Equal(t, 1, got.SandboxSpecs)
	require.Equal(t, 1, got.PauseSnapshots)
	require.Equal(t, int64(1), got.SnapshotRuntimeRefs)

	// Live check combines Cubelet inventory with control-plane leftovers.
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
			},
		}
	}
	w = call("true")
	require.Equal(t, http.StatusOK, w.Code)
	decodeJSON(t, w, &got)
	require.True(t, skipPause, "delete-check must ask for the raw cubelet inventory")
	require.False(t, got.CanDelete)
	require.Equal(t, 1, got.LiveSandboxes, "recorded paused rows must not be counted as live")
	require.Equal(t, 1, got.PauseSnapshots)
	require.Zero(t, got.SandboxSpecs)

	// An unreachable Cubelet skips only live checks; control-plane counts still gate.
	listNodeSandboxesFn = func(context.Context, *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes {
		return &sandboxtypes.ListCubeSandboxRes{
			Ret: &sandboxtypes.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: "cubelet unreachable"},
		}
	}
	w = call("true")
	require.Equal(t, http.StatusOK, w.Code)
	decodeJSON(t, w, &got)
	require.True(t, got.LiveCheckSkipped)
	require.False(t, got.CanDelete)
	require.Equal(t, 1, got.PauseSnapshots)
	require.Zero(t, got.LiveSandboxes)
}

func TestHandleNodeCleanup_ForceDestroysOrphansAndReleasesVolumes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	db := newCleanupTestStores(t)

	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-a", Name: "vol-a", RefCount: 1}).Error)
	require.NoError(t, sandboxspec.Put(ctx, "sb-1", &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Volumes:      []*sandboxtypes.Volume{{Name: "vol-a"}},
	}, sandboxspec.PutOptions{HostID: "node-x", HostIP: "10.0.0.9"}))

	origRelease := releaseSnapshotRuntimeRefsFn
	origCleanup := cleanupDeletedNodeFn
	t.Cleanup(func() {
		releaseSnapshotRuntimeRefsFn = origRelease
		cleanupDeletedNodeFn = origCleanup
	})
	releaseCalls := 0
	releaseSnapshotRuntimeRefsFn = func(_ context.Context, nodeID, reason string) (int, error) {
		releaseCalls++
		require.Equal(t, "node-x", nodeID)
		require.Equal(t, "node force-deleted", reason)
		return 1, nil
	}
	cleanupNode := ""
	cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
		cleanupNode = nodeID
		return &templatecenter.NodeCleanupResult{NodeID: nodeID, ReplicasDeleted: 3, TemplatesRefreshed: 1}, nil
	}

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(task.DestroyNodeLostNow, func(ctx context.Context, sandboxID, _, _, _, _ string) error {
		return sandboxspec.Delete(ctx, sandboxID)
	})

	post := func(force bool) *httptest.ResponseRecorder {
		body := map[string]any{"host_ip": "10.0.0.9", "force": force}
		raw, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-x/cleanup", bytes.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "node_id", Value: "node-x"}}
		handleNodeCleanup(c)
		return w
	}

	w := post(true)
	require.Equal(t, http.StatusOK, w.Code)
	var got templatecenter.NodeCleanupResult
	decodeJSON(t, w, &got)
	require.Equal(t, "node-x", cleanupNode)
	require.Equal(t, 1, got.ForceSandboxesDestroyed)
	require.Equal(t, int64(3), got.ReplicasDeleted)
	require.Equal(t, 1, releaseCalls)

	left, err := sandboxspec.ListByHost(ctx, "node-x")
	require.NoError(t, err)
	require.Empty(t, left)
	var vol models.VolumeRecord
	require.NoError(t, db.Where("volume_id = ?", "vol-a").First(&vol).Error)
	require.Zero(t, vol.RefCount, "force cleanup must release the node volume reference")

	// Non-forced cleanup only cleans metadata.
	releaseCalls = 0
	w = post(false)
	require.Equal(t, http.StatusOK, w.Code)
	require.Zero(t, releaseCalls)
}

func TestHandleNodeCleanup_ForceDeletesOrphanPauseBindings(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	newCleanupTestStores(t)

	_, err := pausesnap.Begin(ctx, "sb-orphan", "node-x", "10.0.0.9", "cubebox", "")
	require.NoError(t, err)

	origRelease := releaseSnapshotRuntimeRefsFn
	origCleanup := cleanupDeletedNodeFn
	t.Cleanup(func() {
		releaseSnapshotRuntimeRefsFn = origRelease
		cleanupDeletedNodeFn = origCleanup
	})
	releaseCalls := 0
	releaseSnapshotRuntimeRefsFn = func(context.Context, string, string) (int, error) {
		releaseCalls++
		return 0, nil
	}
	cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
		return &templatecenter.NodeCleanupResult{NodeID: nodeID}, nil
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-x/cleanup",
		bytes.NewReader([]byte(`{"host_ip":"10.0.0.9","force":true}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "node_id", Value: "node-x"}}
	handleNodeCleanup(c)
	require.Equal(t, http.StatusOK, w.Code)
	var got templatecenter.NodeCleanupResult
	decodeJSON(t, w, &got)
	require.Equal(t, 1, got.ForcePauseBindingsDeleted)
	require.Equal(t, 1, releaseCalls)

	pauses, err := pausesnap.List(ctx, pausesnap.ListOptions{HostID: "node-x"})
	require.NoError(t, err)
	require.Empty(t, pauses)
}

func TestHandleNodeCleanup_ForcePartialFailureFailsClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	newCleanupTestStores(t)

	for _, id := range []string{"sb-good", "sb-bad"} {
		require.NoError(t, sandboxspec.Put(ctx, id, &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
			sandboxspec.PutOptions{HostID: "node-x", HostIP: "10.0.0.9"}))
	}

	origRelease := releaseSnapshotRuntimeRefsFn
	origCleanup := cleanupDeletedNodeFn
	t.Cleanup(func() {
		releaseSnapshotRuntimeRefsFn = origRelease
		cleanupDeletedNodeFn = origCleanup
	})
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

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-x/cleanup",
		bytes.NewReader([]byte(`{"host_ip":"10.0.0.9","force":true}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "node_id", Value: "node-x"}}
	handleNodeCleanup(c)

	require.Equal(t, http.StatusInternalServerError, w.Code)
	var body struct {
		Error           string   `json:"error"`
		FailedSandboxes []string `json:"failed_sandboxes"`
	}
	decodeJSON(t, w, &body)
	require.Equal(t, []string{"sb-bad"}, body.FailedSandboxes)
	require.Zero(t, releaseCalls, "failed force cleanup must not release snapshot runtime refs")
	require.False(t, cleanupCalled, "failed force cleanup must stop before metadata cleanup")
}

func TestHandleNodeDeleteCheck_CountsUnrecordedLocalPausedSandbox(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newCleanupTestStores(t)
	origCount := countSnapshotRuntimeRefsByNodeFn
	origUploading := countUploadingSnapshotsByNodeFn
	origList := listNodeSandboxesFn
	t.Cleanup(func() {
		countSnapshotRuntimeRefsByNodeFn = origCount
		countUploadingSnapshotsByNodeFn = origUploading
		listNodeSandboxesFn = origList
	})
	countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	listNodeSandboxesFn = func(context.Context, *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes {
		return &sandboxtypes.ListCubeSandboxRes{
			Ret: &sandboxtypes.Ret{RetCode: int(errorcode.ErrorCode_Success)},
			Data: []*sandboxtypes.SandboxBriefData{
				{SandboxID: "sb-local-paused", Status: int32(cubebox.ContainerState_CONTAINER_PAUSED)},
			},
		}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/node-d/delete-check?check_live=true", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-d"}}
	handleNodeDeleteCheck(c)
	require.Equal(t, http.StatusOK, w.Code)
	var got nodeDeleteCheckResult
	decodeJSON(t, w, &got)
	require.Equal(t, 1, got.LiveSandboxes, "local paused container without pause binding must stay live")
	require.Zero(t, got.PauseSnapshots)
	require.False(t, got.CanDelete)
}

func TestHandleNodeCleanup_ForcePreservesCrossNodeResumingPause(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	db := newCleanupTestStores(t)
	localcache.SetNodeForTest(&node.Node{InsID: "node-live", IP: "10.0.0.2", Healthy: true})
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SnapshotID: "snap-resuming", SandboxID: "sb-resuming",
		NodeID: "node-x", NodeIP: "10.0.0.9", InstanceType: "cubebox",
		Status:    pausesnap.StatusResuming,
		LastError: `{"resume_node_id":"node-live","resume_node_ip":"10.0.0.2","resume_request_id":"req-1"}`,
	}).Error)
	_, err := pausesnap.Begin(ctx, "sb-orphan", "node-x", "10.0.0.9", "cubebox", "")
	require.NoError(t, err)

	origRelease := releaseSnapshotRuntimeRefsFn
	origCleanup := cleanupDeletedNodeFn
	t.Cleanup(func() {
		releaseSnapshotRuntimeRefsFn = origRelease
		cleanupDeletedNodeFn = origCleanup
	})
	releaseSnapshotRuntimeRefsFn = func(context.Context, string, string) (int, error) { return 0, nil }
	cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
		return &templatecenter.NodeCleanupResult{NodeID: nodeID}, nil
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-x/cleanup",
		bytes.NewReader([]byte(`{"host_ip":"10.0.0.9","force":true}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "node_id", Value: "node-x"}}
	handleNodeCleanup(c)
	require.Equal(t, http.StatusOK, w.Code)
	var got templatecenter.NodeCleanupResult
	decodeJSON(t, w, &got)
	require.Equal(t, 1, got.ForcePauseBindingsDeleted)

	pauses, err := pausesnap.List(ctx, pausesnap.ListOptions{HostID: "node-x"})
	require.NoError(t, err)
	require.Len(t, pauses, 1)
	require.Equal(t, "sb-resuming", pauses[0].SandboxID)
}

func TestHandleNodeCleanup_RefusesActiveSchedulableNode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	_ = newCleanupTestStores(t)
	localcache.SetNodeForTest(&node.Node{InsID: "node-active", IP: "10.0.0.1", Healthy: true})

	origCleanup := cleanupDeletedNodeFn
	t.Cleanup(func() { cleanupDeletedNodeFn = origCleanup })
	called := false
	cleanupDeletedNodeFn = func(_ context.Context, nodeID string) (*templatecenter.NodeCleanupResult, error) {
		called = true
		return &templatecenter.NodeCleanupResult{NodeID: nodeID}, nil
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-active/cleanup", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-active"}}
	handleNodeCleanup(c)
	require.Equal(t, http.StatusConflict, w.Code)
	require.False(t, called)
	require.Contains(t, w.Body.String(), "active schedulable node")

	// An isolated node is no longer schedulable and may be cleaned up.
	active, ok := localcache.GetNode("node-active")
	require.True(t, ok)
	require.NotNil(t, active)
	active.SetSchedulingDisabled(true)
	localcache.UpsertNode(active)
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-active/cleanup", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-active"}}
	handleNodeCleanup(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.True(t, called)
	_ = ctx
}

func TestHandleNodeDeleteCheck_UploadingSnapshotsAndJFSStagingBlocks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newCleanupTestStores(t)
	localcache.SetNodeForTest(&node.Node{InsID: "node-d", IP: "10.0.0.7", Healthy: true})

	origCount := countSnapshotRuntimeRefsByNodeFn
	origUploading := countUploadingSnapshotsByNodeFn
	origList := listNodeSandboxesFn
	origMetrics := getStorageMetricsFn
	t.Cleanup(func() {
		countSnapshotRuntimeRefsByNodeFn = origCount
		countUploadingSnapshotsByNodeFn = origUploading
		listNodeSandboxesFn = origList
		getStorageMetricsFn = origMetrics
	})
	countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 1, nil }
	listNodeSandboxesFn = func(context.Context, *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes {
		return &sandboxtypes.ListCubeSandboxRes{Ret: &sandboxtypes.Ret{RetCode: int(errorcode.ErrorCode_Success)}}
	}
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

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/node-d/delete-check?check_live=true", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-d"}}
	handleNodeDeleteCheck(c)
	require.Equal(t, http.StatusOK, w.Code)
	var got nodeDeleteCheckResult
	decodeJSON(t, w, &got)
	require.True(t, metricsCalled)
	require.Equal(t, int64(1), got.UploadingSnapshots)
	require.Equal(t, uint64(3), got.JFSStagingBlocks)
	require.False(t, got.CanDelete)
	require.False(t, got.LiveCheckSkipped)

	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/node-d/delete-check?check_live=true", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-d"}}
	handleNodeDeleteCheck(c)
	require.Equal(t, http.StatusOK, w.Code)
	decodeJSON(t, w, &got)
	require.Zero(t, got.UploadingSnapshots)
	require.Equal(t, uint64(3), got.JFSStagingBlocks)
	require.False(t, got.CanDelete, "jfs staging blocks must block deletion")
}

func TestHandleNodeDeleteCheck_UnreachableCubeletSkipsLiveChecks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newCleanupTestStores(t)

	origCount := countSnapshotRuntimeRefsByNodeFn
	origUploading := countUploadingSnapshotsByNodeFn
	origList := listNodeSandboxesFn
	origMetrics := getStorageMetricsFn
	t.Cleanup(func() {
		countSnapshotRuntimeRefsByNodeFn = origCount
		countUploadingSnapshotsByNodeFn = origUploading
		listNodeSandboxesFn = origList
		getStorageMetricsFn = origMetrics
	})
	countSnapshotRuntimeRefsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, nil }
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

	call := func() nodeDeleteCheckResult {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/node-d/delete-check?check_live=true", nil)
		c.Params = gin.Params{{Key: "node_id", Value: "node-d"}}
		handleNodeDeleteCheck(c)
		require.Equal(t, http.StatusOK, w.Code)
		var got nodeDeleteCheckResult
		decodeJSON(t, w, &got)
		return got
	}

	got := call()
	require.True(t, got.LiveCheckSkipped)
	require.True(t, got.CanDelete)
	require.False(t, metricsCalled)

	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 1, nil }
	got = call()
	require.True(t, got.LiveCheckSkipped)
	require.False(t, got.CanDelete, "control-plane blockers must still fail closed")
	require.Equal(t, int64(1), got.UploadingSnapshots)

	countUploadingSnapshotsByNodeFn = func(context.Context, string) (int64, error) { return 0, errors.New("db down") }
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/internal/v1/nodes/node-d/delete-check?check_live=false", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-d"}}
	handleNodeDeleteCheck(c)
	require.Equal(t, http.StatusInternalServerError, w.Code)
}
