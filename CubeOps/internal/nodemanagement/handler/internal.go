// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/httputil"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

// InternalHandler serves /internal/v1/node* routes for CubeMaster and CLI.
type InternalHandler struct {
	svc NodeService
}

func NewInternalHandler(svc NodeService) *InternalHandler {
	return &InternalHandler{svc: svc}
}

func (h *InternalHandler) Register(r *gin.RouterGroup) {
	r.GET("/nodes", h.ListNodes)
	r.GET("/nodes/:nodeID", h.GetNode)
	h.registerMachineTypes(r)
	r.PUT("/nodes/:nodeID/isolation", h.Isolate)
	r.DELETE("/nodes/:nodeID/isolation", h.Unisolate)
	r.PUT("/nodes/:nodeID/labels", h.SetLabels)
	r.PATCH("/nodes/:nodeID/labels", h.SetLabels)
	r.PUT("/nodes/:nodeID/labels/replace", h.ReplaceLabels)
	r.DELETE("/nodes/:nodeID/labels", h.DeleteLabelByQuery)
	r.DELETE("/nodes/:nodeID/labels/:key", h.DeleteLabel)
	r.DELETE("/nodes/:nodeID", h.DeleteNode)
	r.GET("/nodes/:nodeID/delete-check", h.DeleteCheck)

	// Quota spec management for cubeopscli.
	r.GET("/nodes/:nodeID/config/quota", h.GetNodeQuota)
	r.PUT("/nodes/:nodeID/config/quota", h.SetNodeQuota)
	r.GET("/nodes/:nodeID/config/quota/history", h.GetNodeQuotaHistory)

	// Cluster-wide quota policy for cubeopscli.
	r.GET("/cluster/quota-defaults", h.GetClusterQuotaDefaults)
	r.PUT("/cluster/quota-defaults", h.SetClusterQuotaDefaults)

	h.RegisterDisposition(r)
}

func (h *InternalHandler) ListNodes(c *gin.Context) {
	var nodes []*model.NodeSnapshot
	var err error
	if ids := c.Query("ids"); ids != "" {
		parts := strings.Split(ids, ",")
		nodes = make([]*model.NodeSnapshot, 0, len(parts))
		for _, id := range parts {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			snap, err := h.svc.GetNode(c.Request.Context(), id)
			if err != nil {
				continue
			}
			nodes = append(nodes, snap)
		}
	} else {
		nodes, err = h.svc.ListNodes(c.Request.Context())
		if err != nil {
			logging.G(c.Request.Context()).Errorf("nodemgmt-internal: list nodes failed: %v", err)
			httputil.WriteError(c, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if filter := c.Query("machineType"); filter != "" {
		filtered := make([]*model.NodeSnapshot, 0, len(nodes))
		for _, n := range nodes {
			if n != nil && model.MachineTypeMatches(model.MachineTypeValue(n.Labels), filter) {
				filtered = append(filtered, n)
			}
		}
		nodes = filtered
	}

	if scoreOnly := c.Query("score_only"); scoreOnly == "true" {
		out := make([]*model.SchedulerNode, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, service.SchedulerNodeScoreView(n))
		}
		httputil.WriteJSON(c, http.StatusOK, out)
		return
	}

	out := make([]*model.SchedulerNode, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, service.ToSchedulerNode(n))
	}
	httputil.WriteJSON(c, http.StatusOK, out)
}

func (h *InternalHandler) GetNode(c *gin.Context) {
	nodeID := c.Param("nodeID")
	if nodeID == "" {
		httputil.WriteError(c, http.StatusBadRequest, "nodeID is required")
		return
	}
	n, err := h.svc.GetNode(c.Request.Context(), nodeID)
	if err != nil {
		httputil.WriteError(c, http.StatusNotFound, err.Error())
		return
	}
	if c.Query("score_only") == "true" {
		httputil.WriteJSON(c, http.StatusOK, service.SchedulerNodeScoreView(n))
		return
	}
	httputil.WriteJSON(c, http.StatusOK, service.ToSchedulerNode(n))
}

func (h *InternalHandler) Isolate(c *gin.Context) {
	h.writeIsolation(c, true)
}

func (h *InternalHandler) Unisolate(c *gin.Context) {
	h.writeIsolation(c, false)
}

func (h *InternalHandler) writeIsolation(c *gin.Context, disabled bool) {
	nodeID := c.Param("nodeID")
	var req struct {
		Detail string `json:"detail"`
	}
	_ = c.ShouldBindJSON(&req)
	snap, err := h.svc.SetNodeSchedulingDisabled(c.Request.Context(), nodeID, disabled, "internal", req.Detail)
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, snap)
}

// labelOperator is the audit operator for a label write. Internal routes are
// unauthenticated, so the caller states its identity with ?operator= (as the
// quota routes do); default is "internal".
func labelOperator(c *gin.Context) string {
	operator := strings.TrimSpace(c.Query("operator"))
	if operator == "" {
		return "internal"
	}
	// Cap at the audit column width (varchar(128)).
	const maxOperatorLen = 128
	if utf8.RuneCountInString(operator) > maxOperatorLen {
		return string([]rune(operator)[:maxOperatorLen])
	}
	return operator
}

