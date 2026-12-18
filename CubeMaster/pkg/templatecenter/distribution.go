// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func buildReplicaForDistribution(target *node.Node, req *types.CreateCubeSandboxReq, artifactID, jobID string) ReplicaStatus {
	spec := ""
	instanceType := ""
	if req != nil {
		spec = calculateRequestSpec(req)
		instanceType = req.InstanceType
	}
	return ReplicaStatus{
		NodeID:          target.ID(),
		NodeIP:          target.HostIP(),
		InstanceType:    instanceType,
		Spec:            spec,
		Status:          ReplicaStatusFailed,
		Phase:           ReplicaPhaseDistributing,
		ArtifactID:      artifactID,
		LastJobID:       jobID,
		LastErrorPhase:  ReplicaPhaseDistributing,
		CleanupRequired: true,
	}
}

// replicaWrite selects how a distribution persists per-node replica rows.
type replicaWrite int

const (
	// replicaWriteNone skips replica rows (jfs: placement rows carry coverage).
	replicaWriteNone replicaWrite = iota
	// replicaWriteOwner is create/redo/resume: the job owns its rows.
	replicaWriteOwner
	// replicaWriteRepair is the backfill sweep: never downgrade a clean READY row.
	replicaWriteRepair
)

// persist records the replica row for one distribution outcome; write errors are
// logged, since distribution already reports per-node failures via its results.
func (w replicaWrite) persist(ctx context.Context, templateID string, req *types.CreateCubeSandboxReq, replica ReplicaStatus) {
	if templateID == "" || req == nil {
		return
	}
	var err error
	switch w {
	case replicaWriteOwner:
		err = UpsertReplica(ctx, templateID, req.InstanceType, replica)
	case replicaWriteRepair:
		err = upsertReplicaKeepingReady(ctx, templateID, req.InstanceType, replica)
	}
	if err != nil {
		log.G(ctx).Warnf("persist template replica %s on node %s failed: %v", templateID, replica.NodeID, err)
	}
}

