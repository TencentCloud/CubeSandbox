// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
)

func TestMarkDefinitionFailedOnPersistErr(t *testing.T) {
	persistErr := errors.New("invalid connection")
	for _, tc := range []struct {
		name, status string
	}{
		{"force deleted", ""},
		{"no longer pending", StatusReady},
		{"caller canceled", StatusPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newPublishCreateFailedTestDB(t)
			if tc.status != "" {
				insertTemplate(t, db, "tpl-1", tc.status, "")
			}
			insertImageJob(t, db, &models.TemplateImageJob{
				JobID: "job-1", TemplateID: "tpl-1", Operation: JobOperationCreate, Status: JobStatusRunning,
			})
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			msg, err := markDefinitionFailedOnPersistErr(ctx, "tpl-1", "job-1", 1, persistErr)
			require.Equal(t, persistErr, err)
			require.Equal(t, "failed to persist replica records on up to 1 target node(s); see CubeMaster logs for job job-1", msg)
			def, err := GetDefinition(t.Context(), "tpl-1")
			switch tc.status {
			case "":
				require.ErrorIs(t, err, ErrTemplateNotFound)
			case StatusReady:
				require.NoError(t, err)
				require.Equal(t, StatusReady, def.Status)
			case StatusPending:
				require.NoError(t, err)
				require.Equal(t, StatusFailed, def.Status)
			}
		})
	}
}

func TestFinishTemplateImageJobAfterArtifact_PersistErr(t *testing.T) {
	const (
		templateID = "tpl-persist"
		jobID      = "job-persist"
		publicMsg  = "failed to persist replica records on up to 2 target node(s); see CubeMaster logs for job job-persist"
	)
	persistErr := errors.New("Error 1045: Access denied for 'cube'@'10.0.0.5' [table=template_replicas]")
	publishErr := errors.New("database connection timeout")
	for _, tc := range []struct {
		name                            string
		fresh, redo, swept, failPublish bool
	}{
		{name: "fresh artifact", fresh: true},
		{name: "adopted artifact"},
		{name: "TC already failed the job", swept: true},
		{name: "definition write failed", fresh: true, failPublish: true},
		{name: "TC forwarded redo", redo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newPublishCreateFailedTestDB(t)
			job := &models.TemplateImageJob{
				TemplateID: templateID, JobID: jobID, Operation: JobOperationCreate, Status: JobStatusRunning,
				ResultJSON: `{"artifact":"previous"}`,
			}
			if tc.redo {
				job.Operation = JobOperationRedo
				insertTemplate(t, db, templateID, StatusReady, "")
			}
			if tc.swept {
				job.Status, job.ErrorMessage = JobStatusFailed, "timed out"
			}
			insertImageJob(t, db, job)

			// Both nodes report READY, but only one INSERT reaches the database.
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail_replica", func(tx *gorm.DB) {
				if replica, ok := tx.Statement.Dest.(*models.TemplateReplica); ok && replica.NodeID == "node-b" {
					tx.AddError(persistErr)
				}
			}))
			if tc.failPublish {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail_definition", func(tx *gorm.DB) {
					if tx.Statement.Table == constants.TemplateDefinitionTableName {
						tx.AddError(publishErr)
					}
				}))
			}

			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(distributeRootfsArtifact, func(context.Context, *types.CreateTemplateFromImageReq, *types.CreateCubeSandboxReq, *models.RootfsArtifact, string, string) ([]*node.Node, int32, int32, int32, error) {
				return []*node.Node{{InsID: "node-a"}, {InsID: "node-b"}}, 2, 2, 0, nil
			})
			patches.ApplyFunc(createReplicaOnNode, func(_ context.Context, n *node.Node, _ string, _ *types.CreateCubeSandboxReq, _ replicaRunOptions) (ReplicaStatus, string) {
				return ReplicaStatus{NodeID: n.ID(), Status: ReplicaStatusReady}, ""
			})
			patches.ApplyFunc(prepareRedoTemplateReplicas, func(context.Context, string, string, []models.TemplateReplica, []*node.Node, string) error {
				return nil
			})
			patches.ApplyFunc(finalizeTemplateReplicas, func(context.Context, string, string, string, string, []ReplicaStatus) (*TemplateInfo, string, error) {
				t.Fatal("must not finalize unpersisted READY replicas")
				return nil, "", nil
			})
			cleaned := false
			patches.ApplyFunc(cleanupFailedRootfsArtifact, func(context.Context, *models.RootfsArtifact, string, string) error {
				cleaned = true
				return nil
			})
			var events []string
			patches.ApplyFunc(PublishTemplateBuildFailedForJob, func(_ context.Context, id string) {
				events = append(events, id)
			})

			ctx := t.Context()
			req := &types.CreateTemplateFromImageReq{TemplateID: templateID, InstanceType: "cubebox"}
			generated := &types.CreateCubeSandboxReq{
				InstanceType: req.InstanceType, Annotations: map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: templateID},
			}
			err := finishTemplateImageJobAfterArtifact(ctx, jobID, req, &models.RootfsArtifact{ArtifactID: "art-1"}, generated, tc.fresh)
			require.ErrorIs(t, err, persistErr)
			require.Equal(t, tc.fresh, cleaned)
			if tc.failPublish {
				require.ErrorIs(t, err, publishErr)
			}

			def, readErr := GetDefinition(ctx, templateID)
			require.NoError(t, readErr)
			switch {
			case tc.redo:
				require.Equal(t, StatusReady, def.Status)
				require.Empty(t, def.LastError)
			case tc.failPublish:
				require.Equal(t, StatusPending, def.Status)
			default:
				require.Equal(t, StatusFailed, def.Status)
				require.Equal(t, publicMsg, def.LastError)
				if !tc.fresh {
					rows, listErr := ListReplicas(ctx, templateID)
					require.NoError(t, listErr)
					require.Len(t, rows, 1)
					require.Equal(t, ReplicaStatusReady, rows[0].Status)
					targets := &templateCleanupTargets{Definition: def, Replicas: rows}
					require.True(t, targets.shouldCheckInUse())
				}
			}
			row, readErr := getTemplateImageJobRecordByID(ctx, jobID)
			require.NoError(t, readErr)
			require.Equal(t, JobStatusFailed, row.Status)
			if tc.swept {
				require.Equal(t, job.ErrorMessage, row.ErrorMessage)
				require.Equal(t, job.ResultJSON, row.ResultJSON)
				require.Empty(t, events)
				return
			}
			require.Equal(t, []string{jobID}, events)
			require.Equal(t, StatusFailed, row.TemplateStatus)
			require.Equal(t, "PersistReplica", reportForJob(row).Step)
			require.Contains(t, row.ResultJSON, `"artifact":"previous"`)
			switch {
			case tc.redo:
				require.Equal(t, err.Error(), row.ErrorMessage)
			case tc.failPublish:
				require.Equal(t, publicMsg+"; template status could not be updated", row.ErrorMessage)
			default:
				require.Equal(t, publicMsg, row.ErrorMessage)
			}
		})
	}
}
