// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
)

func TestHandleNodeDestroySandboxesReleasesSharedVolumeOnce(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "node-lost.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}, &models.VolumeRecord{}, &models.PauseSnapshotRecord{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxspec.Init(db))
	pausesnap.Init(db)
	t.Cleanup(func() {
		_ = sandboxspec.Init(nil)
		pausesnap.Init(nil)
	})
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-a", Name: "vol-a", RefCount: 2}).Error)
	for _, id := range []string{"sb-1", "sb-2"} {
		require.NoError(t, sandboxspec.Put(context.Background(), id, sandboxCreateReqForVolume("vol-a"),
			sandboxspec.PutOptions{HostID: "node-a"}))
	}
	require.NoError(t, sandboxspec.Put(context.Background(), "sb-live", sandboxCreateReqForVolume("vol-a"),
		sandboxspec.PutOptions{HostID: "node-b"}))

	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)
	localcache.SetNodeForTest(&node.Node{
		InsID: "node-a",
		IP:    "node-a",
		NodeLabels: map[string]string{
			constants.NodeDispositionLabel: constants.NodeDispositionDown,
		},
	})

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(task.DestroyNodeLostNow, func(ctx context.Context, sandboxID, _, _, _, _ string) error {
		return sandboxspec.Delete(ctx, sandboxID)
	})

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/node-a/sandboxes/destroy", nil)
	c.Params = gin.Params{{Key: "node_id", Value: "node-a"}}
	handleNodeDestroySandboxes(c)

	require.Equal(t, http.StatusOK, w.Code)
	var row models.VolumeRecord
	require.NoError(t, db.Where("volume_id = ?", "vol-a").First(&row).Error)
	require.Equal(t, int64(1), row.RefCount, "two sandboxes on one node share one node-level reference")
}

func sandboxCreateReqForVolume(volumeID string) *sandboxtypes.CreateCubeSandboxReq {
	return &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Volumes:      []*sandboxtypes.Volume{{Name: volumeID}},
	}
}