func cleanupArtifactOnNodes(ctx context.Context, artifactID, instanceType string, targets []*node.Node) error {
	if artifactID == "" {
		return nil
	}
	var cleanupErr error
	for _, target := range targets {
		if target == nil {
			continue
		}
		if _, err := destroyArtifactOnNode(ctx, artifactID, instanceType, target); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

// destroyArtifactOnNode issues an idempotent ext4 artifact destroy to a single
// node. It fills storage_media=ext4 and the instance-type annotation so the
// cubelet routes to its synchronous pmem destroy path (a plain DestroyImage is
// a no-op for ext4 artifacts that are not containerd images).
//
// Returns inUse=true (and nil error) when the node refuses because a running
// sandbox still references the artifact: that is a protection, not a failure,
// and the caller keeps the artifact for GC to retry. NotFound is treated as
// success (idempotent). Any other failure is returned as an error.
func destroyArtifactOnNode(ctx context.Context, artifactID, instanceType string, target *node.Node) (bool, error) {
	inUse, _, err := destroyArtifactOnNodeWithAnnotations(ctx, artifactID, instanceType, target, nil)
	return inUse, err
}

func destroyCubestorImageOnNode(ctx context.Context, artifactID, instanceType string, target *node.Node, deactivateOnly bool) (inUse, executed bool, err error) {
	volName := cubestorSharedImageVolumeName(artifactID)
	if volName == "" {
		return false, false, nil
	}
	ann := map[string]string{
		constants.CubeAnnotationRootfsImageVolume: volName,
	}
	if deactivateOnly {
		ann[constants.CubeAnnotationRootfsImageDeactivateOnly] = "true"
	}
	inUse, retMsg, err := destroyArtifactOnNodeWithAnnotations(ctx, artifactID, instanceType, target, ann)
	if err != nil || inUse {
		return inUse, false, err
	}
	return false, !strings.EqualFold(strings.TrimSpace(retMsg), constants.DestroyImageCubestorNotConfiguredMsg), nil
}

func destroyArtifactOnNodeWithAnnotations(ctx context.Context, artifactID, instanceType string, target *node.Node, extraAnn map[string]string) (bool, string, error) {
	if target == nil {
		return false, "", nil
	}
	instanceType = strings.TrimSpace(instanceType)
	if instanceType == "" {
		log.G(ctx).Warnf("artifact cleanup: empty instanceType for artifact %s on node %s, defaulting to cubebox", artifactID, target.ID())
		instanceType = cubeboxv1.InstanceType_cubebox.String()
	}
	annotations := map[string]string{
		constants.CubeAnnotationsInsType: instanceType,
	}
	for k, v := range extraAnn {
		annotations[k] = v
	}
	rsp, err := deleteImageOnCubelet(ctx, getCubeletAddrForDelete(target.HostIP()), &imagev1.DestroyImageRequest{
		RequestID: uuid.NewString(),
		Spec: &imagev1.ImageSpec{
			Image:        artifactID,
			StorageMedia: imagev1.ImageStorageMediaType_ext4.String(),
			Annotations:  annotations,
		},
	})
	if err != nil {
		if isIgnorableArtifactDeleteError(err) {
			return false, "", nil
		}
		return false, "", fmt.Errorf("delete artifact %s on node %s: %w", artifactID, target.ID(), err)
	}
	if rsp.GetRet() != nil && int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
		if int(rsp.GetRet().GetRetCode()) == int(errorcode.ErrorCode_Conflict) {
			return true, "", nil // running sandbox still uses it; defer to GC
		}
		if isIgnorableArtifactDeleteMessage(rsp.GetRet().GetRetMsg()) {
			return false, "", nil
		}
		return false, "", fmt.Errorf("delete artifact %s on node %s failed: %s", artifactID, target.ID(), rsp.GetRet().GetRetMsg())
	}
	return false, rsp.GetRet().GetRetMsg(), nil
}

func cleanupTemplateReplicasOnNodes(ctx context.Context, templateID string, replicas []models.TemplateReplica, targets []*node.Node, backend string) error {
	if len(replicas) == 0 || len(targets) == 0 {
		return nil
	}
	// Shared-remote backends (jfs, cubestor) record one replica per host-fact
	// variant. Cubestor additionally keeps per-node NBD/NVMe attachments and
	// local overlays for any variant a peer has used, so expand each variant
	// locator across healthy nodes before rebuilding.
	if constants.IsSharedRemoteBackend(backend) {
		locators := jfsRedoCleanupLocators(templateID, replicas, targets)
		return cleanupSharedRedoLocators(ctx, templateID, replicas, locators, backend)
	}
	allowed := make(map[string]struct{}, len(targets)*2)
	for _, target := range targets {
		if target == nil {
			continue
		}
		allowed[target.ID()] = struct{}{}
		if target.HostIP() != "" {
			allowed[target.HostIP()] = struct{}{}
		}
	}
	locators := make([]templateCleanupLocator, 0, len(replicas))
	for _, replica := range replicas {
		if _, ok := allowed[replica.NodeID]; !ok {
			if _, ok := allowed[replica.NodeIP]; !ok {
				continue
			}
		}
		locators = append(locators, templateCleanupLocator{
			NodeID: replica.NodeID,
			NodeIP: replica.NodeIP,
		})
	}
	if len(locators) == 0 {
		return nil
	}
	return cleanupTemplateReplicasWithLocators(ctx, templateID, locators, backend)
}

func cleanupSharedRedoLocators(ctx context.Context, templateID string, replicas []models.TemplateReplica, locators []templateCleanupLocator, backend string) error {
	if len(locators) == 0 {
		return nil
	}
	if constants.IsCubestorBackend(backend) {
		instanceType := cubeboxv1.InstanceType_cubebox.String()
		for _, replica := range replicas {
			if it := strings.TrimSpace(replica.InstanceType); it != "" {
				instanceType = it
				break
			}
		}
		locators = appendCubestorHealthyCleanupLocators(locators, instanceType)
	}
	return cleanupTemplateReplicasWithLocators(ctx, templateID, locators, backend)
}

func jfsRedoCleanupLocators(templateID string, replicas []models.TemplateReplica, targets []*node.Node) []templateCleanupLocator {
	locators, _ := planSharedRedoCleanup(templateID, replicas, targets)
	return locators
}

// groupHasLiveNode reports whether any registered node in the cluster (including
// temporarily NotReady or cordoned nodes) still belongs to key, distinguishing
// a truly orphaned failed group from a group excluded by redo scope or a transient
// heartbeat blip.
func groupHasLiveNode(templateID string, key restoreKey, instanceType string, legacy bool) bool {
	instanceType = strings.TrimSpace(instanceType)
	if instanceType == "" {
		instanceType = cubeboxv1.InstanceType_cubebox.String()
	}
	matchesNode := func(n *node.Node) bool {
		if n == nil {
			return false
		}
		if it := strings.TrimSpace(n.InstanceType); it != "" && it != instanceType {
			return false
		}
		group, ok := sharedBuildGroup(n)
		if !ok {
			return false
		}
		for _, k := range targetRestoreKeys(templateID, n, group, legacy) {
			if k == key {
				return true
			}
		}
		return false
	}
	for _, n := range healthyTemplateNodes(instanceType) {
		if matchesNode(n) {
			return true
		}
	}
	for _, n := range localcache.GetNodes(-1) {
		if matchesNode(n) {
			return true
		}
	}
	return false
}

// A legacy exact-ID fallback with an unknown builder can be consumed across
// label boundaries. In that case a group-only in-use check is insufficient.
func planSharedRedoCleanup(templateID string, replicas []models.TemplateReplica, targets []*node.Node) (locators []templateCleanupLocator, clusterWide bool) {
	legacy := hasLegacyVariants(replicas)
	index := indexRestoreTargets(templateID, targets, legacy)
	targetByNode := make(map[string]*node.Node, len(targets)*2)
	for _, n := range targets {
		if n == nil {
			continue
		}
		if n.ID() != "" {
			targetByNode[n.ID()] = n
		}
		if n.HostIP() != "" {
			targetByNode[n.HostIP()] = n
		}
	}
	seen := make(map[string]bool)
	for i := range replicas {
		r := &replicas[i]
		if r.TemplateVariantID == "" || seen[r.TemplateVariantID] {
			continue
		}
		var target *node.Node
		key, _, valid := replicaRestoreKey(templateID, r)
		if valid && len(index[key]) > 0 {
			clusterWide = clusterWide || key.unknownBuilder
			target = index[key][0]
		} else if replicaNeedsRedo(*r) && (!valid || !groupHasLiveNode(templateID, key, r.InstanceType, legacy)) {
			// An orphaned failed/cleanup-required row living on one of the
			// redo targets is about to be overwritten by UpsertReplica;
			// clean up its physical variant before its locator disappears.
			if r.NodeID != "" {
				target = targetByNode[r.NodeID]
			}
			if target == nil && r.NodeIP != "" {
				target = targetByNode[r.NodeIP]
			}
		}
		if target == nil {
			continue
		}
		seen[r.TemplateVariantID] = true
		locators = append(locators, templateCleanupLocator{
			NodeID: target.ID(), NodeIP: target.HostIP(), TemplateVariantID: r.TemplateVariantID,
		})
	}
	return locators, clusterWide
}

func distributeRootfsArtifact(ctx context.Context, req *types.CreateTemplateFromImageReq, generatedReq *types.CreateCubeSandboxReq, artifact *models.RootfsArtifact, templateID, jobID string) ([]*node.Node, int32, int32, int32, error) {
	return distributeForBuild(ctx, req, generatedReq, artifact, templateID, jobID, nil)
}

func distributeForBuild(ctx context.Context, req *types.CreateTemplateFromImageReq, generatedReq *types.CreateCubeSandboxReq, artifact *models.RootfsArtifact, templateID, jobID string, pipeline *replicaPipeline) (readyTargets []*node.Node, expected, ready, failed int32, err error) {
	ctx, endDistribute := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateDistribute,
		distributeSpanAttrs(artifact, templateID, jobID)...)
	defer func() { endDistribute(err) }()
	if err = ensureArtifactDistributable(ctx, artifact); err != nil {
		return nil, 0, 0, 0, err
	}
	targets, err := resolveTemplateNodes(req.InstanceType, req.DistributionScope)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	// The ext4 artifact is pre-cached on EVERY in-scope node, jfs included.
	// templateBuildTargets narrows only the BUILD set — a jfs template is
	// built once on one node (createTemplateReplicasOnNodes applies it) and
	// shared over the JuiceFS volume — but every node still maps the
	// read-only ext4 as its own pmem lower layer, so a node that was never
	// handed the artifact pays a full ext4 download inside its first
	// sandbox-create request.
	backend := req.Backend
	if strings.TrimSpace(backend) == "" {
		backend = storageBackendFromCreate(generatedReq)
	}
	// Cubestor keeps the read-only ext4 image in its own shared baseline
	// (img-<artifactID>): skip cluster-wide CreateImage distribution and let
	// the selected AppSnapshot builder node pull and import it directly.
	if constants.IsCubestorBackend(backend) && hasSharedImageVolume(generatedReq) {
		if err := markArtifactCubestorSharedImage(ctx, artifact, generatedReq.InstanceType); err != nil {
			count := int32(len(targets))
			return nil, count, 0, count, err
		}
		stampCubestorDirectDownloadURL(ctx, generatedReq, artifact)
		count := int32(len(targets))
		return targets, count, count, 0, nil
	}
	// jfs replica rows mean "built the shared package". Non-builder nodes
	// never build, so distribution must not leave them replica rows: redo
	// scope, the locality caches, and the UI all read those rows. Artifact
	// placement rows are still recorded for every node so cleanup reaches
	// all ext4 copies and the backfill sweep can tell coverage from gaps.
	return distributeRootfsArtifactToNodesCore(ctx, req, generatedReq, artifact, templateID, jobID, targets, jobReplicaWrite(backend), pipeline)
}

