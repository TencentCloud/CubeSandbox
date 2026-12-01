// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
)

func TestOwnershipAckIsExactlyOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newOwnershipStores(t)
	require.NoError(t, db.AutoMigrate(&models.VolumeRecord{}))
	require.NoError(t, db.Create(&models.VolumeRecord{
		VolumeID: "vol-1", Name: "vol-1", RefCount: 1,
	}).Error)
	require.NoError(t, ownerreclaim.Record(context.Background(), &models.NodePendingReclaim{
		NodeID: "node-a", SandboxID: "sb-1", OwnerEpoch: 0,
		Reason: "moved", Kind: "sandbox", CreatedAt: time.Now(),
	}))

	engine := gin.New()
	RegisterInternalOwnershipRoutes(engine.Group(""))
	body := `{"node_id":"node-a","items":[{"sandbox_id":"sb-1","owner_epoch":0,"volume_events":[{"volume_id":"vol-1","referenced":0}]}]}`
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-ownership/ack", bytes.NewReader([]byte(body)))
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	var vol models.VolumeRecord
	require.NoError(t, db.Where("volume_id = ?", "vol-1").First(&vol).Error)
	require.Equal(t, int64(0), vol.RefCount)
	pending, err := ownerreclaim.Get(context.Background(), "node-a", "sb-1")
	require.NoError(t, err)
	require.Nil(t, pending)
}
