// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/httputil"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

// GlobalEgressHandler serves the cluster-wide platform global egress policy API
// on both authenticated (/api/v1) and internal (/internal/v1) router groups.
type GlobalEgressHandler struct {
	svc NodeService
}

func NewGlobalEgressHandler(svc NodeService) *GlobalEgressHandler {
	return &GlobalEgressHandler{svc: svc}
}

func (h *GlobalEgressHandler) Register(r *gin.RouterGroup) {
	h.RegisterRead(r)
	h.RegisterWrite(r)
}

func (h *GlobalEgressHandler) RegisterRead(r *gin.RouterGroup) {
	r.GET("/cluster/network/global-egress-policy", h.Get)
}

func (h *GlobalEgressHandler) RegisterWrite(r *gin.RouterGroup) {
	r.PUT("/cluster/network/global-egress-policy", h.Replace)
}

func (h *GlobalEgressHandler) operator(c *gin.Context) string {
	op := strings.TrimSpace(c.GetString("username"))
	if op == "" {
		op = strings.TrimSpace(c.Query("operator"))
	}
	if op == "" {
		return "cli"
	}
	if len(op) > 128 {
		return op[:128]
	}
	return op
}

func (h *GlobalEgressHandler) Get(c *gin.Context) {
	policy, err := h.svc.GetGlobalEgressPolicy(c.Request.Context())
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-global-egress: get failed: %v", err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, policy)
}

func (h *GlobalEgressHandler) Replace(c *gin.Context) {
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	var req model.GlobalEgressReplaceRequest
	if err := dec.Decode(&req); err != nil {
		httputil.WriteError(c, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF {
		httputil.WriteError(c, http.StatusBadRequest, "invalid body: expected a single JSON object")
		return
	}
	op := h.operator(c)
	policy, err := h.svc.ReplaceGlobalEgressPolicy(c.Request.Context(), &req, op)
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-global-egress: replace failed: operator=%s: %v", op, err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, policy)
}