func stampCubestorDirectDownloadURL(ctx context.Context, generatedReq *types.CreateCubeSandboxReq, artifact *models.RootfsArtifact) {
	if generatedReq == nil || artifact == nil {
		return
	}
	directURL := artifactDirectDownloadURL(ctx, artifact)
	if directURL == "" {
		return
	}
	for _, c := range generatedReq.Containers {
		if c == nil || c.Image == nil || c.Image.StorageMedia != imagev1.ImageStorageMediaType_ext4.String() {
			continue
		}
		if c.Image.Annotations == nil {
			c.Image.Annotations = make(map[string]string)
		}
		c.Image.Annotations[constants.CubeAnnotationRootfsArtifactDirectURL] = directURL
	}
}

// jobReplicaWrite maps a backend to the job pipeline's replica write mode.
// On a shared-remote backend (jfs, cubestor) a replica row means "built the
// shared package", which only the single build step does; every other backend
// equates "holds the ext4 artifact" with "has the replica" and keeps both rows.
func jobReplicaWrite(backend string) replicaWrite {
	if constants.IsSharedRemoteBackend(backend) {
		return replicaWriteNone
	}
	return replicaWriteOwner
}

// ensureArtifactDistributable refuses to push a CreateImage to cubelets when
// the artifact record is obviously incomplete. Without this guard the call
// proceeds with ext4_size_bytes=0 / download_token=""; cubelet then tries to
// pull with an empty token against a URL that falls back to os.Hostname()
// (buildDownloadURL) and reports "invalid size:0", which marks the template
// FAILED and masks the real cause (concurrent build race; see
// artifactBuildLocks). Fail here with a clear diagnostic instead.
func ensureArtifactDistributable(ctx context.Context, artifact *models.RootfsArtifact) error {
	if artifact == nil {
		return fmt.Errorf("distributeRootfsArtifact: artifact is nil")
	}
	downloadBaseURL := effectiveArtifactDownloadBaseURL("", artifact)
	if artifact.Status != ArtifactStatusReady || artifact.Ext4SizeBytes == 0 || strings.TrimSpace(artifact.Ext4SHA256) == "" || strings.TrimSpace(artifact.DownloadToken) == "" || downloadBaseURL == "" {
		return fmt.Errorf(
			"artifact %s is not ready for distribution (status=%s size_bytes=%d sha256_set=%t token_set=%t download_base_url=%q master_node_ip=%q); template build likely did not complete — check cubemaster logs for buildRootfsArtifact errors",
			artifact.ArtifactID, artifact.Status, artifact.Ext4SizeBytes,
			strings.TrimSpace(artifact.Ext4SHA256) != "", strings.TrimSpace(artifact.DownloadToken) != "", downloadBaseURL, artifact.MasterNodeIP,
		)
	}
	// The five checks above only read the artifact row. A row can be perfectly
	// READY while the ext4 it points at is not servable — either because the
	// artifact store did not survive a restart (issue #852) or because the
	// store is node-local and the pull would land on a node that never had
	// the file (issue #1005). Distributing either way hands every cubelet a
	// download URL that can only 404 or serve a stale file, so fail here with
	// the drift spelled out instead of collecting N identical per-node sha256
	// mismatches.
	//
	// Where the file lives depends on the topology: in the standalone-TC
	// architecture it is ALWAYS in the CubeTemplateCenter tier (CubeMaster's
	// disk holds nothing), so verifyArtifactServability probes the download
	// URL a cubelet would use rather than this process's disk.
	return verifyArtifactServability(ctx, artifact)
}

