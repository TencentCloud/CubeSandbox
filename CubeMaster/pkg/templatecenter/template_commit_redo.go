// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func isCommittedTemplateDefinition(def *models.TemplateDefinition) bool {
	return def != nil && strings.TrimSpace(def.OriginSandboxID) != ""
}

func decodeDefinitionCreateRequest(def *models.TemplateDefinition) *types.CreateCubeSandboxReq {
	if def == nil || strings.TrimSpace(def.RequestJSON) == "" {
		return nil
	}
	var req types.CreateCubeSandboxReq
	if err := json.Unmarshal([]byte(def.RequestJSON), &req); err != nil {
		return nil
	}
	return &req
}

func commitBackendFromDefinition(def *models.TemplateDefinition) (string, error) {
	raw := ""
	if def != nil {
		raw = strings.TrimSpace(def.StorageBackend)
		if raw == "" {
			if stored := decodeDefinitionCreateRequest(def); stored != nil {
				raw = storageBackendFromCreate(stored)
			}
		}
	}
	return constants.NormalizeSnapshotBackend(raw)
}

func templateStoredDistributionScope(def *models.TemplateDefinition) []string {
	stored := decodeDefinitionCreateRequest(def)
	if stored == nil || len(stored.DistributionScope) == 0 {
		return nil
	}
	return append([]string(nil), stored.DistributionScope...)
}

func commitBaseArtifactIDFromDefinition(def *models.TemplateDefinition) string {
	return rootfsArtifactIDFromCreateRequest(decodeDefinitionCreateRequest(def))
}

func missingCommitBaseArtifactNodes(ctx context.Context, artifactID string, targets []*node.Node) []*node.Node {
	if !isReady() || strings.TrimSpace(artifactID) == "" || len(targets) == 0 {
		return nil
	}
	placements, err := listArtifactNodePlacements(ctx, artifactID)
	if err != nil {
		return targets
	}
	return nodesWithoutArtifactPlacement(placements, targets)
}

// selectCommitRedoSourceReplica chooses a healthy node that already holds a
// schedulable READY replica whose host facts match the committed template's
// frozen OriginHostFactsJSON. If none exists (e.g. the origin commit node
// failed and no compatible peer replica survived), redo cannot proceed.
func selectCommitRedoSourceReplica(
	def *models.TemplateDefinition,
	replicas []models.TemplateReplica,
	healthy []*node.Node,
	avoidScope []string,
) (*node.Node, ReplicaStatus, error) {
	originFacts := parseFrozenHostFacts(def.OriginHostFactsJSON)
	originNodeID := strings.TrimSpace(def.OriginNodeID)

	healthyByID := make(map[string]*node.Node, len(healthy))
	healthyByIP := make(map[string]*node.Node, len(healthy))
	for _, n := range healthy {
		if n == nil {
			continue
		}
		if id := strings.TrimSpace(n.ID()); id != "" {
			healthyByID[id] = n
		}
		if ip := strings.TrimSpace(n.HostIP()); ip != "" {
			healthyByIP[ip] = n
		}
	}
	originMachineType := resolveOriginMachineTypeForCommit(originNodeID, "", healthy)

	avoid := make(map[string]struct{}, len(avoidScope))
	for _, item := range avoidScope {
		if item = strings.TrimSpace(item); item != "" {
			avoid[item] = struct{}{}
		}
	}

	var (
		bestNode    *node.Node
		bestReplica ReplicaStatus
		bestScore   = -1
	)
	for _, rep := range replicas {
		status := replicaModelToStatus(rep)
		if !isReplicaSchedulable(status) {
			continue
		}
		n := healthyByID[strings.TrimSpace(rep.NodeID)]
		if n == nil {
			n = healthyByIP[strings.TrimSpace(rep.NodeIP)]
		}
		if n == nil {
			continue
		}
		if err := commitNodeCompatibilityError(originFacts, originMachineType, n); err != nil {
			continue
		}
		score := 0
		_, inAvoidID := avoid[strings.TrimSpace(n.ID())]
		_, inAvoidIP := avoid[strings.TrimSpace(n.HostIP())]
		if !inAvoidID && !inAvoidIP {
			score += 2
		}
		if originNodeID != "" && strings.TrimSpace(rep.NodeID) == originNodeID {
			score += 1
		}
		if score > bestScore {
			bestScore = score
			bestNode = n
			bestReplica = status
		}
	}
	if bestNode == nil {
		return nil, ReplicaStatus{}, fmt.Errorf(
			"committed template %s has no healthy compatible READY source replica to redistribute from",
			def.TemplateID,
		)
	}
	return bestNode, bestReplica, nil
}

