// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/gin-gonic/gin"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/ownerreclaim"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
)

const ownershipMaxItems = 1000

// RegisterInternalOwnershipRoutes mounts the node-facing ownership and
// evacuation routes. They sit outside HMAC for the same reason as the status
// report: Cubelet cannot sign them and both ends are on the internal network.
func RegisterInternalOwnershipRoutes(g *gin.RouterGroup) {
	g.POST("/internal/v1/sandbox-ownership/batch", handleOwnershipBatch)
	g.POST("/internal/v1/sandbox-ownership/ack", handleOwnershipAck)
	g.GET("/internal/v1/nodes/:node_id/sandboxes", handleNodeSandboxes)
	g.GET("/internal/v1/nodes/:node_id/sandboxes/summary", handleNodeSandboxesSummary)
	g.POST("/internal/v1/nodes/:node_id/sandboxes/destroy", handleNodeDestroySandboxes)
	g.POST("/internal/v1/nodes/:node_id/purge", handleNodePurge)
	g.POST("/internal/v1/nodes/:node_id/evacuate", handleNodeEvacuate)
}

type ownershipBatchItem struct {
	SandboxID  string `json:"sandbox_id"`
	OwnerEpoch int64  `json:"owner_epoch"`
}

type ownershipBatchRequest struct {
	NodeID string               `json:"node_id"`
	Items  []ownershipBatchItem `json:"items"`
}

type ownershipVerdict struct {
	SandboxID  string `json:"sandbox_id"`
	Verdict    string `json:"verdict"`
	Reason     string `json:"reason,omitempty"`
	OwnerEpoch int64  `json:"owner_epoch"`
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
	if len(body.Items) == 0 || len(body.Items) > ownershipMaxItems {
		c.JSON(http.StatusBadRequest, gin.H{"error": "items must contain 1 to 1000 entries"})
		return
	}
	nodeID := strings.TrimSpace(body.NodeID)
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	ids := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		if id := strings.TrimSpace(item.SandboxID); id != "" {
			ids = append(ids, id)
		}
	}
	reclaims, _ := ownerreclaim.ListByNodeAndSandboxes(ctx, nodeID, ids)
	statuses, _ := sandboxstatus.BatchGet(ctx, ids)
	placements, _ := sandboxspec.BatchGetPlacement(ctx, ids)

	out := ownershipBatchResponse{Items: make([]ownershipVerdict, 0, len(ids))}
	for _, item := range body.Items {
		id := strings.TrimSpace(item.SandboxID)
		if id == "" {
			continue
		}
		out.Items = append(out.Items, decideOwnershipFromState(
			nodeID, id, item.OwnerEpoch,
			reclaims[id], statuses[id], placements[id],
		))
	}
	c.JSON(http.StatusOK, out)
}

// decideOwnership applies the design's verdict table for a single sandbox.
func decideOwnership(ctx context.Context, nodeID, sandboxID string, epoch int64) ownershipVerdict {
	pending, _ := ownerreclaim.Get(ctx, nodeID, sandboxID)
	st, _ := sandboxstatus.Get(ctx, sandboxID)
	spec, _ := sandboxspec.GetPlacement(ctx, sandboxID)
	return decideOwnershipFromState(nodeID, sandboxID, epoch, pending, st, spec)
}

// decideOwnershipFromState decides from pre-fetched rows. Order matters: a
// pending reclaim row outranks the status row, which outranks the spec.
func decideOwnershipFromState(
	nodeID, sandboxID string,
	epoch int64,
	pending *models.NodePendingReclaim,
	st *models.SandboxStatus,
	spec sandboxspec.Placement,
) ownershipVerdict {
	v := ownershipVerdict{SandboxID: sandboxID, OwnerEpoch: epoch}
	if pending != nil {
		v.Verdict = "revoked"
		v.Reason = pending.Reason
		if v.Reason == "" {
			v.Reason = "moved"
		}
		return v
	}
	if st != nil {
		v.OwnerEpoch = st.OwnerEpoch
		if st.OwnerEpoch > epoch {
			v.Verdict, v.Reason = "revoked", "moved"
			return v
		}
		if host := strings.TrimSpace(st.HostID); host != "" && host != nodeID {
			v.Verdict, v.Reason = "revoked", "moved"
			return v
		}
	}
	if spec.Found {
		host := strings.TrimSpace(spec.HostID)
		if host == "" {
			host = strings.TrimSpace(spec.HostIP)
		}
		if host != "" && host != nodeID {
			v.Verdict, v.Reason = "revoked", "moved"
			return v
		}
		v.Verdict = "owned"
		return v
	}
	// No record: the node keeps the historical behaviour and counts it.
	if v.OwnerEpoch > 0 {
		v.Verdict = "owned"
		return v
	}
	v.Verdict = "unknown"
	return v
}