// Injectable getter keeps config wiring testable without initializing global config.
var distributionConfig = config.GetConfig

// distributionWorkerCount returns the configured concurrency for one rootfs
// artifact distribution call, falling back to the built-in default when no
// config is loaded (e.g. unit tests).
func distributionWorkerCount() int {
	if cfg := distributionConfig(); cfg != nil && cfg.Common != nil && cfg.Common.DistributionWorkers > 0 {
		return cfg.Common.DistributionWorkers
	}
	return defaultDistributionWorkers
}

// distributeRootfsArtifactToNodes is distributeRootfsArtifact with an
// explicit target set, so the replica-backfill sweep can push an artifact to
// exactly the nodes that lack a READY replica instead of re-resolving the
// full healthy-node set. Callers must run ensureArtifactDistributable first.
//
// write selects how per-node replica rows are persisted; placement rows are always
// recorded, so cleanup and the sweep see the real ext4 coverage.
func distributeRootfsArtifactToNodes(ctx context.Context, req *types.CreateTemplateFromImageReq, generatedReq *types.CreateCubeSandboxReq, artifact *models.RootfsArtifact, templateID, jobID string, targets []*node.Node, write replicaWrite) ([]*node.Node, int32, int32, int32, error) {
	ctx, endDistribute := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateDistribute,
		distributeSpanAttrs(artifact, templateID, jobID)...)
	readyTargets, expected, ready, failed, err := distributeRootfsArtifactToNodesCore(ctx, req, generatedReq, artifact, templateID, jobID, targets, write, nil)
	endDistribute(err)
	return readyTargets, expected, ready, failed, err
}

