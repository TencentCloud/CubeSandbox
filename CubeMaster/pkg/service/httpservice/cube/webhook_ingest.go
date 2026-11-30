// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
)

// RegisterInternalWebhookRoutes mounts CubeOps' node-event ingest endpoint.
func RegisterInternalWebhookRoutes(g *gin.RouterGroup) {
	g.POST("/internal/v1/webhook-events", handleWebhookEventIngest)
}

func handleWebhookEventIngest(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, webhook.MaxNodeEventBodyBytes)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "event body too large"})
		return
	}
	snap, err := webhook.ParseNodeEventSnapshot(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid node event envelope"})
		return
	}
	published, err := webhook.IngestNodeEvent(snap)
	if errors.Is(err, webhook.ErrNodeIngestDisabled) {
		c.JSON(http.StatusOK, gin.H{"published": false})
		return
	}
	if err != nil {
		log.G(c.Request.Context()).Warnf("webhook node event %s/%s: %v", snap.ID, snap.Type, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "event was not accepted"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"published": published})
}
