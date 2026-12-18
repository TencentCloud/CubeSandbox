// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// Partial placement only works when the normal repair sweep is available.
func earlyReplicaTarget() int {
	cfg := distributionConfig()
	if cfg == nil || cfg.Common == nil || cfg.Common.TemplateReadyReplicas <= 0 || imageJobReconcileDisabled() {
		return 0
	}
	return cfg.Common.TemplateReadyReplicas
}

// Only a fresh node-local build can snapshot independently on each node.
// Redo must first clean up the old packages. Shared stores select one
// builder per compatibility group and may need a serialized first import.
type replicaPipeline struct {
	templateID string
	request    *types.CreateCubeSandboxReq
	opts       replicaRunOptions
	register   func() error
	start      func() (context.Context, func(error))

	target          int
	expected        int
	owner           replicaOwner
	published       *TemplateInfo
	publishedCount  int
	warning         string
	failedDownloads int
	ready           int
	mu              sync.Mutex
	replicas        []ReplicaStatus
	versions        []nodeEnvdVersion
	persistErr      error
}

func newReplicaPipeline(job *models.TemplateImageJob, req *types.CreateTemplateFromImageReq, generated *types.CreateCubeSandboxReq, opts replicaRunOptions, register func() error) *replicaPipeline {
	if job.Operation != JobOperationCreate || job.AttemptNo != 1 || job.RetryOfJobID != "" {
		return nil
	}
	for _, name := range []string{req.Backend, storageBackendFromCreate(generated)} {
		if backend, err := constants.NormalizeSnapshotBackend(name); err != nil || backend != constants.SnapshotBackendXFS {
			return nil
		}
	}
	return &replicaPipeline{
		target:     earlyReplicaTarget(),
		templateID: req.TemplateID,
		request:    generated,
		opts:       opts,
		register:   register,
	}
}

// A node may only contribute one persisted replica to the threshold.
func distinctBuildNodes(nodes []*node.Node) []*node.Node {
	seen := make(map[string]struct{}, len(nodes))
	targets := make([]*node.Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.ID() == "" {
			continue
		}
		if _, ok := seen[n.ID()]; ok {
			continue
		}
		seen[n.ID()] = struct{}{}
		targets = append(targets, n)
	}
	return targets
}

// All workers share the original job lifetime, even after READY.
func (p *replicaPipeline) begin(owner context.Context, expected int) {
	p.expected = expected
	p.start = sync.OnceValues(func() (context.Context, func(error)) {
		if _, err := transitionTemplateImageJob(owner, p.opts.JobID, JobStatusRunning, map[string]any{"phase": JobPhaseCreatingTemplate, "progress": 85}); err != nil {
			log.G(owner).Warnf("publish snapshot phase for job %s: %v", p.opts.JobID, err)
		}
		return telemetry.StageIfTraced(owner, telemetry.SpanTemplateReplicate,
			telemetry.Str(telemetry.AttrTemplateID, p.templateID),
			telemetry.Str(telemetry.AttrJobID, p.opts.JobID),
			telemetry.Str(telemetry.AttrArtifactID, p.opts.ArtifactID))
	})
}

func (p *replicaPipeline) snapshot(owner context.Context, target *node.Node) {
	if err := p.register(); err != nil {
		log.G(owner).Warnf("register template %s before snapshot on %s: %v", p.templateID, target.ID(), err)
		return
	}
	ctx, _ := p.start()
	if ctx.Err() != nil {
		return
	}
	replica, version := createReplicaOnNode(ctx, target, p.templateID, p.request, p.opts)
	err := UpsertReplica(owner, p.templateID, p.request.InstanceType, replica)
	p.mu.Lock()
	// Failed writes must never appear in either the initial or expanded
	// locality cache, even if the Cubelet did create the package.
	if err != nil {
		p.persistErr = errors.Join(p.persistErr, fmt.Errorf("persist replica for node %s: %w", target.ID(), err))
		p.mu.Unlock()
		return
	}
	p.replicas = append(p.replicas, replica)
	p.versions = append(p.versions, nodeEnvdVersion{NodeID: target.ID(), Version: version})
	var first []ReplicaStatus
	var versions []nodeEnvdVersion
	var failed int
	if isReplicaSchedulable(replica) {
		p.ready++
		if p.ready == p.target && p.ready < p.expected && p.persistErr == nil {
			first = slices.Clone(p.replicas)
			versions = slices.Clone(p.versions)
			failed = p.failedDownloads + len(first) - p.ready
		}
	}
	p.mu.Unlock()
	// Only the worker crossing the threshold publishes. Other workers can
	// continue I/O; the owner reads published only after the worker join.
	if first != nil {
		p.publishEarly(owner, first, versions, failed)
	}
}