func distributeRootfsArtifactToNodesCore(owner context.Context, req *types.CreateTemplateFromImageReq, generatedReq *types.CreateCubeSandboxReq, artifact *models.RootfsArtifact, templateID, jobID string, targets []*node.Node, write replicaWrite, pipeline *replicaPipeline) ([]*node.Node, int32, int32, int32, error) {
	ctx := owner
	// Always give Cubelets the CubeMaster download endpoint. That keeps the
	// node-facing address uniform across local-disk and S3-backed artifacts and
	// stays valid on nodes that cannot reach the object-store endpoint.
	downloadURL := buildDownloadURL(effectiveArtifactDownloadBaseURL("", artifact), artifact.ArtifactID, artifact.DownloadToken)
	spec := &imagev1.ImageSpec{
		Image:        artifact.ArtifactID,
		StorageMedia: imagev1.ImageStorageMediaType_ext4.String(),
		Annotations: map[string]string{
			constants.CubeAnnotationRootfsArtifactID:        artifact.ArtifactID,
			constants.CubeAnnotationRootfsArtifactURL:       downloadURL,
			constants.CubeAnnotationRootfsArtifactToken:     artifact.DownloadToken,
			constants.CubeAnnotationRootfsArtifactSHA256:    artifact.Ext4SHA256,
			constants.CubeAnnotationRootfsArtifactSizeBytes: strconv.FormatInt(artifact.Ext4SizeBytes, 10),
			constants.CubeAnnotationWritableLayerSize:       req.WritableLayerSize,
			constants.CubeAnnotationTemplateSpecFingerprint: artifact.TemplateSpecFingerprint,
			constants.CubeAnnotationsInsType:                req.InstanceType,
		},
	}
	// Optional fast path: newer Cubelets try this presigned S3 URL first and
	// fall back to the CubeMaster URL above; older ones ignore it.
	if directURL := artifactDirectDownloadURL(ctx, artifact); directURL != "" {
		spec.Annotations[constants.CubeAnnotationRootfsArtifactDirectURL] = directURL
	}
	d := nodeDistribution{
		spec:         spec,
		templateID:   templateID,
		jobID:        jobID,
		instanceType: req.InstanceType,
		request:      generatedReq,
		write:        write,
		pull:         cubelet.CreateImage,
	}
	if pipeline != nil {
		targets = distinctBuildNodes(targets)
		pipeline.begin(owner, len(targets))
		if pipeline.target > 0 && pipeline.target < len(targets) {
			d.pull = cubelet.CreateImageWithContext
		}
	}
	// Preserve the old four snapshot slots even when an operator limits
	// downloads to one or two nodes. Keep the total worker pool bounded.
	limit := distributionWorkerCount()
	var pulls chan struct{}
	if pipeline != nil && limit < snapshotWorkers {
		pulls = make(chan struct{}, limit)
		limit = snapshotWorkers
	}
	var lock sync.Mutex
	var firstErr error
	var failed int32
	readyTargets := make([]*node.Node, 0, len(targets))
	runDistributionWorkers(ctx, targets, templateID, jobID, limit, func(target *node.Node) {
		if pulls != nil {
			select {
			case pulls <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
		err := d.distributeNode(ctx, owner, target)
		if pulls != nil {
			<-pulls
		}
		lock.Lock()
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
		} else {
			readyTargets = append(readyTargets, target)
		}
		lock.Unlock()
		if pipeline != nil {
			if err == nil {
				pipeline.snapshot(owner, target)
			} else {
				pipeline.mu.Lock()
				pipeline.failedDownloads++
				pipeline.mu.Unlock()
			}
		}
	})
	if firstErr == nil && len(readyTargets)+int(failed) < len(targets) {
		firstErr = owner.Err()
	}
	return readyTargets, int32(len(targets)), int32(len(readyTargets)), failed, firstErr
}

func runDistributionWorkers(ctx context.Context, targets []*node.Node, templateID, jobID string, limit int, run func(*node.Node)) {
	var wg sync.WaitGroup
	work := make(chan *node.Node)
	for range min(len(targets), limit) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for target := range work {
				if ctx.Err() != nil {
					return
				}
				run(target)
			}
		}()
	}