func resolveCommitRedoPlan(
	ctx context.Context,
	def *models.TemplateDefinition,
	req *types.RedoTemplateFromImageReq,
	replicas []models.TemplateReplica,
) (srcNode *node.Node, srcReplica ReplicaStatus, compatibleTargets []*node.Node, incompatible []commitIncompatibleNode, err error) {
	backend, err := commitBackendFromDefinition(def)
	if err != nil {
		return nil, ReplicaStatus{}, nil, nil, err
	}
	if backend != constants.SnapshotBackendXFS && !constants.IsSharedRemoteBackend(backend) {
		return nil, ReplicaStatus{}, nil, nil, fmt.Errorf(
			"committed template %s backend %q does not support cross-node redo",
			def.TemplateID, backend,
		)
	}

	healthy := healthyTemplateNodes(def.InstanceType)
	srcNode, srcReplica, err = selectCommitRedoSourceReplica(def, replicas, healthy, req.DistributionScope)
	if err != nil {
		return nil, ReplicaStatus{}, nil, nil, err
	}

	templateScope := templateStoredDistributionScope(def)
	effectiveReq := *req
	explicitNodes := len(req.DistributionScope) > 0
	if !explicitNodes && len(templateScope) > 0 {
		effectiveReq.DistributionScope = templateScope
	}

	var resolved []*node.Node
	if constants.IsSharedRemoteBackend(backend) && req.FailedOnly {
		// Shared-remote commit templates only store the origin replica row in DB,
		// so failedRedoScope(replicas) is always empty; instead target nodes
		// within scope that are missing the base rootfs artifact placement.
		resolved, err = resolveTemplateNodes(def.InstanceType, effectiveReq.DistributionScope)
		if err != nil {
			return nil, ReplicaStatus{}, nil, nil, err
		}
		nonSource := make([]*node.Node, 0, len(resolved))
		for _, n := range resolved {
			if n != nil && !sameNodeRef(n, srcNode.ID(), srcNode.HostIP()) {
				nonSource = append(nonSource, n)
			}
		}
		if artifactID := commitBaseArtifactIDFromDefinition(def); artifactID != "" && len(nonSource) > 0 {
			missing := missingCommitBaseArtifactNodes(ctx, artifactID, nonSource)
			if len(missing) == 0 && def.Status == StatusReady {
				return nil, ReplicaStatus{}, nil, nil, ErrNoFailedTemplateReplicas
			}
			resolved = missing
		} else {
			if def.Status == StatusReady {
				return nil, ReplicaStatus{}, nil, nil, ErrNoFailedTemplateReplicas
			}
			resolved = nonSource
		}
	} else {
		resolved, err = resolveRedoTargets(def.InstanceType, &effectiveReq, replicas)
		if err != nil {
			return nil, ReplicaStatus{}, nil, nil, err
		}
	}

	readyByID := make(map[string]struct{}, len(replicas))
	readyByIP := make(map[string]struct{}, len(replicas))
	for _, rep := range replicas {
		if !isReplicaSchedulable(replicaModelToStatus(rep)) {
			continue
		}
		if id := strings.TrimSpace(rep.NodeID); id != "" {
			readyByID[id] = struct{}{}
		}
		if ip := strings.TrimSpace(rep.NodeIP); ip != "" {
			readyByIP[ip] = struct{}{}
		}
	}

	candidates := make([]*node.Node, 0, len(resolved))
	skippedSourceOnly := false
	for _, n := range resolved {
		if n == nil {
			continue
		}
		if sameNodeRef(n, srcNode.ID(), srcNode.HostIP()) {
			if explicitNodes && len(resolved) == 1 {
				skippedSourceOnly = true
			}
			continue
		}
		if !explicitNodes {
			if _, ok := readyByID[strings.TrimSpace(n.ID())]; ok {
				continue
			}
			if _, ok := readyByIP[strings.TrimSpace(n.HostIP())]; ok {
				continue
			}
		}
		candidates = append(candidates, n)
	}
	if skippedSourceOnly {
		return nil, ReplicaStatus{}, nil, nil, fmt.Errorf(
			"cannot redo node %s: it is the only healthy READY replica for committed template %s",
			srcNode.ID(), def.TemplateID,
		)
	}
	if len(candidates) == 0 {
		if def.Status == StatusReady {
			return nil, ReplicaStatus{}, nil, nil, ErrNoFailedTemplateReplicas
		}
		return srcNode, srcReplica, nil, nil, nil
	}

	originMachineType := nodeMachineTypeForCommit(srcNode)
	compatibleTargets, incompatible = partitionCommitTargetNodes(
		srcNode.ID(), srcNode.HostIP(), def.OriginHostFactsJSON, originMachineType, candidates,
	)
	if len(compatibleTargets) == 0 {
		if len(incompatible) > 0 && incompatible[0].err != nil {
			return nil, ReplicaStatus{}, nil, nil, incompatible[0].err
		}
		return nil, ReplicaStatus{}, nil, nil, fmt.Errorf(
			"no target nodes have compatible host facts for committed template %s",
			def.TemplateID,
		)
	}
	return srcNode, srcReplica, compatibleTargets, incompatible, nil
}

