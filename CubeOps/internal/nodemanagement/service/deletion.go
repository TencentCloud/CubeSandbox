// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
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

const (
	nodeCleanupAttempts = 3
	nodeCleanupBackoff  = 500 * time.Millisecond
)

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
		checkLive := true
		markedDown := strings.EqualFold(strings.TrimSpace(labels[model.LabelDisposition]), DispositionStateDown)
		if !before.Healthy {
			if !markedDown {
				logging.G(ctx).Warnf("nodemgmt: delete refused for unhealthy node not marked down: node=%s", nodeID)
				return nil, fmt.Errorf("%w: node %s is unreachable and not marked down; restore Cubelet connectivity, or run mark-down and clean up sandboxes first, or retry with force=true", ErrSandboxCheckFailed, nodeID)
			}
			checkLive = false
		}
		if client != nil {
			check, err := client.CheckNodeDelete(ctx, nodeID, checkLive)
			if err != nil {
				logging.G(ctx).Warnf("nodemgmt: delete check failed: node=%s: %v", nodeID, err)
				return nil, fmt.Errorf("%w: %v; restore CubeMaster connectivity and retry, or retry with force=true", ErrSandboxCheckFailed, err)
			}
			if !check.CanDelete {
				return nil, fmt.Errorf("%w (live=%d, specs=%d, paused=%d, snapshot_refs=%d); clean them up first and retry, or use --force to bypass the check",
					ErrNodeHasSandboxes, check.LiveSandboxes, check.SandboxSpecs, check.PauseSnapshots, check.SnapshotRuntimeRefs)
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
		summary, err := cleanupDeletedNodeWithRetry(ctx, client, nodeID, nodeIP, force)
		if err != nil {
			detail += " cleanup=failed"
			if recErr := svc.recordOperation(ctx, nodeID, model.OpDelete, "internal", truncateOperationDetail(detail)); recErr != nil {
				logging.G(ctx).Warnf("nodemgmt: delete record operation failed: node=%s: %v", nodeID, recErr)
			}
			logging.G(ctx).Errorf("nodemgmt: CubeMaster cleanup failed after node removal from CubeOps: node=%s: %v", nodeID, err)
			return before, fmt.Errorf("%w: node %s was removed from CubeOps but CubeMaster cleanup failed: %v; retry CubeMaster internal API POST /internal/v1/nodes/%s/cleanup (force=%t)",
				ErrNodeCleanupFailed, nodeID, err, nodeID, force)
		}
		detail += fmt.Sprintf(" cleanup=ok replicas=%d templates=%d placements=%d jobs=%d snapshots=%d force_sandboxes=%d",
			summary.ReplicasDeleted, summary.TemplatesRefreshed, summary.PlacementsDeleted,
			summary.JobsFailed, summary.LocalSnapshotsFailed, summary.ForceSandboxesDestroyed)
		logging.G(ctx).Infof("nodemgmt: CubeMaster node cleanup done: node=%s replicas=%d templates=%d placements=%d jobs=%d snapshots=%d force_sandboxes=%d",
			nodeID, summary.ReplicasDeleted, summary.TemplatesRefreshed, summary.PlacementsDeleted,
			summary.JobsFailed, summary.LocalSnapshotsFailed, summary.ForceSandboxesDestroyed)
	}
	if err := svc.recordOperation(ctx, nodeID, model.OpDelete, "internal", truncateOperationDetail(detail)); err != nil {
		logging.G(ctx).Warnf("nodemgmt: delete record operation failed: node=%s: %v", nodeID, err)
	}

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

func schedulingDisabledFromLabels(labels map[string]string) bool {
	return labels[model.LabelSchedulingDisabled] == model.LabelSchedulingDisabledValue
}

var defaultLifecycleClient NodeLifecycleClient

func (svc *NodeService) SetNodeLifecycleClient(client NodeLifecycleClient) {
	svc.lifecycleClientFn = client
}

func (svc *NodeService) lifecycleClient() NodeLifecycleClient {
	if svc.lifecycleClientFn != nil {
		return svc.lifecycleClientFn
	}
	return defaultLifecycleClient
}
