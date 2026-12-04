// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

func idlePolicies(c *gin.Context) {
	var body struct {
		NodeID string   `json:"node_id"`
		IDs    []string `json:"sandbox_ids"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := c.ShouldBindJSON(&body); err != nil || body.NodeID == "" || len(body.IDs) > 512 {
		log.G(c.Request.Context()).Warnf("idle policies: bad request (node=%q ids=%d): %v", body.NodeID, len(body.IDs), err)
		c.Status(http.StatusBadRequest)
		return
	}
	rows, retryIDs, err := sandbox.NodeIdlePolicies(c.Request.Context(), body.NodeID, body.IDs)
	if err != nil {
		log.G(c.Request.Context()).Warnf("idle policies: lookup failed node=%s: %v", body.NodeID, err)
		c.Status(http.StatusServiceUnavailable)
		return
	}
	resp := gin.H{"policies": rows}
	if len(retryIDs) > 0 {
		resp["retry_ids"] = retryIDs
	}
	c.JSON(http.StatusOK, resp)
}

func idleCandidate(c *gin.Context) {
	var body sandbox.IdleCandidate
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := c.ShouldBindJSON(&body); err != nil {
		log.G(c.Request.Context()).Warnf("idle candidate: invalid json: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}
	if body.NodeID == "" || body.SandboxID == "" || body.PolicyID == "" {
		c.Status(http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseUint(body.Ifindex, 10, 32)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != body.Ifindex {
		log.G(c.Request.Context()).Warnf("idle candidate: invalid ifindex=%q sandbox=%s", body.Ifindex, body.SandboxID)
		c.Status(http.StatusBadRequest)
		return
	}
	code, current := sandbox.ProcessIdleCandidate(c.Request.Context(), body)
	if code == http.StatusConflict && current != nil {
		log.G(c.Request.Context()).Infof("idle candidate: stale policy sandbox=%s node=%s got=%s current=%s",
			body.SandboxID, body.NodeID, body.PolicyID, current.PolicyID)
		c.JSON(code, current)
		return
	}
	if code != http.StatusOK {
		log.G(c.Request.Context()).Infof("idle candidate: rejected sandbox=%s node=%s policy=%s ifindex=%s status=%d",
			body.SandboxID, body.NodeID, body.PolicyID, body.Ifindex, code)
	}
	c.Status(code)
}

func idleWake(c *gin.Context) {
	var body struct {
		SandboxID string `json:"sandbox_id"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := c.ShouldBindJSON(&body); err != nil || body.SandboxID == "" {
		c.Status(http.StatusBadRequest)
		return
	}
	token := c.GetHeader("E2B-Traffic-Access-Token")
	if token == "" {
		token = c.GetHeader("Cube-Traffic-Access-Token")
	}
	c.Status(sandbox.WakeIdleSandbox(c.Request.Context(), body.SandboxID, token))
}
