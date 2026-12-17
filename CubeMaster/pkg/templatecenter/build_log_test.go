// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func buildLogFixture(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	old := store.db
	t.Cleanup(func() { store.db = old; pool.Close() })
	store.db = db
	require.NoError(t, db.AutoMigrate(&models.TemplateImageJob{}, &models.TemplateReplica{}))
	require.NoError(t, db.Create(&models.TemplateImageJob{JobID: "job", TemplateID: "tpl", Status: JobStatusRunning, Operation: JobOperationCreate, Phase: JobPhaseCreatingTemplate, ResultJSON: `{"artifact":9876543210987654321}`}).Error)
	return db
}

func TestBuildLogSnapshotTimeout(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	target := &node.Node{InsID: "n1", IP: "192.0.2.1"}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{AppSnapshotTimeoutInSec: 8, Grpc: &config.GrpcConf{}}}
	})
	stubNodeRPCs(t, func(string) (*pb.AppSnapshotResponse, error) { return nil, context.DeadlineExceeded })
	var called int
	patches.ApplyFunc(cubelet.GetTemplateBuildLogs, func(c context.Context, addr string, r *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error) {
		called++
		require.NoError(t, c.Err())
		require.Equal(t, target.IP, addr)
		require.Equal(t, "job", r.JobID)
		var active models.TemplateReplica
		require.NoError(t, db.Where("last_job_id = ?", "job").First(&active).Error)
		require.Equal(t, ReplicaPhaseSnapshotting, active.Phase)
		return &pb.GetTemplateBuildLogsResponse{Stderr: []string{"Traceback /app/server.py:13", "bash: /app/start.sh: /bin/bash^M: bad interpreter"}}, nil
	})
	replica, _ := createReplicaOnNode(ctx, target, "tpl", replicaReq(), replicaRunOptions{JobID: "job"})
	require.Equal(t, 1, called)
	require.Equal(t, ReplicaPhaseFailed, replica.Phase)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, completeSnapshotJob(canceled, "job", []ReplicaStatus{replica}, map[string]any{"status": JobStatusFailed, "phase": JobPhaseCreatingTemplate, "error_message": "deadline exceeded"}))
	record, err := getTemplateImageJobRecordByID(ctx, "job")
	require.NoError(t, err)
	require.Contains(t, record.ResultJSON, "9876543210987654321")
	job, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.NotNil(t, job.Diagnostics)
	require.Equal(t, int64(8000), job.Diagnostics.BudgetMS)
	require.Contains(t, job.Diagnostics.Hint, "CRLF")
	require.Contains(t, job.Diagnostics.Cause, "/app/start.sh")
	require.Contains(t, job.Diagnostics.Stderr[0], "server.py:13")
	require.Equal(t, "distribute", job.Diagnostics.LastCompletedStep)
	require.Equal(t, "AppSnapshot", job.Diagnostics.FailingStep)
	require.Equal(t, 1, called)
}

func TestBuildLogCursorAcrossReplicas(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	first, err := ReadBuildLogs(ctx, "job", BuildLogQuery{})
	require.NoError(t, err)
	require.Equal(t, uint64(1), first.NextCursor)
	require.NotEmpty(t, first.Live)
	rows := []ReplicaStatus{}
	for i := range 3 {
		rows = append(rows, ReplicaStatus{buildTail: &buildTail{NodeID: fmt.Sprintf("n%d", i), Availability: "available", Stdout: []string{"launch"}, Stderr: []string{"module not found", "exit"}}})
	}
	require.NoError(t, completeSnapshotJob(ctx, "job", rows, map[string]any{"status": JobStatusFailed, "phase": JobPhaseSnapshotting, "result_json": `{"unrelated":"preserved"}`}))
	q := BuildLogQuery{TemplateID: "tpl", Limit: 2, Since: first.NextCursor}
	var all []BuildEvent
	for {
		p, err := ReadBuildLogs(ctx, "job", q)
		require.NoError(t, err)
		require.Greater(t, p.NextCursor, q.Since)
		require.Len(t, p.Lines, len(p.Events))
		all = append(all, p.Events...)
		if !p.HasMore {
			break
		}
		q.Since = p.NextCursor
	}
	require.Len(t, all, 10)
	require.NotContains(t, all[0].Message, "distribute")
	require.Equal(t, "Build FAILED", all[9].Message)
	for i, e := range all {
		require.Equal(t, uint64(i+2), e.ID)
	}
	page, err := ReadBuildLogs(ctx, "job", BuildLogQuery{Node: "n1", Component: "container", Level: "error", Offset: 1})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, "exit", page.Events[0].Message)
	var job models.TemplateImageJob
	require.NoError(t, db.First(&job).Error)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(job.ResultJSON), &fields))
	require.Equal(t, `"preserved"`, string(fields["unrelated"]))
}

func TestBuildLogCommitWithOlderCubelet(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job").Update("operation", JobOperationCommit).Error)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{Grpc: &config.GrpcConf{}}}
	})
	patches.ApplyFunc(cubelet.GetTemplateBuildLogs, func(context.Context, string, *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error) {
		return nil, status.Error(codes.Unimplemented, "old server")
	})
	require.NoError(t, recordCommitFailure(ctx, "job", "a", "192.0.2.1", map[string]any{"status": JobStatusFailed, "phase": JobPhaseSnapshotting}))
	job, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, "unsupported", job.Diagnostics.Availability)
	require.Equal(t, "CommitSandbox", job.Diagnostics.FailingStep)
	require.Equal(t, commitSandboxRPCTimeout.Milliseconds(), job.Diagnostics.BudgetMS)
}

func TestBuildLogScope(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	md, _ := metadata.FromOutgoingContext(buildContext(ctx, "job"))
	require.Equal(t, []string{"job"}, md.Get(pb.BuildJobMetadata))
	for _, q := range []BuildLogQuery{{Limit: 501}, {Since: 1, Offset: 1}, {Offset: -1}} {
		_, err := ReadBuildLogs(ctx, "job", q)
		require.ErrorIs(t, err, ErrInvalidLogQuery)
	}
	for _, id := range []string{"job", "absent"} {
		_, err := ReadBuildLogs(ctx, id, BuildLogQuery{TemplateID: "wrong"})
		require.ErrorIs(t, err, ErrTemplateImageJobNotFound)
	}
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job").Update("operation", JobOperationSnapshotDelete).Error)
	_, err := ReadBuildLogs(ctx, "job", BuildLogQuery{})
	require.ErrorIs(t, err, ErrTemplateImageJobNotFound)
}