func (p *replicaPipeline) publishEarly(ctx context.Context, replicas []ReplicaStatus, versions []nodeEnvdVersion, failed int) {
	if !p.owner.acquire(ctx, p.opts.JobID) {
		return
	}
	// The first sandbox must inherit the same envd version as a build
	// that waited for all workers. The final pass checks for divergence.
	if v := convergeEnvdVersion(ctx, versions); v != "" {
		if err := persistTemplateEnvdVersion(ctx, p.templateID, v); err != nil {
			log.G(ctx).Warnf("defer early publication for %s: envd version: %v", p.templateID, err)
			return
		}
	}
	// The snapshot is immutable. No further worker writes a job phase after
	// this point. Late failures are repaired without withdrawing this alias.
	info, warning, err := finalizeTemplateReplicas(ctx, p.templateID, p.opts.JobID, p.request.InstanceType, constants.GetAppSnapshotVersion(p.request.Annotations), servingSet(replicas, p.target))
	if err != nil {
		log.G(ctx).Warnf("defer early publication for %s: %v", p.templateID, err)
		return
	}
	p.published, p.warning = info, warning
	if err := recordReadyJob(ctx, p.opts, info, warning, replicas, p.expected, p.target, failed); err != nil {
		log.G(ctx).Warnf("record early READY for %s, retry after join: %v", p.templateID, err)
	} else {
		p.publishedCount = p.target + failed
	}
}

// All workers have returned. Keep template-wide writes out of the per-node loop.
func (p *replicaPipeline) finish(ctx context.Context) ([]ReplicaStatus, error) {
	_, end := p.start()
	end(finishReplicaFanout(ctx, p.templateID, p.replicas, p.versions, p.persistErr))
	return p.replicas, p.persistErr
}

// Only confirmed replicas participate in the initial publication. Failed
// nodes remain in the job result and can be repaired after the pool drains.
func servingSet(replicas []ReplicaStatus, ready int) []ReplicaStatus {
	if len(replicas) == ready {
		return replicas
	}
	return slices.DeleteFunc(slices.Clone(replicas), func(r ReplicaStatus) bool { return !isReplicaSchedulable(r) })
}

// After publication the artifact is live. Do not claim the alias again or
// run the normal failed-build cleanup if another node subsequently fails.
func (p *replicaPipeline) finishPublished(ctx context.Context, distErr error) error {
	if err := p.owner.check(ctx); err != nil {
		_, end := p.start()
		end(err)
		return err
	}
	replicas, persistErr := p.finish(ctx)
	if p.ready < p.expected {
		log.G(ctx).Warnf("template %s published with %d/%d replicas: distribution=%v persist=%v", p.templateID, p.ready, p.expected, distErr, persistErr)
	}
	// MySQL can report zero affected rows for an identical terminal update.
	// Retry a failed first write, but do not rewrite an unchanged result.
	completed := p.failedDownloads + len(replicas)
	if p.publishedCount == 0 {
		if err := recordReadyJob(ctx, p.opts, p.published, p.warning, replicas, p.expected, p.ready, completed-p.ready); err != nil {
			return err
		}
	} else if completed != p.publishedCount {
		values, err := replicaCoverage(ctx, p.opts.JobID, p.published, replicas, p.ready, completed-p.ready)
		if err != nil {
			return err
		}
		update := replicaJobValues(ctx, p.opts.JobID, replicas, snapshotJobStep(replicas), JobStatusReady, values)
		if err := updateReadyJobCoverage(ctx, p.opts.JobID, update); err != nil {
			return err
		}
	}
	// Expand the serving set without evicting the first usable nodes.
	setTemplateLocalityCache(p.templateID, replicas)
	registerReadyTemplateReplicas(p.templateID, replicas)
	templateInfoCache.Delete(p.templateID)
	invalidateTemplateListCache()
	return nil
}
