// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

const sandboxStatusMaxItems = 1000

var refreshRestartedProxyRouteFn = sandbox.RefreshRestartedProxyRoute

// RegisterInternalSandboxStatusRoutes mounts the internal Cubelet status report
// and idle-control routes outside HMAC; all rely on the internal network like
// /internal/v1/sandbox-status:batch and /internal/v1/sandbox-ownership/batch.
func RegisterInternalSandboxStatusRoutes(g *gin.RouterGroup) {
	g.POST("/internal/v1/sandbox-status:batch", handleSandboxStatusBatch)
	idle := g.Group("/internal/v1/idle")
	idle.POST("/policies", idlePolicies)
	idle.POST("/candidates", telemetry.IdleCandidateMiddleware, idleCandidate)
	idle.POST("/wake", idleWake)
}

type sandboxStatusReport struct {
	HostID string              `json:"host_id"`
	Items  []sandboxStatusItem `json:"items"`
}

type sandboxStatusItem struct {
	SandboxID               string            `json:"sandbox_id"`
	HostID                  string            `json:"host_id"`
	Phase                   string            `json:"phase"`
	RestartPolicy           string            `json:"restart_policy"`
	RestartState            string            `json:"restart_state"`
	RestartCount            int32             `json:"restart_count"`
	LastExitCode            *int32            `json:"last_exit_code"`
	LastExitReason          string            `json:"last_exit_reason"`
	LastRestartAt           *time.Time        `json:"last_restart_at"`
	LastSuccessfulRestartAt *time.Time        `json:"last_successful_restart_at"`
	LastFailedRestartAt     *time.Time        `json:"last_failed_restart_at"`
	NextRestartAt           *time.Time        `json:"next_restart_at"`
	StatusSeq               int64             `json:"status_seq"`
	SandboxIP               string            `json:"sandbox_ip"`
	ContainerToHostPorts    map[string]string `json:"container_to_host_ports"`
}

func handleSandboxStatusBatch(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var body sandboxStatusReport
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status report"})
		return
	}
	if len(body.Items) == 0 || len(body.Items) > sandboxStatusMaxItems {
		c.JSON(http.StatusBadRequest, gin.H{"error": "items must contain 1 to 1000 entries"})
		return
	}

	ctx := c.Request.Context()
	accepted := 0
	rejected := 0
	failed := 0
	for i := range body.Items {
		item := body.Items[i]
		item.SandboxID = strings.TrimSpace(item.SandboxID)
		if item.SandboxID == "" || item.StatusSeq < 0 {
			rejected++
			continue
		}
		if strings.TrimSpace(item.HostID) == "" {
			item.HostID = strings.TrimSpace(body.HostID)
		}
		rec := &models.SandboxStatus{
			SandboxID:               item.SandboxID,
			HostID:                  item.HostID,
			Phase:                   item.Phase,
			RestartPolicy:           item.RestartPolicy,
			RestartState:            item.RestartState,
			RestartCount:            item.RestartCount,
			LastExitCode:            item.LastExitCode,
			LastExitReason:          item.LastExitReason,
			LastRestartAt:           item.LastRestartAt,
			LastSuccessfulRestartAt: item.LastSuccessfulRestartAt,
			LastFailedRestartAt:     item.LastFailedRestartAt,
			NextRestartAt:           item.NextRestartAt,
			StatusSeq:               item.StatusSeq,
			ReportedAt:              time.Now(),
		}
		applied, err := sandboxstatus.Upsert(ctx, rec)
		if err != nil {
			failed++
			log.G(ctx).Warnf("sandbox status upsert %s: %v", item.SandboxID, err)
			continue
		}
		// A fresh create already published its route, so only a sandbox that has
		// restarted can have a different endpoint to refresh.
		restarted := rec.RestartCount > 0 || rec.LastSuccessfulRestartAt != nil
		if restarted && strings.EqualFold(strings.TrimSpace(item.RestartState), "Running") && strings.TrimSpace(item.SandboxIP) != "" {
			shouldRefresh := applied
			if !shouldRefresh {
				cur, getErr := sandboxstatus.Get(ctx, item.SandboxID)
				if getErr != nil {
					if !errors.Is(getErr, sandboxstatus.ErrNotFound) {
						failed++
						log.G(ctx).Warnf("sandbox status get %s for route refresh: %v", item.SandboxID, getErr)
						continue
					}
				} else if cur != nil && cur.StatusSeq == item.StatusSeq &&
					((strings.TrimSpace(cur.HostID) != "" && strings.TrimSpace(cur.HostID) == item.HostID) ||
						(strings.TrimSpace(cur.HostID) == "" && item.HostID != "")) {
					shouldRefresh = true
				}
			}
			if shouldRefresh {
				if err := refreshRestartedProxyRouteFn(ctx, item.SandboxID, item.HostID, item.SandboxIP, item.ContainerToHostPorts); err != nil {
					failed++
					log.G(ctx).Warnf("sandbox status route refresh %s: %v", item.SandboxID, err)
					continue
				}
			}
		}
		accepted++
	}
	// Any store error fails the whole batch. The node retries it; rows that
	// already landed are ignored as stale seq. A 200 would make the node
	// ack the failed ids and never send them again.
	if failed > 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"accepted": accepted, "rejected": rejected, "failed": failed})
		return
	}
	c.JSON(http.StatusOK, gin.H{"accepted": accepted, "rejected": rejected, "failed": failed})
}