dispatch:
	for _, target := range targets {
		_, endSlot := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateNodeSlot,
			telemetry.Str(telemetry.AttrNodeID, target.ID()),
			telemetry.Str(telemetry.AttrJobID, jobID),
			telemetry.Str(telemetry.AttrTemplateID, templateID))
		select {
		case work <- target:
			endSlot(nil)
		case <-ctx.Done():
			endSlot(ctx.Err())
			break dispatch
		}
	}
	close(work)
	wg.Wait()
}

type nodeDistribution struct {
	spec                            *imagev1.ImageSpec
	templateID, jobID, instanceType string
	request                         *types.CreateCubeSandboxReq
	write                           replicaWrite
	pull                            func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error)
}

func (d *nodeDistribution) distributeNode(ctx, owner context.Context, target *node.Node) error {
	rpcCtx, span := telemetry.StartSpanIfTraced(ctx, telemetry.SpanTemplateNodeImage,
		telemetry.Str(telemetry.AttrNodeID, target.ID()),
		telemetry.Str(telemetry.AttrArtifactID, d.spec.Image),
		telemetry.Str(telemetry.AttrJobID, d.jobID),
		telemetry.Str(telemetry.AttrTemplateID, d.templateID),
	)
	var replica ReplicaStatus
	if d.write != replicaWriteNone {
		replica = buildReplicaForDistribution(target, d.request, d.spec.Image, d.jobID)
	}
	rpcCtx = cubelet.WithBuildJobID(rpcCtx, d.jobID)
	rsp, err := d.pull(rpcCtx, cubelet.GetCubeletAddr(target.HostIP()), &imagev1.CreateImageRequest{
		RequestID: uuid.New().String(), Spec: d.spec,
	})
	if err != nil {
		span.End(err)
		replica.ErrorMessage = err.Error()
	} else {
		span.EndCode(int(rsp.GetRet().GetRetCode()))
		switch {
		case rsp.GetRet() == nil:
			err = fmt.Errorf("cubelet create image on %s returned empty ret", target.HostIP())
			replica.ErrorMessage = "empty create image response"
		case int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success):
			replica.ErrorMessage = rsp.GetRet().GetRetMsg()
			err = fmt.Errorf("cubelet create image on %s failed: %s", target.HostIP(), replica.ErrorMessage)
		}
	}
	if err != nil {
		replica.Phase = ReplicaPhaseFailed
		d.write.persist(owner, d.templateID, d.request, replica)
		return err
	}
	replica.Phase = ReplicaPhaseDistributed
	replica.CleanupRequired = false
	replica.LastErrorPhase = ""
	d.write.persist(owner, d.templateID, d.request, replica)
	// Physical placement outlives the replica row and is needed by artifact GC.
	if err := upsertArtifactNodePlacement(owner, d.spec.Image, target.ID(), target.HostIP(), d.instanceType); err != nil {
		log.G(ctx).Warnf("record artifact placement %s on node %s failed: %v", d.spec.Image, target.ID(), err)
	}
	return nil
}
