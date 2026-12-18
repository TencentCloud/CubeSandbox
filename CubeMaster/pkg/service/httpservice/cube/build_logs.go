// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

// Serve job-scoped data through the same authenticated route group as status.
// The public gateway supplies the path's template ID; the operator CLI uses
// the unique job ID alone.
func handleTemplateBuildLogs(c *gin.Context) {
	id := strings.TrimSpace(c.Param("build_id"))
	var q templatecenter.BuildLogQuery
	if id == "" || c.ShouldBindQuery(&q) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid build log query"})
		return
	}
	ctx := c.Request.Context()
	page, err := templatecenter.ReadBuildLogs(ctx, id, q)
	if errors.Is(err, templatecenter.ErrTemplateImageJobNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "build not found"})
		return
	}
	if errors.Is(err, templatecenter.ErrInvalidLogQuery) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "build logs unavailable"})
		return
	}
	c.JSON(http.StatusOK, struct {
		templatecenter.BuildLogPage
		Ret     *types.Ret `json:"ret"`
		BuildID string     `json:"buildID"`
		Status  string     `json:"status"`
	}{
		BuildLogPage: page,
		Ret:          &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "success"},
		BuildID:      id,
		Status:       publicBuildStatus(page.JobStatus),
	})
}

func publicBuildStatus(status string) string {
	switch strings.ToUpper(status) {
	case templatecenter.JobStatusReady:
		return "ready"
	case templatecenter.JobStatusFailed:
		return "error"
	default:
		return "building"
	}
}
