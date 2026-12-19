// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	protoerrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

const ownershipMaxItems = 1000

var (
	listNodeSandboxesFn              = sandbox.ListSandboxWithFailOnError
	countSnapshotRuntimeRefsByNodeFn = templatecenter.CountActiveSnapshotRuntimeRefsByNode
	countUploadingSnapshotsByNodeFn  = templatecenter.CountUploadingSnapshotsByNode
	getStorageMetricsFn              = cubelet.GetStorageMetrics
	releaseSnapshotRuntimeRefsFn     = templatecenter.ReleaseSnapshotRuntimeRefsByNode
	cleanupDeletedNodeFn             = templatecenter.CleanupDeletedNode
	getAuthoritativeNodeFn           = nodemeta.GetAuthoritativeNode
	evacuateNodeFn                   = sandbox.EvacuateNode
)

// RegisterInternalOwnershipRoutes mounts the internal ownership, evacuation
// and node-deletion routes. They sit outside HMAC because they are internal
// network endpoints reached by Cubelet and CubeOps; the node deletion routes
// are called by CubeOps only.
func RegisterInternalOwnershipRoutes(g *gin.RouterGroup) {
	g.POST("/internal/v1/sandbox-ownership/batch", handleOwnershipBatch)
	g.POST("/internal/v1/nodes/:node_id/sandboxes/destroy", handleNodeDestroySandboxes)
	g.POST("/internal/v1/nodes/:node_id/evacuate", handleNodeEvacuate)
	g.GET("/internal/v1/nodes/:node_id/delete-check", handleNodeDeleteCheck)
	g.POST("/internal/v1/nodes/:node_id/cleanup", handleNodeCleanup)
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
	ctx := c.Request.Context()
	n, ok, err := getAuthoritativeNodeFn(ctx, nodeID)
	if err != nil {
		log.G(ctx).Warnf("destroy-sandboxes: authoritative node lookup failed: node=%s: %v", nodeID, err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": fmt.Sprintf("failed to verify node disposition: %v", err)})
		return
	}
	if !ok || n == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node is not registered"})
		return
	}
	if !n.IsMarkedDown() {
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
	results, err := destroyNodeSandboxesForNode(ctx, nodeID, n.HostIP(), body)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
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

// destroyNodeSandboxesForNode destroys the selected sandboxes attributed to
// nodeID without contacting the node and releases unreferenced node volumes.
func destroyNodeSandboxesForNode(ctx context.Context, nodeID, hostIP string, body nodeDestroyRequest) ([]nodeDestroyResult, error) {
	rows, err := sandboxspec.ListByHost(ctx, nodeID)
	if err != nil {
		return nil, err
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
	ep := cubelet.GetCubeletAddr(hostIP)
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
	return results, nil
}

type nodeDeleteCheckResult struct {
	NodeID              string `json:"node_id"`
	CanDelete           bool   `json:"can_delete"`
	LiveSandboxes       int    `json:"live_sandboxes"`
	SandboxSpecs        int    `json:"sandbox_specs"`
	PauseSnapshots      int    `json:"pause_snapshots"`
	SnapshotRuntimeRefs int64  `json:"snapshot_runtime_refs"`
	UploadingSnapshots  int64  `json:"uploading_snapshots"`
	JFSStagingBlocks    uint64 `json:"jfs_staging_blocks"`
	LiveCheckSkipped    bool   `json:"live_check_skipped,omitempty"`
}

// handleNodeDeleteCheck reports whether a node is free of sandbox state so
// CubeOps can gate node deletion with an actionable breakdown. Control-plane
// checks always run; an unreachable Cubelet skips only the live checks.
func handleNodeDeleteCheck(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	checkLive := !strings.EqualFold(strings.TrimSpace(c.Query("check_live")), "false")
	result := nodeDeleteCheckResult{NodeID: nodeID}
	pauses, err := pausesnap.List(ctx, pausesnap.ListOptions{HostID: nodeID})
	if err != nil && !errors.Is(err, pausesnap.ErrNotReady) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result.PauseSnapshots = len(pauses)
	pausedIDs := make(map[string]struct{}, len(pauses))
	for _, rec := range pauses {
		if rec != nil && rec.SandboxID != "" {
			pausedIDs[rec.SandboxID] = struct{}{}
		}
	}
	specs, err := sandboxspec.ListByHost(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result.SandboxSpecs = len(specs)
	refs, err := countSnapshotRuntimeRefsByNodeFn(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result.SnapshotRuntimeRefs = refs
	uploading, err := countUploadingSnapshotsByNodeFn(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result.UploadingSnapshots = uploading
	if checkLive {
		rsp := listNodeSandboxesFn(ctx, &sandboxtypes.ListCubeSandboxReq{
			RequestID:         uuid.NewString(),
			HostID:            nodeID,
			InstanceType:      cubebox.InstanceType_cubebox.String(),
			SkipPauseBindings: true,
		})
		if rsp == nil || rsp.Ret == nil || rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			result.LiveCheckSkipped = true
		} else {
			for _, item := range rsp.Data {
				if item == nil {
					continue
				}
				if item.Status == int32(cubebox.ContainerState_CONTAINER_PAUSED) {
					if _, recorded := pausedIDs[item.SandboxID]; recorded {
						continue
					}
				}
				result.LiveSandboxes++
			}
			result.JFSStagingBlocks = readNodeJFSStagingBlocks(ctx, nodeID)
		}
	}
	result.CanDelete = result.LiveSandboxes == 0 && result.SandboxSpecs == 0 &&
		result.PauseSnapshots == 0 && result.SnapshotRuntimeRefs == 0 &&
		result.UploadingSnapshots == 0 && result.JFSStagingBlocks == 0
	c.JSON(http.StatusOK, result)
}

func readNodeJFSStagingBlocks(ctx context.Context, nodeID string) uint64 {
	n, ok := localcache.GetNode(nodeID)
	if !ok || n == nil || strings.TrimSpace(n.HostIP()) == "" {
		return 0
	}
	metricsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rsp, err := getStorageMetricsFn(metricsCtx, cubelet.GetCubeletAddr(n.HostIP()), &cubebox.GetStorageMetricsRequest{
		RequestID: uuid.NewString(),
	})
	if err != nil {
		log.G(ctx).Warnf("delete-check: get storage metrics failed: node=%s: %v", nodeID, err)
		return 0
	}
	if rsp == nil || rsp.Ret == nil || rsp.Ret.RetCode != protoerrorcode.ErrorCode_Success {
		return 0
	}
	return rsp.Metrics["jfs_staging_blocks"]
}

type nodeCleanupRequest struct {
	HostIP string `json:"host_ip"`
	Force  bool   `json:"force"`
}

// handleNodeCleanup removes a deleted node's control-plane metadata. It is
// idempotent and does not require the node to still be in localcache, but it
// refuses to clean a node that is still active and schedulable.
func handleNodeCleanup(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	if n, ok := localcache.GetNode(nodeID); ok && n != nil &&
		!n.IsMarkedDown() && n.SchedulingAllowed() {
		c.JSON(http.StatusConflict, gin.H{"error": "refusing cleanup of an active schedulable node"})
		return
	}
	var body nodeCleanupRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cleanup body"})
			return
		}
	}
	ctx := c.Request.Context()
	hostIP := strings.TrimSpace(body.HostIP)
	if hostIP == "" {
		if n, ok := localcache.GetNode(nodeID); ok && n != nil {
			hostIP = n.HostIP()
		}
	}
	forceDestroyed := 0
	forcePauseDeleted := 0
	if body.Force {
		results, err := destroyNodeSandboxesForNode(ctx, nodeID, hostIP, nodeDestroyRequest{})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		failed := make([]string, 0)
		for _, r := range results {
			if r.OK {
				forceDestroyed++
				continue
			}
			failed = append(failed, r.SandboxID)
		}
		if len(failed) > 0 {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":            fmt.Sprintf("force cleanup failed for %d sandbox(es)", len(failed)),
				"failed_sandboxes": failed,
			})
			return
		}
		// Remove pause bindings with no sandbox spec (orphans) or leftovers;
		// a failure must keep the node-deletion cleanup retryable.
		pauses, err := pausesnap.List(ctx, pausesnap.ListOptions{HostID: nodeID})
		if err != nil && !errors.Is(err, pausesnap.ErrNotReady) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for _, rec := range pauses {
			if rec == nil || strings.TrimSpace(rec.SnapshotID) == "" {
				continue
			}
			lostIP := hostIP
			if lostIP == "" {
				lostIP = rec.NodeIP
			}
			if pausesnap.IsResumingOnLiveTarget(rec, nodeID, lostIP) {
				continue
			}
			if err := pausesnap.DeleteForLostNode(ctx, rec.SnapshotID); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			forcePauseDeleted++
		}
		if _, err := releaseSnapshotRuntimeRefsFn(ctx, nodeID, "node force-deleted"); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	result, err := cleanupDeletedNodeFn(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result.ForceSandboxesDestroyed = forceDestroyed
	result.ForcePauseBindingsDeleted = forcePauseDeleted
	localcache.PublishNodeDeleted(ctx, nodeID, hostIP)
	c.JSON(http.StatusOK, result)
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
	var src *node.Node
	if !body.DryRun {
		var ok bool
		var err error
		src, ok, err = getAuthoritativeNodeFn(c.Request.Context(), nodeID)
		if err != nil {
			log.G(c.Request.Context()).Warnf("evacuate: authoritative node lookup failed: node=%s: %v", nodeID, err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": fmt.Sprintf("failed to verify source node disposition: %v", err)})
			return
		}
		if !ok || src == nil || !src.IsMarkedDown() {
			// Refusing an evacuation whose source is not known-lost prevents two
			// writers on one disk when the control plane's view is stale.
			c.JSON(http.StatusConflict, gin.H{
				"error": "source node is not marked down/lost; mark it down before evacuating",
			})
			return
		}
	}
	// A long evacuation must not be cancelled by a client/gateway disconnect;
	// it is idempotent and the result is logged by the caller's audit trail.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 30*time.Minute)
	defer cancel()
	result, err := evacuateNodeFn(ctx, sandbox.EvacuateOptions{
		SourceNodeID: nodeID,
		SourceNode:   src,
		SandboxIDs:   body.SandboxIDs,
		DryRun:       body.DryRun,
	})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}
