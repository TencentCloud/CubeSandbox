// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/httputil"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
)

const maxGlobalEgressBodyBytes = 1 << 20 // 1 MiB

// GlobalEgressHandler serves the cluster-wide platform global egress policy API
// on both authenticated (/api/v1) and internal (/internal/v1) router groups.
type GlobalEgressHandler struct {
	svc NodeService
}

func NewGlobalEgressHandler(svc NodeService) *GlobalEgressHandler {
	return &GlobalEgressHandler{svc: svc}
}

func (h *GlobalEgressHandler) Register(r *gin.RouterGroup) {
	const base = "/cluster/network/global-egress-policy"
	r.GET(base, h.Get)
	r.PUT(base, h.Replace)
}

func sanitizeOperator(raw string) string {
	// Strip control characters (including CR/LF to prevent log injection) and
	// cap to the varchar(128) audit column width.
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	if cleaned == "" {
		return "cli"
	}
	const maxOperatorLen = 128
	if utf8.RuneCountInString(cleaned) > maxOperatorLen {
		return string([]rune(cleaned)[:maxOperatorLen])
	}
	return cleaned
}

func (h *GlobalEgressHandler) operator(c *gin.Context) string {
	if u := c.GetString("username"); u != "" {
		return sanitizeOperator(u)
	}
	if q := c.Query("operator"); q != "" {
		return sanitizeOperator(q)
	}
	return "cli"
}

func (h *GlobalEgressHandler) Get(c *gin.Context) {
	view, err := h.svc.GetGlobalEgressView(c.Request.Context())
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-global-egress: get failed: %v", err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, view)
}

func (h *GlobalEgressHandler) Replace(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxGlobalEgressBodyBytes)
	var req model.GlobalEgressReplaceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.WriteError(c, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	op := h.operator(c)
	view, err := h.svc.ReplaceGlobalEgressPolicy(c.Request.Context(), &req, op)
	if err != nil {
		logging.G(c.Request.Context()).Errorf("nodemgmt-global-egress: replace failed: operator=%s: %v", op, err)
		MapNodeError(c, err)
		return
	}
	httputil.WriteJSON(c, http.StatusOK, view)
}