func (h *InternalHandler) SetLabels(c *gin.Context) {
	nodeID := c.Param("nodeID")
	var req struct {
		Labels map[string]string `json:"labels"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: set-labels invalid body: node=%s: %v", nodeID, err)
		httputil.WriteError(c, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := h.svc.UpdateNodeLabels(c.Request.Context(), nodeID, req.Labels, labelOperator(c)); err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: set-labels failed: node=%s: %v", nodeID, err)
		MapNodeError(c, err)
		return
	}
	snap, err := h.svc.GetNode(c.Request.Context(), nodeID)
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, snap)
}

// ReplaceLabels replaces the complete user-label set. PATCH keeps the merge
// semantics that the previous PUT route had.
func (h *InternalHandler) ReplaceLabels(c *gin.Context) {
	nodeID := c.Param("nodeID")
	var req struct {
		Labels map[string]string `json:"labels"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: replace-labels invalid body: node=%s: %v", nodeID, err)
		httputil.WriteError(c, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := h.svc.ReplaceNodeLabels(c.Request.Context(), nodeID, req.Labels, labelOperator(c)); err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: replace-labels failed: node=%s: %v", nodeID, err)
		MapNodeError(c, err)
		return
	}
	snap, err := h.svc.GetNode(c.Request.Context(), nodeID)
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, snap)
}

// DeleteLabelByQuery deletes a label key that may contain '/'; the path
// parameter cannot carry such a key.
func (h *InternalHandler) DeleteLabelByQuery(c *gin.Context) {
	key := c.Query("key")
	if key == "" {
		httputil.WriteError(c, http.StatusBadRequest, "query parameter key is required")
		return
	}
	if err := h.svc.DeleteNodeLabel(c.Request.Context(), c.Param("nodeID"), key, labelOperator(c)); err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: delete-label failed: node=%s key=%s: %v", c.Param("nodeID"), key, err)
		MapNodeError(c, err)
		return
	}
	snap, err := h.svc.GetNode(c.Request.Context(), c.Param("nodeID"))
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, snap)
}

func (h *InternalHandler) DeleteLabel(c *gin.Context) {
	nodeID := c.Param("nodeID")
	key := c.Param("key")
	if err := h.svc.DeleteNodeLabel(c.Request.Context(), nodeID, key, labelOperator(c)); err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: delete-label failed: node=%s key=%s: %v", nodeID, key, err)
		MapNodeError(c, err)
		return
	}
	snap, err := h.svc.GetNode(c.Request.Context(), nodeID)
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, snap)
}

// DeleteNode handles DELETE /internal/v1/nodes/:nodeID. The node must be
// isolated and free of sandboxes unless ?force=true.
func (h *InternalHandler) DeleteNode(c *gin.Context) {
	nodeID := c.Param("nodeID")
	if nodeID == "" {
		httputil.WriteError(c, http.StatusBadRequest, "nodeID is required")
		return
	}
	force := c.Query("force") == "true"
	snap, err := h.svc.DeleteNode(c.Request.Context(), nodeID, force)
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: delete failed: node=%s force=%t: %v", nodeID, force, err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, snap)
}

// DeleteCheck serves the read-only node deletion preflight.
func (h *InternalHandler) DeleteCheck(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("nodeID"))
	if nodeID == "" {
		httputil.WriteError(c, http.StatusBadRequest, "nodeID is required")
		return
	}
	view, err := h.svc.CheckDeleteNode(c.Request.Context(), nodeID)
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: delete-check failed: node=%s: %v", nodeID, err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, view)
}

// GetNodeQuota serves the CLI quota view: spec vs actual vs drift.
func (h *InternalHandler) GetNodeQuota(c *gin.Context) {
	view, err := h.svc.GetNodeQuotaView(c.Request.Context(), c.Param("nodeID"))
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, view)
}

// SetNodeQuota is the CLI write path. The internal routes carry no JWT, so
// the audit operator arrives as ?operator= (default "cli").
func (h *InternalHandler) SetNodeQuota(c *gin.Context) {
	var patch model.QuotaSpecPatch
	if err := c.ShouldBindJSON(&patch); err != nil {
		httputil.WriteError(c, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	operator := c.Query("operator")
	if operator == "" {
		operator = "cli"
	}
	view, push, err := h.svc.ApplyQuotaPatch(c.Request.Context(), c.Param("nodeID"), &patch, operator)
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: set quota failed: node=%s operator=%s: %v", c.Param("nodeID"), operator, err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, gin.H{"view": view, "push": push})
}

// GetNodeQuotaHistory serves the CLI audit listing.
func (h *InternalHandler) GetNodeQuotaHistory(c *gin.Context) {
	ops, err := h.svc.ListOperationsByTypes(c.Request.Context(), c.Param("nodeID"), quotaHistoryTypes(), quotaHistoryLimit(c))
	if err != nil {
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, quotaHistoryFromOps(ops))
}

// GetClusterQuotaDefaults serves the cluster-wide ratio default.
func (h *InternalHandler) GetClusterQuotaDefaults(c *gin.Context) {
	defaults, err := h.svc.GetClusterQuotaDefaults(c.Request.Context())
	if err != nil {
		httputil.WriteError(c, http.StatusInternalServerError, err.Error())
		return
	}
	httputil.WriteJSON(c, http.StatusOK, defaults)
}

// SetClusterQuotaDefaults stores the cluster-wide ratio default and fans it
// out to every inheriting node. Body: {"paused_release_ratio": 0.5 | null}.
func (h *InternalHandler) SetClusterQuotaDefaults(c *gin.Context) {
	var body struct {
		PausedReleaseRatio *float64 `json:"paused_release_ratio"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.WriteError(c, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	operator := c.Query("operator")
	if operator == "" {
		operator = "cli"
	}
	defaults, prop, err := h.svc.SetClusterQuotaDefaults(c.Request.Context(), body.PausedReleaseRatio, operator)
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-internal: set cluster quota defaults failed: operator=%s: %v", operator, err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, gin.H{"defaults": defaults, "propagation": prop})
}
