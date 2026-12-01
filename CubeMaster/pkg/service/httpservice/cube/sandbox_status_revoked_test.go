// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
)

func TestSandboxStatusRevokedReturnsClaim(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newOwnershipStores(t)
	ctx := context.Background()
	_, err := sandboxstatus.Upsert(ctx, &models.SandboxStatus{
		SandboxID: "sb-rev", HostID: "node-a", OwnerEpoch: 0, StatusSeq: 4,
		RestartPolicy: "OnFailure", RestartState: "Running", ReportedAt: time.Now(),
	})
	require.NoError(t, err)
	require.NoError(t, sandboxstatus.SoftDelete(ctx, "sb-rev"))

	engine := gin.New()
	RegisterInternalSandboxStatusRoutes(engine.Group(""))
	body := `{"host_id":"node-a","items":[{"sandbox_id":"sb-rev","owner_epoch":0,"status_seq":5,"restart_state":"Running"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/sandbox-status:batch", bytes.NewReader([]byte(body)))
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var parsed struct {
		Revoked []struct {
			SandboxID  string `json:"sandbox_id"`
			OwnerEpoch int64  `json:"owner_epoch"`
			Reason     string `json:"reason"`
		} `json:"revoked"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &parsed))
	require.Len(t, parsed.Revoked, 1)
	require.Equal(t, "sb-rev", parsed.Revoked[0].SandboxID)
	require.Equal(t, "deleted", parsed.Revoked[0].Reason)

	pending, err := ownerreclaim.Get(ctx, "node-a", "sb-rev")
	require.NoError(t, err)
	require.NotNil(t, pending)
	require.Equal(t, "deleted", pending.Reason)
}
