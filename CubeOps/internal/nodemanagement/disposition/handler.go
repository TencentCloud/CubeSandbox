// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/auth"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/httputil"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
)

// Handler exposes the disposition API on /api/v1 (JWT) and /internal/v1 (CLI).
type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

func (h *Handler) Register(r *gin.RouterGroup) {
	r.GET("/nodes/:nodeID/disposition", h.Get)
	r.GET("/nodes/:nodeID/recovery-check", h.RecoveryCheck)
	r.POST("/nodes/:nodeID/recovery", h.Recover)
	r.POST("/nodes/:nodeID/down", h.MarkDown)
	r.POST("/nodes/:nodeID/sandboxes/destroy", h.DestroySandboxes)
	r.GET("/nodes/:nodeID/evacuation-plan", h.Plan)
	r.POST("/nodes/:nodeID/evacuations", h.Evacuate)
	r.POST("/nodes/:nodeID/purge", h.Purge)
}

func operator(c *gin.Context) string {
	if u := auth.UsernameFromContext(c.Request.Context()); u != "" {
		return u
	}
	if h := strings.TrimSpace(c.GetHeader("X-Operator")); h != "" {
		return h
	}
	return "cubeops"
}

func (h *Handler) Get(c *gin.Context) {
	rec, err := h.svc.Get(c.Request.Context(), c.Param("nodeID"))
	if err != nil {
		mapError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, rec)
}

func (h *Handler) RecoveryCheck(c *gin.Context) {
	check, err := h.svc.RecoveryCheck(c.Request.Context(), c.Param("nodeID"))
	if err != nil {
		mapError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, check)
}

func (h *Handler) Recover(c *gin.Context) {
	var body struct {
		KeepExited bool `json:"keep_exited"`
		Force      bool `json:"force"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httputil.WriteError(c, http.StatusBadRequest, "invalid body")
			return
		}
	}
	force := body.Force || c.Query("force") == "true"
	check, err := h.svc.Recover(c.Request.Context(), c.Param("nodeID"), operator(c), RecoverOptions{
		KeepExited: body.KeepExited,
		Force:      force,
	})
	if err != nil {
		mapError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, check)
}

func (h *Handler) MarkDown(c *gin.Context) {
	var body struct {
		Force bool `json:"force"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httputil.WriteError(c, http.StatusBadRequest, "invalid body")
			return
		}
	}
	force := body.Force || c.Query("force") == "true"
	rec, err := h.svc.MarkDown(c.Request.Context(), c.Param("nodeID"), operator(c), force)
	if err != nil {
		mapError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, rec)
}

func (h *Handler) DestroySandboxes(c *gin.Context) {
	var body struct {
		Groups     []string `json:"groups"`
		SandboxIDs []string `json:"sandbox_ids"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httputil.WriteError(c, http.StatusBadRequest, "invalid body")
			return
		}
	}
	raw, err := h.svc.DestroySandboxes(c.Request.Context(), c.Param("nodeID"), operator(c), body.Groups, body.SandboxIDs)
	if err != nil {
		mapError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func (h *Handler) Plan(c *gin.Context) {
	raw, err := h.svc.Plan(c.Request.Context(), c.Param("nodeID"))
	if err != nil {
		mapError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func (h *Handler) Evacuate(c *gin.Context) {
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
	raw, err := h.svc.Evacuate(c.Request.Context(), c.Param("nodeID"), operator(c), EvacuateOptions{
		ConfirmNodeID: strings.TrimSpace(body.ConfirmNodeID),
		SandboxIDs:    body.SandboxIDs,
		DryRun:        body.DryRun,
	})
	if err != nil {
		mapError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func (h *Handler) Purge(c *gin.Context) {
	force := c.Query("force") == "true"
	raw, err := h.svc.Purge(c.Request.Context(), c.Param("nodeID"), operator(c), force)
	if err != nil {
		mapError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func mapError(c *gin.Context, err error) {
	logging.G(c.Request.Context()).Warnf("disposition: %v", err)
	switch {
	case errors.Is(err, ErrNodeNotFound):
		httputil.WriteError(c, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrHeartbeatNotStable), errors.Is(err, ErrOwnershipPending), errors.Is(err, ErrNotDown),
		errors.Is(err, ErrNotRecovering), errors.Is(err, ErrConfirmRequired):
		httputil.WriteError(c, http.StatusConflict, err.Error())
	default:
		httputil.WriteError(c, http.StatusBadGateway, err.Error())
	}
}
