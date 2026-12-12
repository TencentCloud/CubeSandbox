// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/auth"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/httputil"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// RegisterDisposition exposes the four operator actions of the node failure
// workflow. It is mounted on the authenticated API and on /internal/v1.
func (h *InternalHandler) RegisterDisposition(r *gin.RouterGroup) {
	r.POST("/nodes/:nodeID/down", h.MarkNodeDown)
	r.POST("/nodes/:nodeID/recovery", h.RecoverNode)
	r.POST("/nodes/:nodeID/sandboxes/destroy", h.DestroyNodeSandboxes)
	r.POST("/nodes/:nodeID/evacuations", h.EvacuateNode)
}

func dispositionOperator(c *gin.Context) string {
	if u := auth.UsernameFromContext(c.Request.Context()); u != "" {
		return u
	}
	if op := strings.TrimSpace(c.GetHeader("X-Operator")); op != "" {
		return op
	}
	return "cubeops"
}

func (h *InternalHandler) MarkNodeDown(c *gin.Context) {
	result, err := h.svc.MarkNodeDown(c.Request.Context(), c.Param("nodeID"), dispositionOperator(c))
	if err != nil {
		mapDispositionError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, result)
}

func (h *InternalHandler) RecoverNode(c *gin.Context) {
	result, err := h.svc.RecoverNode(c.Request.Context(), c.Param("nodeID"), dispositionOperator(c))
	if err != nil {
		mapDispositionError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, result)
}

func (h *InternalHandler) DestroyNodeSandboxes(c *gin.Context) {
	var body struct {
		SandboxIDs []string `json:"sandbox_ids"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httputil.WriteError(c, http.StatusBadRequest, "invalid body")
			return
		}
	}
	raw, err := h.svc.DestroyNodeSandboxes(c.Request.Context(), c.Param("nodeID"),
		dispositionOperator(c), body.SandboxIDs)
	if err != nil {
		mapDispositionError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func (h *InternalHandler) EvacuateNode(c *gin.Context) {
	var body struct {
		ConfirmNodeID string   `json:"confirm_node_id"`
		SandboxIDs    []string `json:"sandbox_ids"`
		DryRun        bool     `json:"dry_run"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httputil.WriteError(c, http.StatusBadRequest, "invalid body")
			return
		}
	}
	raw, err := h.svc.EvacuateNode(c.Request.Context(), c.Param("nodeID"), dispositionOperator(c),
		service.EvacuateNodeOptions{
			ConfirmNodeID: strings.TrimSpace(body.ConfirmNodeID),
			SandboxIDs:    body.SandboxIDs,
			DryRun:        body.DryRun,
		})
	if err != nil {
		mapDispositionError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func mapDispositionError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrNodeNotFound), errors.Is(err, store.ErrNotFound):
		httputil.WriteError(c, http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrNodeHealthy), errors.Is(err, service.ErrHeartbeatNotFresh),
		errors.Is(err, service.ErrNotDown), errors.Is(err, service.ErrConfirmRequired):
		httputil.WriteError(c, http.StatusConflict, err.Error())
	default:
		// CubeMaster unreachable or rejected the upstream call.
		httputil.WriteError(c, http.StatusBadGateway, err.Error())
	}
}