type ownershipAckVolumeEvent struct {
	VolumeID            string `json:"volume_id"`
	Referenced          int    `json:"referenced"`
	CreateReportClaimed bool   `json:"create_report_claimed,omitempty"`
}

type ownershipAckItem struct {
	SandboxID   string                    `json:"sandbox_id"`
	OwnerEpoch  int64                     `json:"owner_epoch"`
	Reason      string                    `json:"reason,omitempty"`
	VolumeEvent []ownershipAckVolumeEvent `json:"volume_events,omitempty"`
}

type ownershipAckRequest struct {
	NodeID string             `json:"node_id"`
	Items  []ownershipAckItem `json:"items"`
}

func handleOwnershipAck(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var body ownershipAckRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ownership ack"})
		return
	}
	nodeID := strings.TrimSpace(body.NodeID)
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	cleared := 0
	failed := 0
	for _, item := range body.Items {
		id := strings.TrimSpace(item.SandboxID)
		if id == "" {
			continue
		}
		// Volume 1→0 transitions were observed by the node's own destroy;
		// applying them here is what keeps the ref-count correct without the
		// control plane ever reaching the old node.
		applyVolumeEvents(ctx, item.VolumeEvent)
		if err := ownerreclaim.Ack(ctx, nodeID, id, item.OwnerEpoch); err != nil {
			failed++
			log.G(ctx).Warnf("ownership ack %s/%s: %v", nodeID, id, err)
			continue
		}
		cleared++
	}
	status := http.StatusOK
	if failed > 0 {
		status = http.StatusInternalServerError
	}
	c.JSON(status, gin.H{"cleared": cleared, "failed": failed})
}

func applyVolumeEvents(ctx context.Context, events []ownershipAckVolumeEvent) {
	if len(events) == 0 {
		return
	}
	converted := make([]refcount.Event, 0, len(events))
	for _, e := range events {
		converted = append(converted, refcount.Event{
			VolumeID:            e.VolumeID,
			Referenced:          e.Referenced,
			CreateReportClaimed: e.CreateReportClaimed,
		})
	}
	payload, err := json.Marshal(converted)
	if err != nil {
		log.G(ctx).Warnf("ownership ack: marshal volume events: %v", err)
		return
	}
	refcount.ApplyFromExtInfo(ctx, map[string][]byte{refcount.ExtInfoKey: payload})
}

// sandboxListView is one row of the node-sandbox inventory.
type sandboxListView struct {
	SandboxID     string `json:"sandbox_id"`
	Group         string `json:"group"`
	RestartPolicy string `json:"restart_policy,omitempty"`
	RestartState  string `json:"restart_state,omitempty"`
	Backend       string `json:"backend,omitempty"`
	OwnerEpoch    int64  `json:"owner_epoch,omitempty"`
	TemplateID    string `json:"template_id,omitempty"`
	Evacuable     bool   `json:"evacuable"`
	SkipReason    string `json:"skip_reason,omitempty"`
}