func buildCommitRedoSubmissionPlan(
	ctx context.Context,
	definition *models.TemplateDefinition,
	latestJob *models.TemplateImageJob,
	jobID string,
	normalized *types.RedoTemplateFromImageReq,
) (*redoSubmissionPlan, error) {
	replicas, err := ListReplicas(ctx, normalized.TemplateID)
	if err != nil {
		return nil, err
	}
	_, _, compatibleTargets, incompatible, err := resolveCommitRedoPlan(ctx, definition, normalized, replicas)
	if err != nil {
		return nil, err
	}

	backend, err := commitBackendFromDefinition(definition)
	if err != nil {
		return nil, err
	}
	scopeNodes := make([]*node.Node, 0, len(compatibleTargets)+len(incompatible))
	scopeNodes = append(scopeNodes, compatibleTargets...)
	for _, item := range incompatible {
		if item.node != nil {
			scopeNodes = append(scopeNodes, item.node)
		}
	}
	targetScope := distributionScopeFromTargets(scopeNodes)
	sourceReq := &types.CreateTemplateFromImageReq{
		TemplateID:        normalized.TemplateID,
		InstanceType:      strings.TrimSpace(definition.InstanceType),
		Backend:           backend,
		DistributionScope: append([]string(nil), targetScope...),
		Qos:               configuredQosFromCreateRequestJSON(definition.RequestJSON),
	}
	requestSnapshot, err := marshalTemplateImageJobRequest(sourceReq)
	if err != nil {
		return nil, err
	}
	attemptNo := nextAttemptNoFromLatest(latestJob.AttemptNo)
	redoJob := newRedoTemplateImageJobRecord(jobID, normalized, latestJob, sourceReq, requestSnapshot, attemptNo, targetScope, replicas)
	redoJob.ResumePhase = JobPhaseDistributing
	redoJob.Phase = JobPhaseDistributing

	// Shared-remote redo only verifies publish state and pre-caches read-only
	// base artifacts without deleting the shared snapshot; XFS redo only
	// mutates compatibleTargets (never the READY source replica).
	skipInUse := constants.IsSharedRemoteBackend(backend) || len(compatibleTargets) == 0
	return &redoSubmissionPlan{
		redoJob:          redoJob,
		instanceType:     sourceReq.InstanceType,
		backend:          backend,
		targetNodes:      compatibleTargets,
		needsFullRebuild: false,
		skipInUseCheck:   skipInUse,
	}, nil
}

