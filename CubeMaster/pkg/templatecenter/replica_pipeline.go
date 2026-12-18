// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// Only a fresh node-local build can snapshot independently on each node.
// Redo must first clean up the old packages. Shared stores select one
// builder per compatibility group and may need a serialized first import.
type replicaPipeline struct {
	templateID string
	request    *types.CreateCubeSandboxReq
	opts       replicaRunOptions
	register   func() error
	start      func() (context.Context, func(error))

	mu         sync.Mutex
	replicas   []ReplicaStatus
	versions   []nodeEnvdVersion
	persistErr error
}

func newReplicaPipeline(ctx context.Context, job *models.TemplateImageJob, req *types.CreateTemplateFromImageReq, generated *types.CreateCubeSandboxReq, opts replicaRunOptions, register func() error) *replicaPipeline {
	if job.Operation != JobOperationCreate || job.AttemptNo != 1 || job.RetryOfJobID != "" {
		return nil
	}
	for _, name := range []string{req.Backend, storageBackendFromCreate(generated)} {
		if backend, err := constants.NormalizeSnapshotBackend(name); err != nil || backend != constants.SnapshotBackendXFS {
			return nil
		}
	}
	return &replicaPipeline{
		templateID: req.TemplateID,
		request:    generated,
		opts:       opts,
		register:   register,
		start: sync.OnceValues(func() (context.Context, func(error)) {
			// Allow live diagnostics as soon as the first node starts snapshotting.
			if err := updateTemplateImageJob(ctx, opts.JobID, map[string]any{"phase": JobPhaseCreatingTemplate, "progress": 85}); err != nil {
				log.G(ctx).Warnf("publish snapshot phase for job %s: %v", opts.JobID, err)
			}
			return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateReplicate,
				telemetry.Str(telemetry.AttrTemplateID, req.TemplateID),
				telemetry.Str(telemetry.AttrJobID, opts.JobID),
				telemetry.Str(telemetry.AttrArtifactID, opts.ArtifactID))
		}),
	}
}

func (p *replicaPipeline) snapshot(target *node.Node) {
	if p.register() != nil {
		return
	}
	ctx, _ := p.start()
	replica, version := createReplicaOnNode(ctx, target, p.templateID, p.request, p.opts)
	err := UpsertReplica(ctx, p.templateID, p.request.InstanceType, replica)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.replicas = append(p.replicas, replica)
	p.versions = append(p.versions, nodeEnvdVersion{NodeID: target.ID(), Version: version})
	if err != nil {
		p.persistErr = errors.Join(p.persistErr, fmt.Errorf("persist replica for node %s: %w", target.ID(), err))
	}
}

// All workers have returned. Keep template-wide writes out of the per-node loop.
func (p *replicaPipeline) finish(ctx context.Context) ([]ReplicaStatus, error) {
	_, end := p.start()
	end(finishReplicaFanout(ctx, p.templateID, p.replicas, p.versions, p.persistErr))
	return p.replicas, p.persistErr
}