func handleNodeSandboxes(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	rows, err := sandboxspec.ListByHost(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	classes := sandbox.ClassifyNodeSandboxes(ctx, rows)
	items := make([]sandboxListView, 0, len(rows))
	summary := map[string]int{}
	for i, row := range rows {
		view := listViewFromClassification(row, classes[i])
		summary[view.Group]++
		items = append(items, view)
	}
	c.JSON(http.StatusOK, gin.H{
		"node_id":   nodeID,
		"sandboxes": items,
		"summary":   summary,
	})
}

func handleNodeSandboxesSummary(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	rows, err := sandboxspec.ListByHost(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	classes := sandbox.ClassifyNodeSandboxes(ctx, rows)
	summary := map[string]int{}
	for _, cls := range classes {
		summary[cls.Group]++
	}
	c.JSON(http.StatusOK, gin.H{"node_id": nodeID, "summary": summary, "total": len(rows)})
}

// nodeDestroyRequest selects sandboxes to destroy on a lost node.
type nodeDestroyRequest struct {
	SandboxIDs []string `json:"sandbox_ids"`
	Groups     []string `json:"groups"`
}

type nodeDestroyResult struct {
	SandboxID string `json:"sandbox_id"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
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
	if !sandbox.NodeLost(node) {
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
	wantGroups := map[string]bool{}
	for _, g := range body.Groups {
		if g = strings.TrimSpace(g); g != "" {
			wantGroups[g] = true
		}
	}
	var classes []sandbox.DispositionClassification
	if len(wantGroups) > 0 {
		classes = sandbox.ClassifyNodeSandboxes(ctx, rows)
	}
	selected := make([]string, 0, len(rows))
	for i, row := range rows {
		if len(wantIDs) > 0 && !wantIDs[row.SandboxID] {
			continue
		}
		if len(wantGroups) > 0 && !wantGroups[classes[i].Group] {
			continue
		}
		selected = append(selected, row.SandboxID)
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

// handleNodePurge releases everything a deleted lost node still holds:
// volume references recorded at destroy time and, finally, the pending rows.
func handleNodePurge(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}
	ctx := c.Request.Context()
	// Purge must not forget a sandbox that still exists on the lost node: the
	// control plane cannot free it, so record the residual and let the node's
	// ownership ack clear it.
	if node, ok := localcache.GetNode(nodeID); ok && node != nil && sandbox.NodeLost(node) {
		if err := destroyRemainingOnLostNode(ctx, nodeID, node); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	// Atomically claim and delete pending reclaim rows first so concurrent or
	// retried purges cannot decrement volume reference counts twice.
	rows, err := ownerreclaim.TakeByNode(ctx, nodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	seen := map[string]bool{}
	events := make([]ownershipAckVolumeEvent, 0, len(rows))
	rootfsNames := make([]string, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.RootfsName) != "" {
			rootfsNames = append(rootfsNames, row.RootfsName)
		}
		var ids []string
		if strings.TrimSpace(row.VolumeIDs) != "" {
			_ = json.Unmarshal([]byte(row.VolumeIDs), &ids)
		}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			events = append(events, ownershipAckVolumeEvent{VolumeID: id, Referenced: 0})
		}
	}
	applyVolumeEvents(ctx, events)
	if len(rootfsNames) > 0 {
		// Shared-namespace objects need a reachable jfs node. The node being
		// purged is gone by definition, so record what remains for an operator
		// instead of hiding it behind a successful status.
		log.G(ctx).Warnf("node purge %s: %d shared object name(s) left for manual cleanup: %v", nodeID, len(rootfsNames), rootfsNames)
	}
	c.JSON(http.StatusOK, gin.H{
		"node_id":             nodeID,
		"released_volumes":    len(events),
		"cleared_reclaims":    len(rows),
		"shared_objects_left": len(rootfsNames),
	})
}

// destroyRemainingOnLostNode runs the control-plane half for every sandbox the
// dead node still holds. The node itself is never contacted.
func destroyRemainingOnLostNode(ctx context.Context, nodeID string, node *node.Node) error {
	rows, err := sandboxspec.ListByHost(ctx, nodeID)
	if err != nil {
		return fmt.Errorf("list sandboxes on %s: %w", nodeID, err)
	}
	ep := cubelet.GetCubeletAddr(node.HostIP())
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	errs := make(chan error, len(rows))
	for _, row := range rows {
		id := row.SandboxID
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := task.DestroyNodeLostNow(ctx, id, nodeID, ep, uuid.NewString(), "node_lost"); err != nil {
				errs <- fmt.Errorf("destroy %s: %w", id, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		return err
	}
	return nil
}

func listViewFromClassification(row sandboxspec.SpecRow, cls sandbox.DispositionClassification) sandboxListView {
	return sandboxListView{
		SandboxID:     row.SandboxID,
		Group:         cls.Group,
		RestartPolicy: cls.RestartPolicy,
		RestartState:  cls.RestartState,
		Backend:       cls.Backend,
		OwnerEpoch:    cls.OwnerEpoch,
		TemplateID:    row.TemplateID,
		Evacuable:     cls.Evacuable,
		SkipReason:    cls.SkipReason,
	}
}

func classifySandbox(ctx context.Context, row sandboxspec.SpecRow) sandboxListView {
	return listViewFromClassification(row, sandbox.ClassifyNodeSandbox(ctx, row))
}

type nodeEvacuateRequest struct {
	SandboxIDs    []string `json:"sandbox_ids"`
	TargetNodeIDs []string `json:"target_node_ids"`
	DryRun        bool     `json:"dry_run"`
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
	ctx := c.Request.Context()
	if src, ok := localcache.GetNode(nodeID); ok && src != nil && !sandbox.NodeLost(src) && !body.DryRun {
		// The operator must have marked the node down first. Refusing an
		// evacuation of a live node is what prevents two writers on one disk.
		c.JSON(http.StatusConflict, gin.H{
			"error": "source node is not marked down/lost; mark it down before evacuating",
		})
		return
	}
	result, err := sandbox.EvacuateNode(ctx, sandbox.EvacuateOptions{
		SourceNodeID:  nodeID,
		SandboxIDs:    body.SandboxIDs,
		TargetNodeIDs: body.TargetNodeIDs,
		DryRun:        body.DryRun,
	})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}
