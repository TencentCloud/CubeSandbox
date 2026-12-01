// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/lifecycle"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
)

const sandboxStatusMaxItems = 1000

// RegisterInternalSandboxStatusRoutes mounts Cubelet restart-status reports
// outside HMAC. Cubelet cannot sign those routes. Cubelet and CubeMaster sit
// on the internal network, which sandboxes cannot reach, so the handler does
// not check a token.
func RegisterInternalSandboxStatusRoutes(g *gin.RouterGroup) {
	g.POST("/internal/v1/sandbox-status:batch", handleSandboxStatusBatch)
}

type sandboxStatusReport struct {
	HostID string              `json:"host_id"`
	Items  []sandboxStatusItem `json:"items"`
}

type sandboxStatusRevoked struct {
	SandboxID  string `json:"sandbox_id"`
	OwnerEpoch int64  `json:"owner_epoch"`
	Reason     string `json:"reason"`
}

type sandboxStatusItem struct {
	SandboxID               string     `json:"sandbox_id"`
	HostID                  string     `json:"host_id"`
	Phase                   string     `json:"phase"`
	RestartPolicy           string     `json:"restart_policy"`
	RestartState            string     `json:"restart_state"`
	RestartCount            int32      `json:"restart_count"`
	LastExitCode            *int32     `json:"last_exit_code"`
	LastExitReason          string     `json:"last_exit_reason"`
	LastRestartAt           *time.Time `json:"last_restart_at"`
	LastSuccessfulRestartAt *time.Time `json:"last_successful_restart_at"`
	LastFailedRestartAt     *time.Time `json:"last_failed_restart_at"`
	NextRestartAt           *time.Time `json:"next_restart_at"`
	StatusSeq               int64      `json:"status_seq"`
	// OwnerEpoch is the generation this node holds. Zero is the pre-epoch
	// value; Master treats it as older than any assigned generation.
	OwnerEpoch int64 `json:"owner_epoch"`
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
	hostFor := func(item sandboxStatusItem) string {
		if h := strings.TrimSpace(item.HostID); h != "" {
			return h
		}
		return strings.TrimSpace(body.HostID)
	}
	// One pending lookup per host instead of one per item.
	pendingByHost := map[string]map[string]*models.NodePendingReclaim{}
	idsByHost := map[string][]string{}
	for i := range body.Items {
		id := strings.TrimSpace(body.Items[i].SandboxID)
		host := hostFor(body.Items[i])
		if id == "" || host == "" {
			continue
		}
		idsByHost[host] = append(idsByHost[host], id)
	}
	for host, ids := range idsByHost {
		rows, err := ownerreclaim.ListByNodeAndSandboxes(ctx, host, ids)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "load reclaim intents"})
			return
		}
		pendingByHost[host] = rows
	}
	accepted := 0
	rejected := 0
	failed := 0
	revoked := make([]sandboxStatusRevoked, 0)
	for i := range body.Items {
		item := body.Items[i]
		item.SandboxID = strings.TrimSpace(item.SandboxID)
		if item.SandboxID == "" || item.StatusSeq < 0 || item.OwnerEpoch < 0 {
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
			OwnerEpoch:              item.OwnerEpoch,
			ReportedAt:              time.Now(),
		}
		res, err := sandboxstatus.UpsertWithPending(ctx, rec, pendingByHost[item.HostID][item.SandboxID])
		if err != nil {
			failed++
			log.G(ctx).Warnf("sandbox status upsert %s: %v", item.SandboxID, err)
			continue
		}
		if res.Revoked != "" {
			// This node lost ownership (older epoch, deleted, or pending
			// reclaim). Reject without overwriting the new owner's row and tell
			// the node to reclaim; the pending row must exist before the node
			// acks, so its volume events are exactly-once.
			if err := ensureReclaimForRevoke(ctx, item, res.Revoked); err != nil {
				log.G(ctx).Warnf("sandbox status revoke %s: %v", item.SandboxID, err)
				failed++
				continue
			}
			rejected++
			revoked = append(revoked, sandboxStatusRevoked{
				SandboxID:  item.SandboxID,
				OwnerEpoch: item.OwnerEpoch,
				Reason:     res.Revoked,
			})
			continue
		}
		accepted++
		if res.Applied && item.RestartState != res.PrevState {
			if st, ok := lifecycleStateForRestart(item.RestartState); ok {
				lifecycle.PublishStateDefault(ctx, item.SandboxID, st, "cubelet")
			}
		}
	}
	// Any store error fails the whole batch. The node retries it; rows that
	// already landed are ignored as stale seq. A 200 would make the node
	// ack the failed ids and never send them again.
	if failed > 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"accepted": accepted, "rejected": rejected, "failed": failed})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"accepted": accepted,
		"rejected": rejected,
		"failed":   failed,
		"revoked":  revoked,
	})
}

// ensureReclaimForRevoke makes the reclaim intent durable before the node is
// told to reclaim. The ack then has a row to claim, so its volume events are
// applied exactly once even if the status response is retried.
func ensureReclaimForRevoke(ctx context.Context, item sandboxStatusItem, reason string) error {
	nodeID := strings.TrimSpace(item.HostID)
	if nodeID == "" {
		// Malformed/legacy report: tell the node to reclaim, but there is no
		// node-scoped claim to write. The ack will find no row and skip events.
		return nil
	}
	row := &models.NodePendingReclaim{
		NodeID:     nodeID,
		SandboxID:  item.SandboxID,
		OwnerEpoch: item.OwnerEpoch,
		Reason:     reason,
		Kind:       "sandbox",
		CreatedAt:  time.Now(),
	}
	if req, err := sandboxspec.Get(ctx, item.SandboxID); err == nil {
		row.Backend = strings.TrimSpace(req.Backend)
		row.VolumeIDs = sandboxspec.VolumeIDsJSON(req)
	}
	if row.Backend == "" || constants.IsJFSBackend(row.Backend) {
		row.RootfsName = fmt.Sprintf("sb-%s-rootfs-gen%d", item.SandboxID, item.OwnerEpoch)
	}
	return ownerreclaim.Record(ctx, row)
}

func lifecycleStateForRestart(state string) (string, bool) {
	switch state {
	case "Restarting", "restarting":
		return lifecycle.StateRestarting, true
	case "BackOff", "backoff":
		return lifecycle.StateBackOff, true
	case "GaveUp", "gaveup":
		return lifecycle.StateGaveUp, true
	case "Running", "running":
		return lifecycle.StateRunning, true
	default:
		return "", false
	}
}
