// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

var idleNodeTokensCache struct {
	mu     sync.RWMutex
	raw    string
	parsed map[string]string
	valid  bool
	logged bool
}

func loadIdleNodeTokens(ctx context.Context) (map[string]string, bool) {
	raw := os.Getenv("CUBE_IDLE_NODE_TOKENS")
	idleNodeTokensCache.mu.RLock()
	if idleNodeTokensCache.raw == raw && (idleNodeTokensCache.valid || idleNodeTokensCache.logged) {
		parsed, valid := idleNodeTokensCache.parsed, idleNodeTokensCache.valid
		idleNodeTokensCache.mu.RUnlock()
		return parsed, valid
	}
	idleNodeTokensCache.mu.RUnlock()

	idleNodeTokensCache.mu.Lock()
	defer idleNodeTokensCache.mu.Unlock()
	if idleNodeTokensCache.raw == raw && (idleNodeTokensCache.valid || idleNodeTokensCache.logged) {
		return idleNodeTokensCache.parsed, idleNodeTokensCache.valid
	}
	idleNodeTokensCache.raw = raw
	idleNodeTokensCache.parsed = nil
	idleNodeTokensCache.valid = false
	idleNodeTokensCache.logged = true
	if raw == "" {
		return nil, false
	}
	var tokens map[string]string
	if err := json.Unmarshal([]byte(raw), &tokens); err != nil {
		log.G(ctx).Warnf("idle: malformed CUBE_IDLE_NODE_TOKENS JSON: %v", err)
		return nil, false
	}
	idleNodeTokensCache.parsed = tokens
	idleNodeTokensCache.valid = true
	return tokens, true
}

func idleBearer(c *gin.Context, expected string) bool {
	h := c.Request.Header.Values("Authorization")
	if expected == "" || len(h) != 1 || !strings.HasPrefix(h[0], "Bearer ") {
		return false
	}
	actual, want := sha256.Sum256([]byte(h[0][7:])), sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(actual[:], want[:]) == 1
}

func idleNodeAuthorized(c *gin.Context, node string) bool {
	if node == "" {
		return false
	}
	tokens, ok := loadIdleNodeTokens(c.Request.Context())
	if !ok {
		return false
	}
	return idleBearer(c, tokens[node])
}

func idlePolicies(c *gin.Context) {
	var body struct {
		NodeID string   `json:"node_id"`
		IDs    []string `json:"sandbox_ids"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := c.ShouldBindJSON(&body); err != nil || len(body.IDs) > 512 {
		log.G(c.Request.Context()).Warnf("idle policies: bad request (ids=%d): %v", len(body.IDs), err)
		c.Status(http.StatusBadRequest)
		return
	}
	if !idleNodeAuthorized(c, body.NodeID) {
		log.G(c.Request.Context()).Warnf("idle policies: unauthorized node=%q", body.NodeID)
		c.Status(http.StatusForbidden)
		return
	}
	rows, err := sandbox.NodeIdlePolicies(c.Request.Context(), body.NodeID, body.IDs)
	if err != nil {
		log.G(c.Request.Context()).Warnf("idle policies: lookup failed node=%s: %v", body.NodeID, err)
		c.Status(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{"policies": rows})
}

func idleCandidate(c *gin.Context) {
	var body sandbox.IdleCandidate
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := c.ShouldBindJSON(&body); err != nil {
		log.G(c.Request.Context()).Warnf("idle candidate: invalid json: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}
	if body.SandboxID == "" || body.PolicyID == "" {
		c.Status(http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseUint(body.Ifindex, 10, 32)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != body.Ifindex {
		log.G(c.Request.Context()).Warnf("idle candidate: invalid ifindex=%q sandbox=%s", body.Ifindex, body.SandboxID)
		c.Status(http.StatusBadRequest)
		return
	}
	if !idleNodeAuthorized(c, body.NodeID) {
		log.G(c.Request.Context()).Warnf("idle candidate: unauthorized node=%q sandbox=%s", body.NodeID, body.SandboxID)
		c.Status(http.StatusForbidden)
		return
	}
	code := sandbox.ProcessIdleCandidate(c.Request.Context(), body)
	if code != http.StatusOK {
		log.G(c.Request.Context()).Infof("idle candidate: rejected sandbox=%s node=%s policy=%s ifindex=%s status=%d",
			body.SandboxID, body.NodeID, body.PolicyID, body.Ifindex, code)
	}
	c.Status(code)
}

func idleWake(c *gin.Context) {
	if !idleBearer(c, os.Getenv("CUBE_IDLE_PROXY_TOKEN")) {
		log.G(c.Request.Context()).Warnf("idle wake: unauthorized proxy credential")
		c.Status(http.StatusForbidden)
		return
	}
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
