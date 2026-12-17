// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/cubemaster"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/nodemetric"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// Sentinel errors for node deletion; the handler maps them to HTTP status
// codes via errors.Is.
var (
	ErrNodeNotIsolated    = errors.New("node must be isolated before deletion")
	ErrNodeNotFound       = errors.New("node not found")
	ErrNodeHasSandboxes   = errors.New("node still has sandboxes")
	ErrSandboxCheckFailed = errors.New("verify node sandboxes failed")
	ErrNodeCleanupFailed  = errors.New("CubeMaster node cleanup failed")
)

// NodeLifecycleClient is CubeMaster's node deletion check and cleanup surface.
type NodeLifecycleClient interface {
	CheckNodeDelete(ctx context.Context, nodeID string, checkLive bool) (*cubemaster.NodeDeleteCheckResult, error)
	CleanupDeletedNode(ctx context.Context, nodeID, hostIP string, force bool) (*cubemaster.NodeCleanupResult, error)
}

// NodeDeleteCheckView is the read-only preflight for deleting one node.
type NodeDeleteCheckView struct {
	NodeID              string `json:"node_id"`
	Isolated            bool   `json:"isolated"`
	CanDelete           bool   `json:"can_delete"`
	LiveSandboxes       int    `json:"live_sandboxes"`
	SandboxSpecs        int    `json:"sandbox_specs"`
	PauseSnapshots      int    `json:"pause_snapshots"`
	SnapshotRuntimeRefs int64  `json:"snapshot_runtime_refs"`
	UploadingSnapshots  int64  `json:"uploading_snapshots"`
	JFSStagingBlocks    uint64 `json:"jfs_staging_blocks"`
	LiveCheckSkipped    bool   `json:"live_check_skipped,omitempty"`
}

const (
	nodeCleanupAttempts = 3
	nodeCleanupBackoff  = 500 * time.Millisecond
)

// CheckDeleteNode reports whether nodeID can be deleted without changing any
// state. It uses the same CubeMaster check and live-probe semantics as
// DeleteNode.
func (svc *NodeService) CheckDeleteNode(ctx context.Context, nodeID string) (*NodeDeleteCheckView, error) {
	if nodeID == "" {
		return nil, ErrNodeIDRequired
	}
	reg, err := svc.store.GetRegistration(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		logging.G(ctx).Errorf("nodemgmt: delete-check get registration failed: node=%s: %v", nodeID, err)
		return nil, err
	}
	labels, err := store.ParseLabelsJSON(reg.LabelsJSON)
	if err != nil {
		logging.G(ctx).Errorf("nodemgmt: delete-check labels corrupt: node=%s: %v", nodeID, err)
		return nil, fmt.Errorf("%w: %v", ErrLabelsJSONCorrupt, err)
	}
	before, err := svc.getNodeFromRedisOrDB(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		return nil, err
	}
	client := svc.lifecycleClient()
	if client == nil {
		return nil, fmt.Errorf("%w: CubeMaster lifecycle client is not configured", ErrSandboxCheckFailed)
	}
	markedDown := strings.EqualFold(strings.TrimSpace(labels[model.LabelDisposition]), DispositionStateDown)
	check, err := client.CheckNodeDelete(ctx, nodeID, before.Healthy && !markedDown)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSandboxCheckFailed, err)
	}
	isolated := schedulingDisabledFromLabels(labels)
	return &NodeDeleteCheckView{
		NodeID:              nodeID,
		Isolated:            isolated,
		CanDelete:           isolated && check.CanDelete,
		LiveSandboxes:       check.LiveSandboxes,
		SandboxSpecs:        check.SandboxSpecs,
		PauseSnapshots:      check.PauseSnapshots,
		SnapshotRuntimeRefs: check.SnapshotRuntimeRefs,
		UploadingSnapshots:  check.UploadingSnapshots,
		JFSStagingBlocks:    check.JFSStagingBlocks,
		LiveCheckSkipped:    check.LiveCheckSkipped,
	}, nil
}

