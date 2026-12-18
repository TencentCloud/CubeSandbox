// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"gorm.io/gorm"
)

// REGISTERING is the restart point for a fresh XFS build. Persist it only
// once the required replicas are durable and the definition can be served.
// A crash in the publication transaction then leaves a replayable job.
func (p *replicaPipeline) publish(ctx context.Context, replicas []ReplicaStatus, ready, failed int, early bool) (*TemplateInfo, error) {
	job := *p.job
	job.ExpectedNodeCount = int32(p.expected)
	job.ReadyNodeCount = int32(ready)
	job.FailedNodeCount = int32(failed)
	staged, err := transitionTemplateImageJob(ctx, job.JobID, JobStatusRunning, map[string]any{
		"phase":               JobPhaseRegistering,
		"expected_node_count": job.ExpectedNodeCount,
		"ready_node_count":    job.ReadyNodeCount,
		"failed_node_count":   job.FailedNodeCount,
	})
	if err != nil {
		return nil, err
	}
	if !staged {
		return nil, fmt.Errorf("template job %s is already terminal", job.JobID)
	}
	return publishReplicaSet(ctx, &job, constants.GetAppSnapshotVersion(p.request.Annotations), replicas, early)
}

// A failed job write must roll back the alias and definition as well.
// Do not publish to caches or webhook consumers until the commit succeeds.
func publishReplicaSet(ctx context.Context, job *models.TemplateImageJob, version string, replicas []ReplicaStatus, early bool) (*TemplateInfo, error) {
	serving := replicas
	if early {
		serving = servingSet(replicas, int(job.ReadyNodeCount))
	}
	status, lastError := summarizeStatus(serving)
	if status == StatusFailed {
		return nil, ErrTemplateHasNoReadyReplica
	}
	info := &TemplateInfo{
		TemplateID: job.TemplateID, InstanceType: job.InstanceType, Version: version,
		Status: status, LastError: lastError, Replicas: serving,
	}
	commit := func(tx *gorm.DB, name, warning string) error {
		info.DisplayName = name
		values, err := readyJobValues(job, info, warning, replicas)
		if err != nil {
			return err
		}
		values["status"] = JobStatusReady
		update := replicaJobValues(ctx, job.JobID, replicas, snapshotJobStep(replicas), JobStatusReady, values)
		return updateTemplateImageJobTx(tx.Where("status = ? AND phase = ?", JobStatusRunning, JobPhaseRegistering), job.JobID, update)
	}
	if _, _, err := publishTemplateStatus(ctx, job.TemplateID, job.JobID, status, lastError, commit); err != nil {
		return nil, fmt.Errorf("publish template job %s: %w", job.JobID, err)
	}
	setTemplateLocalityCache(job.TemplateID, serving)
	registerReadyTemplateReplicas(job.TemplateID, serving)
	publishTemplateBuildCompletionForJob(ctx, job.JobID, job.ArtifactID)
	return info, nil
}

// The usual sweep only sees READY definitions. A process that exited in
// the transaction above left a PENDING definition, so recover those first.
func resumeReplicaPublications(ctx context.Context) error {
	var jobs []models.TemplateImageJob
	err := store.db.WithContext(ctx).
		Where("operation = ? AND attempt_no = 1 AND status = ? AND phase = ?", JobOperationCreate, JobStatusRunning, JobPhaseRegistering).
		Where("ready_node_count > 0 AND expected_node_count >= ready_node_count").
		Order("updated_at ASC, id ASC").Limit(imageJobReconcileBatch).Find(&jobs).Error
	if err != nil {
		return err
	}
	for i := range jobs {
		if err := resumeReplicaPublication(ctx, &jobs[i]); err != nil {
			log.G(ctx).Warnf("recover publication of job %s: %v", jobs[i].JobID, err)
		}
	}
	return nil
}

func resumeReplicaPublication(ctx context.Context, job *models.TemplateImageJob) error {
	held, err := replicaLockHeld(ctx, job.JobID)
	if err != nil || held {
		return err
	}
	def, err := GetDefinition(ctx, job.TemplateID)
	if err != nil {
		return err
	}
	backend, err := constants.NormalizeSnapshotBackend(def.StorageBackend)
	if err != nil || backend != constants.SnapshotBackendXFS || def.Status != StatusPending ||
		job.RetryOfJobID != "" || job.ArtifactID == "" || def.RootfsArtifactID != job.ArtifactID {
		return nil
	}
	rows, err := ListReplicas(ctx, job.TemplateID)
	if err != nil {
		return err
	}
	var ready int32
	var replicas []ReplicaStatus
	for _, row := range rows {
		if row.LastJobID != job.JobID || row.ArtifactID != job.ArtifactID {
			continue
		}
		r := replicaModelToStatus(row)
		if isReplicaSchedulable(r) {
			ready++
		} else if r.Phase != ReplicaPhaseFailed {
			// A crashed worker may have persisted only an in-flight row.
			continue
		}
		replicas = append(replicas, r)
	}
	if ready < job.ReadyNodeCount {
		return fmt.Errorf("only %d of %d required replicas remain", ready, job.ReadyNodeCount)
	}
	early := job.ReadyNodeCount+job.FailedNodeCount < job.ExpectedNodeCount
	recovered := *job
	recovered.ReadyNodeCount = ready
	recovered.FailedNodeCount = int32(len(replicas)) - ready
	_, err = publishReplicaSet(ctx, &recovered, def.Version, replicas, early)
	return err
}
