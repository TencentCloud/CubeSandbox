// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/httputil"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
)

// SnapshotCleanup is mounted only on the JWT-protected CubeOps routes.
func SnapshotCleanup(lookup func(context.Context, string) (store.SnapshotCleanupStatus, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		id := c.Param("snapshotID")
		if !snapshotIDPattern.MatchString(id) {
			httputil.WriteError(c, http.StatusBadRequest, "invalid snapshot ID")
			return
		}
		ctx := c.Request.Context()
		status, err := lookup(ctx, id)
		if err != nil {
			logging.G(ctx).Errorf("snapshot cleanup lookup failed: %v", err)
			httputil.WriteInternalError(c)
			return
		}
		httputil.WriteJSON(c, http.StatusOK, status)
	}
}