func runRedoCommitTemplateJob(ctx context.Context, jobID string, req *types.RedoTemplateFromImageReq, def *models.TemplateDefinition) {
	logger := log.G(ctx).WithFields(map[string]any{
		"job_id":      jobID,
		"template_id": req.TemplateID,
	})
	if err := updateTemplateImageJob(ctx, jobID, map[string]any{
		"status":   JobStatusRunning,
		"phase":    JobPhaseDistributing,
		"progress": 20,
	}); err != nil {
		logger.Errorf("update commit redo job start fail: %v", err)
		return
	}

	storedReq, err := GetTemplateRequest(ctx, req.TemplateID)
	if err != nil {
		failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, fmt.Sprintf("load template request fail: %v", err))
		return
	}
	existingReplicas, err := ListReplicas(ctx, req.TemplateID)
	if err != nil {
		failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, fmt.Sprintf("list template replicas fail: %v", err))
		return
	}
	srcNode, srcReplica, compatibleTargets, incompatible, err := resolveCommitRedoPlan(ctx, def, req, existingReplicas)
	if err != nil {
		failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, err.Error())
		return
	}

	backend, err := commitBackendFromDefinition(def)
	if err != nil {
		failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, err.Error())
		return
	}
	srcNodeIP := localcache.ResolveNodeIP(srcNode.ID(), srcNode.HostIP())

	switch {
	case backend == constants.SnapshotBackendXFS:
		if len(compatibleTargets) > 0 {
			if err := ensureRedoTemplateNotInUse(ctx, req.TemplateID, def.InstanceType, backend, false, compatibleTargets); err != nil {
				failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, err.Error())
				return
			}
			if err := cleanupTemplateReplicasOnNodes(ctx, req.TemplateID, existingReplicas, compatibleTargets, backend); err != nil {
				failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, fmt.Sprintf("cleanup stale replicas before commit redo: %v", err))
				return
			}
		}
		var replicated []ReplicaStatus
		if len(compatibleTargets) > 0 || len(incompatible) > 0 {
			replicated, _ = replicateCommittedSnapshotToNodes(
				ctx,
				srcNodeIP,
				compatibleTargets,
				incompatible,
				req.TemplateID,
				backend,
				storedReq,
				srcReplica,
				jobID,
			)
		}
		replicatedReady := 0
		for _, rep := range replicated {
			if isReplicaSchedulable(rep) {
				replicatedReady++
			}
		}
		claimWarning, err := refreshTemplateReplicaSummary(ctx, req.TemplateID, jobID)
		if err != nil {
			failRedoTemplateImageJob(ctx, jobID, JobPhaseRegistering, fmt.Sprintf("refresh template summary fail: %v", err))
			return
		}
		info, err := GetTemplateInfo(ctx, req.TemplateID)
		if err != nil {
			failRedoTemplateImageJob(ctx, jobID, JobPhaseRegistering, fmt.Sprintf("load template info fail: %v", err))
			return
		}

		expectedNodes := int32(len(info.Replicas))
		readyNodes := int32(0)
		for _, rep := range info.Replicas {
			if isReplicaSchedulable(rep) {
				readyNodes++
			}
		}
		failedNodes := max(expectedNodes-readyNodes, 0)

		finalStatus := JobStatusReady
		finalPhase := JobPhaseReady
		errorMessage := info.LastError
		if errorMessage == "" && claimWarning != "" {
			errorMessage = claimWarning
		}
		if len(compatibleTargets) > 0 && replicatedReady == 0 {
			finalStatus = JobStatusFailed
			finalPhase = JobPhaseDistributing
			if errorMessage == "" {
				errorMessage = fmt.Sprintf("snapshot replication failed on all %d target nodes", len(compatibleTargets))
			}
		} else if info.Status == StatusFailed {
			finalStatus = JobStatusFailed
			finalPhase = JobPhaseDistributing
		}
		resultPayload, _ := json.Marshal(info)
		_ = updateTemplateImageJob(ctx, jobID, map[string]any{
			"status":              finalStatus,
			"phase":               finalPhase,
			"progress":            100,
			"expected_node_count": expectedNodes,
			"ready_node_count":    readyNodes,
			"failed_node_count":   failedNodes,
			"template_status":     info.Status,
			"result_json":         string(resultPayload),
			"error_message":       errorMessage,
		})

	case constants.IsSharedRemoteBackend(backend):
		if err := waitForSharedTemplatePublish(ctx, srcNodeIP, req.TemplateID, backend); err != nil {
			failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, err.Error())
			return
		}
		var baseFailed map[string]error
		if len(compatibleTargets) > 0 {
			baseFailed = ensureCommitBaseArtifactOnNodes(ctx, storedReq, req.TemplateID, jobID, compatibleTargets)
		}

		// Recompute template status across all healthy nodes within the
		// template's stored DistributionScope so partial redo (--node) cannot
		// falsely converge to READY while other nodes still lack the base artifact.
		allHealthy := filterCommitHealthyNodesByScope(healthyTemplateNodes(def.InstanceType), templateStoredDistributionScope(def))
		originMachineType := nodeMachineTypeForCommit(srcNode)
		allCompat, allIncompat := partitionCommitTargetNodes(srcNode.ID(), srcNode.HostIP(), def.OriginHostFactsJSON, originMachineType, allHealthy)

		allBaseFailed := make(map[string]error, len(baseFailed))
		for nid, fErr := range baseFailed {
			allBaseFailed[nid] = fErr
		}
		if artifactID := rootfsArtifactIDFromCreateRequest(storedReq); artifactID != "" && len(allCompat) > 0 {
			for _, missingNode := range missingCommitBaseArtifactNodes(ctx, artifactID, allCompat) {
				if missingNode == nil {
					continue
				}
				if _, exists := allBaseFailed[missingNode.ID()]; !exists {
					allBaseFailed[missingNode.ID()] = fmt.Errorf("base rootfs artifact %s missing on node %s", artifactID, missingNode.ID())
				}
			}
		}

		expectedNodes := int32(1 + len(allCompat) + len(allIncompat))
		failedNodes := int32(len(allIncompat) + len(allBaseFailed))
		readyNodes := max(expectedNodes-failedNodes, 0)
		templateStatus := StatusReady
		lastError := ""
		if failedNodes > 0 {
			templateStatus = StatusPartiallyReady
			lastError = firstCommitNodeError(allIncompat, allCompat, allBaseFailed)
		}
		if err := UpdateDefinitionStatus(ctx, req.TemplateID, templateStatus, lastError); err != nil {
			failRedoTemplateImageJob(ctx, jobID, JobPhaseRegistering, fmt.Sprintf("update template status fail: %v", err))
			return
		}
		allReplicas := make([]ReplicaStatus, 0, len(existingReplicas))
		for _, rep := range existingReplicas {
			allReplicas = append(allReplicas, replicaModelToStatus(rep))
		}
		invalidateTemplateCaches(req.TemplateID)
		setTemplateLocalityCache(req.TemplateID, allReplicas)
		registerReadyTemplateReplicas(req.TemplateID, allReplicas)

		info, err := GetTemplateInfo(ctx, req.TemplateID)
		if err != nil {
			failRedoTemplateImageJob(ctx, jobID, JobPhaseRegistering, fmt.Sprintf("load template info fail: %v", err))
			return
		}
		finalStatus := JobStatusReady
		finalPhase := JobPhaseReady
		errorMessage := lastError
		if len(compatibleTargets) > 0 && len(baseFailed) == len(compatibleTargets) {
			finalStatus = JobStatusFailed
			finalPhase = JobPhaseDistributing
			if errorMessage == "" {
				errorMessage = fmt.Sprintf("base artifact pre-cache failed on all %d target nodes", len(compatibleTargets))
			}
		}
		resultPayload, _ := json.Marshal(info)
		_ = updateTemplateImageJob(ctx, jobID, map[string]any{
			"status":              finalStatus,
			"phase":               finalPhase,
			"progress":            100,
			"expected_node_count": expectedNodes,
			"ready_node_count":    readyNodes,
			"failed_node_count":   failedNodes,
			"template_status":     info.Status,
			"result_json":         string(resultPayload),
			"error_message":       errorMessage,
		})

	default:
		failRedoTemplateImageJob(ctx, jobID, JobPhaseDistributing, fmt.Sprintf("committed template %s backend %q does not support cross-node redo", req.TemplateID, backend))
	}
}
