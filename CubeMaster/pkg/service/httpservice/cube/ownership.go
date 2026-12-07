// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
)

const ownershipMaxItems = 1000

// RegisterInternalOwnershipRoutes mounts the node-facing ownership and
// evacuation routes. They sit outside HMAC for the same reason as the status
// report: Cubelet cannot sign them and both ends are on the internal network.
func RegisterInternalOwnershipRoutes(g *gin.RouterGroup) {
	g.POST("/internal/v1/sandbox-ownership/batch", handleOwnershipBatch)
	g.POST("/internal/v1/nodes/:node_id/sandboxes/destroy", handleNodeDestroySandboxes)
	g.POST("/internal/v1/nodes/:node_id/evacuate", handleNodeEvacuate)
}

type ownershipBatchRequest struct {
	NodeID     string   `json:"node_id"`
	SandboxIDs []string `json:"sandbox_ids"`
}

type ownershipVerdict struct {
	SandboxID string `json:"sandbox_id"`
	Verdict   string `json:"verdict"`
	Reason    string `json:"reason,omitempty"`
}

type ownershipBatchResponse struct {
	Items []ownershipVerdict `json:"items"`
}

func handleOwnershipBatch(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var body ownershipBatchRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ownership batch"})
		return
	}
	if len(body.SandboxIDs) == 0 || len(body.SandboxIDs) > ownershipMaxItems {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sandbox_ids must contain 1 to 1000 entries"})
		return
	}
	nodeID := strings.TrimSpace(body.NodeID)
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	ids := make([]string, 0, len(body.SandboxIDs))
	for _, id := range body.SandboxIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	statuses, err := sandboxstatus.BatchGetUnscoped(ctx, ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load sandbox status"})
		return
	}
	placements, err := sandboxspec.BatchGetPlacement(ctx, ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load sandbox placement"})
		return
	}

	out := ownershipBatchResponse{Items: make([]ownershipVerdict, 0, len(ids))}
	for _, id := range ids {
		out.Items = append(out.Items, decideOwnershipFromState(
			nodeID, id, statuses[id], placements[id],
		))
	}
	c.JSON(http.StatusOK, out)
}

// decideOwnershipFromState revokes when the spec or status names another host,
// or the status row is a tombstone. Everything else stays owned.
func decideOwnershipFromState(nodeID, sandboxID string, st *models.SandboxStatus, spec sandboxspec.Placement) ownershipVerdict {
	v := ownershipVerdict{SandboxID: sandboxID}
	if spec.Found {
		host := strings.TrimSpace(spec.HostID)
		if host == "" {
			host = strings.TrimSpace(spec.HostIP)
		}
		if host != "" && host != nodeID {
			v.Verdict, v.Reason = "revoked", "moved"
			return v
		}
	}
	if st != nil && st.DeletedAt.Valid {
		v.Verdict, v.Reason = "revoked", "deleted"
		return v
	}
	if st != nil {
		if host := strings.TrimSpace(st.HostID); host != "" && host != nodeID {
			v.Verdict, v.Reason = "revoked", "moved"
			return v
		}
	}
	v.Verdict = "owned"
	return v
}

type nodeDestroyRequest struct {
	SandboxIDs []string `json:"sandbox_ids"`
}