// DeleteNode removes the node's control-plane metadata. The node must be
// isolated and — unless force — pass CubeMaster's delete check. CubeMaster is
// then asked to remove template replicas, artifact placements and caches.
func (svc *NodeService) DeleteNode(ctx context.Context, nodeID string, force bool) (*model.NodeSnapshot, error) {
	if nodeID == "" {
		return nil, ErrNodeIDRequired
	}

	reg, err := svc.store.GetRegistration(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		logging.G(ctx).Errorf("nodemgmt: delete get registration failed: node=%s: %v", nodeID, err)
		return nil, err
	}
	labels, err := store.ParseLabelsJSON(reg.LabelsJSON)
	if err != nil {
		logging.G(ctx).Errorf("nodemgmt: delete labels corrupt: node=%s: %v", nodeID, err)
		return nil, fmt.Errorf("%w: %v", ErrLabelsJSONCorrupt, err)
	}
	if !schedulingDisabledFromLabels(labels) {
		return nil, ErrNodeNotIsolated
	}

	before, err := svc.getNodeFromRedisOrDB(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		return nil, err
	}
	nodeIP := strings.TrimSpace(reg.HostIP)
	if nodeIP == "" {
		nodeIP = strings.TrimSpace(before.HostIP)
	}

	client := svc.lifecycleClient()
	if !force {
		markedDown := strings.EqualFold(strings.TrimSpace(labels[model.LabelDisposition]), DispositionStateDown)
		// Healthy nodes run both the live Cubelet scan and control-plane checks.
		// Already-stopped/unreachable (or marked-down) nodes skip the live scan
		// and are still gated by control-plane sandbox/pause/snapshot-ref counts.
		checkLive := before.Healthy && !markedDown
		if client != nil {
			check, err := client.CheckNodeDelete(ctx, nodeID, checkLive)
			if err != nil {
				logging.G(ctx).Warnf("nodemgmt: delete check failed: node=%s: %v", nodeID, err)
				return nil, fmt.Errorf("%w: %v; restore CubeMaster connectivity and retry, or retry with force=true", ErrSandboxCheckFailed, err)
			}
			if !check.CanDelete {
				return nil, fmt.Errorf("%w (live=%d, specs=%d, paused=%d, snapshot_refs=%d, uploading_snapshots=%d, jfs_staging_blocks=%d); clean them up first and retry, or use --force to bypass the check",
					ErrNodeHasSandboxes, check.LiveSandboxes, check.SandboxSpecs, check.PauseSnapshots, check.SnapshotRuntimeRefs, check.UploadingSnapshots, check.JFSStagingBlocks)
			}
		}
	} else {
		logging.G(ctx).Warnf("nodemgmt: force deleting node without delete-check verification: node=%s", nodeID)
	}

	if err := svc.store.DeleteNode(ctx, nodeID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		logging.G(ctx).Errorf("nodemgmt: delete store failed: node=%s: %v", nodeID, err)
		return nil, err
	}

	nodemetric.DeleteNodeSnapshot(nodeID)
	if err := nodemetric.DeleteNodeMetric(nodeID); err != nil {
		logging.G(ctx).Warnf("nodemgmt: delete node metric failed: node=%s: %v", nodeID, err)
	}

	detail := "force=false"
	if force {
		detail = "force=true"
	}
	if client != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		summary, err := cleanupDeletedNodeWithRetry(cleanupCtx, client, nodeID, nodeIP, force)
		cleanupCancel()
		if err != nil {
			detail += " cleanup=failed"
			svc.recordDeleteOperation(ctx, nodeID, detail)
			logging.G(ctx).Errorf("nodemgmt: CubeMaster cleanup failed after node removal from CubeOps: node=%s: %v", nodeID, err)
			body := cleanupRetryBody(nodeIP, force)
			return before, fmt.Errorf("%w: node %s was removed from CubeOps but CubeMaster cleanup failed: %v; retry CubeMaster internal API POST /internal/v1/nodes/%s/cleanup with body %s",
				ErrNodeCleanupFailed, nodeID, err, nodeID, body)
		}
		detail += fmt.Sprintf(" cleanup=ok replicas=%d templates=%d placements=%d jobs=%d snapshots=%d force_sandboxes=%d force_pause_bindings=%d",
			summary.ReplicasDeleted, summary.TemplatesRefreshed, summary.PlacementsDeleted,
			summary.JobsFailed, summary.LocalSnapshotsFailed, summary.ForceSandboxesDestroyed,
			summary.ForcePauseBindingsDeleted)
		logging.G(ctx).Infof("nodemgmt: CubeMaster node cleanup done: node=%s replicas=%d templates=%d placements=%d jobs=%d snapshots=%d force_sandboxes=%d force_pause_bindings=%d",
			nodeID, summary.ReplicasDeleted, summary.TemplatesRefreshed, summary.PlacementsDeleted,
			summary.JobsFailed, summary.LocalSnapshotsFailed, summary.ForceSandboxesDestroyed,
			summary.ForcePauseBindingsDeleted)
	}
	svc.recordDeleteOperation(ctx, nodeID, detail)

	logging.G(ctx).Infof("nodemgmt: node deleted: node=%s force=%t", nodeID, force)
	return before, nil
}

func cleanupDeletedNodeWithRetry(ctx context.Context, client NodeLifecycleClient, nodeID, nodeIP string, force bool) (*cubemaster.NodeCleanupResult, error) {
	var lastErr error
	for attempt := 1; attempt <= nodeCleanupAttempts; attempt++ {
		summary, err := client.CleanupDeletedNode(ctx, nodeID, nodeIP, force)
		if err == nil {
			return summary, nil
		}
		lastErr = err
		if attempt == nodeCleanupAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(nodeCleanupBackoff):
		}
	}
	return nil, lastErr
}

func (svc *NodeService) recordDeleteOperation(ctx context.Context, nodeID, detail string) {
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := svc.recordOperation(opCtx, nodeID, model.OpDelete, "internal", truncateOperationDetail(detail)); err != nil {
		logging.G(ctx).Warnf("nodemgmt: delete record operation failed: node=%s: %v", nodeID, err)
	}
}

func cleanupRetryBody(nodeIP string, force bool) string {
	raw, err := json.Marshal(struct {
		HostIP string `json:"host_ip"`
		Force  bool   `json:"force"`
	}{HostIP: nodeIP, Force: force})
	if err != nil {
		return fmt.Sprintf(`{"host_ip":%q,"force":%t}`, nodeIP, force)
	}
	return string(raw)
}

func schedulingDisabledFromLabels(labels map[string]string) bool {
	return labels[model.LabelSchedulingDisabled] == model.LabelSchedulingDisabledValue
}

func (svc *NodeService) SetNodeLifecycleClient(client NodeLifecycleClient) {
	svc.lifecycleClientFn = client
}

func (svc *NodeService) lifecycleClient() NodeLifecycleClient {
	return svc.lifecycleClientFn
}