type nodeDestroyResult struct {
	SandboxID string `json:"sandbox_id"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// nodeLostVolumeCandidates returns plugin volumes for successfully destroyed
// sandboxes, excluding READY and already-released pauses; a missing spec aborts.
func nodeLostVolumeCandidates(selected []string, pauses map[string]*pausesnap.Record, reqs map[string]*sandboxtypes.CreateCubeSandboxReq) (map[string][]string, bool) {
	out := make(map[string][]string, len(selected))
	for _, id := range selected {
		req := reqs[id]
		if req == nil {
			return nil, false
		}
		vols := sandboxspec.VolumeIDs(req)
		if rec := pauses[id]; rec != nil {
			switch strings.ToUpper(strings.TrimSpace(rec.Status)) {
			case pausesnap.StatusReady:
				continue
			case pausesnap.StatusFailed:
				released := make(map[string]struct{}, len(rec.PluginVolumeIDs))
				for _, vol := range rec.PluginVolumeIDs {
					released[vol] = struct{}{}
				}
				kept := vols[:0]
				for _, vol := range vols {
					if _, skip := released[vol]; !skip {
						kept = append(kept, vol)
					}
				}
				vols = kept
			}
		}
		out[id] = vols
	}
	return out, true
}

// handleNodeDestroySandboxes destroys sandboxes that live on a lost node
// without calling the node. It is intentionally not gated on Cubelet
// capability: the disposition label is the only precondition.
func handleNodeDestroySandboxes(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	node, ok := localcache.GetNode(nodeID)
	if !ok || node == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node is not registered"})
		return
	}
	if !node.IsMarkedDown() {
		c.JSON(http.StatusConflict, gin.H{"error": "node is not marked down/lost"})
		return
	}
	var body nodeDestroyRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid destroy body"})
			return
		}
	}
	ctx := c.Request.Context()
	rows, err := sandboxspec.ListByHost(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	wantIDs := map[string]bool{}
	for _, id := range body.SandboxIDs {
		if id = strings.TrimSpace(id); id != "" {
			wantIDs[id] = true
		}
	}
	selected := make([]string, 0, len(rows))
	allIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		allIDs = append(allIDs, row.SandboxID)
		if len(wantIDs) > 0 && !wantIDs[row.SandboxID] {
			continue
		}
		selected = append(selected, row.SandboxID)
	}

	// Volume refs are node-level; read pause bindings before the task deletes them.
	pauseRecords, pauseErr := pausesnap.ListBySandboxes(ctx, allIDs)
	ignoredSandboxIDs, ignoredVolumes := pausesnap.VolumeReleaseIgnores(pauseRecords)

	var volumesBySandbox map[string][]string
	releaseOK := pauseErr == nil
	if releaseOK && len(selected) > 0 {
		reqs, reqErr := sandboxspec.GetMany(ctx, selected)
		if reqErr != nil {
			releaseOK = false
		} else {
			volumesBySandbox, releaseOK = nodeLostVolumeCandidates(selected, pauseRecords, reqs)
		}
	}

	results := make([]nodeDestroyResult, len(selected))
	ep := cubelet.GetCubeletAddr(node.HostIP())
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i, id := range selected {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, id string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := task.DestroyNodeLostNow(ctx, id, nodeID, ep, uuid.NewString(), "node_lost"); err != nil {
				results[i] = nodeDestroyResult{SandboxID: id, Error: err.Error()}
				return
			}
			results[i] = nodeDestroyResult{SandboxID: id, OK: true}
		}(i, id)
	}
	wg.Wait()
	if releaseOK {
		candidateSet := make(map[string]struct{})
		for i, id := range selected {
			if !results[i].OK {
				continue
			}
			for _, vol := range volumesBySandbox[id] {
				candidateSet[vol] = struct{}{}
			}
		}
		if len(candidateSet) > 0 {
			candidates := make([]string, 0, len(candidateSet))
			for id := range candidateSet {
				candidates = append(candidates, id)
			}
			sort.Strings(candidates)
			task.ReleaseUnreferencedNodeVolumes(context.WithoutCancel(ctx), nodeID, candidates, ignoredSandboxIDs, ignoredVolumes)
		}
	}
	succeeded := 0
	for _, r := range results {
		if r.OK {
			succeeded++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"node_id":   nodeID,
		"results":   results,
		"succeeded": succeeded,
		"failed":    len(results) - succeeded,
	})
}

type nodeEvacuateRequest struct {
	SandboxIDs []string `json:"sandbox_ids"`
	DryRun     bool     `json:"dry_run"`
}

func handleNodeEvacuate(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	var body nodeEvacuateRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid evacuation body"})
			return
		}
	}
	// A long evacuation must not be cancelled by a client/gateway disconnect;
	// it is idempotent and the result is logged by the caller's audit trail.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 30*time.Minute)
	defer cancel()
	src, ok := localcache.GetNode(nodeID)
	if !body.DryRun {
		if !ok || src == nil || !src.IsMarkedDown() {
			// Refusing an evacuation whose source is not known-lost prevents two
			// writers on one disk when the control plane's view is stale.
			c.JSON(http.StatusConflict, gin.H{
				"error": "source node is not marked down/lost; mark it down before evacuating",
			})
			return
		}
	}
	result, err := sandbox.EvacuateNode(ctx, sandbox.EvacuateOptions{
		SourceNodeID: nodeID,
		SandboxIDs:   body.SandboxIDs,
		DryRun:       body.DryRun,
	})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}
