// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
	replica, _ := createReplicaOnNode(ctx, target, "tpl", replicaReq(), replicaRunOptions{JobID: "job", TrackBuild: true})
	require.Equal(t, 1, called)
	require.Equal(t, ReplicaPhaseFailed, replica.Phase)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	transitioned, err := completeSnapshotJobTransition(canceled, "job", JobStatusFailed, []ReplicaStatus{replica}, map[string]any{"phase": JobPhaseCreatingTemplate, "error_message": "deadline exceeded"})
	require.NoError(t, err)
	require.True(t, transitioned)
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
	transitioned, err := completeSnapshotJobTransition(ctx, "job", JobStatusFailed, rows, map[string]any{"phase": JobPhaseSnapshotting, "result_json": `{"unrelated":"preserved"}`})
	require.NoError(t, err)
	require.True(t, transitioned)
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

func TestBuildLogNonRPCFailure(t *testing.T) {
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{AppSnapshotTimeoutInSec: 8}}
	})
	defer patches.Reset()
	for _, phase := range []string{JobPhaseCreatingTemplate, JobPhaseSnapshotting} {
		t.Run(phase, func(t *testing.T) {
			buildLogFixture(t)
			ctx := context.Background()
			transitioned, err := completeSnapshotJobTransition(ctx, "job", JobStatusFailed, []ReplicaStatus{{Status: ReplicaStatusReady}}, map[string]any{
				"phase": phase, "error_message": "replica summary update failed",
			})
			require.NoError(t, err)
			require.True(t, transitioned)
			job, err := GetTemplateImageJobInfo(ctx, "job")
			require.NoError(t, err)
			require.NotNil(t, job.Diagnostics)
			require.Equal(t, "FinalizeTemplate", job.Diagnostics.FailingStep)
			require.Zero(t, job.Diagnostics.BudgetMS)
		})
	}
}

func TestBuildLogControlPlaneErrorWithFailedReplica(t *testing.T) {
	buildLogFixture(t)
	ctx := context.Background()
	const cause = "bad interpreter ^M"
	rows := []ReplicaStatus{{buildTail: &buildTail{Availability: "available", Stderr: []string{cause}}}}
	transitioned, err := completeReplicaJobTransition(ctx, "job", rows, "PersistReplica", JobStatusFailed, map[string]any{
		"phase": JobPhaseCreatingTemplate, "error_message": "upsert failed",
	})
	require.NoError(t, err)
	require.True(t, transitioned)
	job, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, "PersistReplica", job.Diagnostics.FailingStep)
	require.Zero(t, job.Diagnostics.BudgetMS)
	require.Empty(t, job.Diagnostics.Cause)
	require.Empty(t, job.Diagnostics.Hint)
	page, err := ReadBuildLogs(ctx, "job", BuildLogQuery{Component: "container"})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, cause, page.Events[0].Message)
}

func stubBuildLogReader(t *testing.T, read func(context.Context, string, *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error)) {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{Grpc: &config.GrpcConf{}}}
	})
	patches.ApplyFunc(cubelet.GetTemplateBuildLogs, read)
}

func TestBuildLogLocalRedoOverReady(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	target := &node.Node{InsID: "n1", IP: "192.0.2.1"}
	require.NoError(t, db.Create(&models.TemplateReplica{
		TemplateID: "tpl", NodeID: target.ID(), NodeIP: target.IP, LastJobID: "previous", Phase: ReplicaPhaseReady, Status: ReplicaStatusReady,
	}).Error)
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job").Updates(map[string]any{
		"operation": JobOperationRedo, "phase": JobPhaseSnapshotting,
	}).Error)
	stubBuildLogReader(t, func(_ context.Context, addr string, req *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error) {
		return &pb.GetTemplateBuildLogsResponse{Stdout: []string{req.JobID + "@" + addr}}, nil
	})
	tracking := false
	stubNodeRPCs(t, func(string) (*pb.AppSnapshotResponse, error) {
		if !tracking {
			// A background backfill can carry the same job ID but must not
			// replace a healthy row or publish its own attempt.
			var existing models.TemplateReplica
			require.NoError(t, db.First(&existing).Error)
			require.Equal(t, "previous", existing.LastJobID)
			require.Equal(t, ReplicaPhaseReady, existing.Phase)
			return okSnapshot(), nil
		}
		page, err := ReadBuildLogs(ctx, "job", BuildLogQuery{Component: "container"})
		require.NoError(t, err)
		require.Len(t, page.Live, 1)
		require.Equal(t, "job@"+target.IP, page.Live[0].Message)
		return okSnapshot(), nil
	})
	createReplicaOnNode(ctx, target, "tpl", replicaReq(), replicaRunOptions{JobID: "job"})
	tracking = true
	replica, _ := createReplicaOnNode(ctx, target, "tpl", replicaReq(), replicaRunOptions{JobID: "job", TrackBuild: true})
	require.Equal(t, ReplicaStatusReady, replica.Status)
}

func TestBuildLogSharedLiveRead(t *testing.T) {
	var calls atomic.Int32
	stubBuildLogReader(t, func(_ context.Context, _ string, req *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error) {
		calls.Add(1)
		return &pb.GetTemplateBuildLogsResponse{Stdout: []string{req.JobID}}, nil
	})
	patch := gomonkey.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	defer patch.Reset()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		job := &models.TemplateImageJob{Operation: JobOperationCommit, JobID: "shared", NodeID: "n", NodeIP: "192.0.2.2"}
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				tails, _ := activeTails(ctx, job, "")
				if len(tails) != 1 || len(tails[0].Stdout) != 1 || tails[0].Stdout[0] != job.JobID {
					t.Error("missing live output")
				}
			})
		}
		wg.Wait()
		require.Equal(t, int32(1), calls.Load())
		time.Sleep(1100 * time.Millisecond)
		activeTails(ctx, job, "")
		require.Equal(t, int32(2), calls.Load())
		time.Sleep(1100 * time.Millisecond)
	})
}

func TestBuildLogLineWithoutNode(t *testing.T) {
	e := BuildEvent{Level: "info", Component: "CubeMaster", Phase: "READY", Message: "Build READY"}
	require.Equal(t, "[info] [CubeMaster] [READY] Build READY", e.Line())
}

func TestBuildLogCommitPanic(t *testing.T) {
	buildLogFixture(t)
	writes := stubCommitJob(t, commitJobStubs{
		commit: func(string) (*pb.CommitSandboxResponse, error) { panic("RPC interrupted") },
	})
	stubBuildLogReader(t, func(context.Context, string, *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error) {
		return &pb.GetTemplateBuildLogsResponse{Stderr: []string{"commit failure"}}, nil
	})
	create, stored := newCommitFixtureRequests()
	runTemplateCommitJob(context.Background(), "job", "sb", "n", "192.0.2.1", create, stored)
	last := writes.writes[len(writes.writes)-1]
	require.Equal(t, JobStatusFailed, last["status"])
	raw, _ := last["result_json"].(string)
	report := reportForJob(&models.TemplateImageJob{ResultJSON: raw})
	require.Equal(t, "CommitSandbox", report.Step)
	require.Len(t, report.Tails, 1)
	require.Equal(t, []string{"commit failure"}, report.Tails[0].Stderr)
}

func TestBuildLogPartiallyReady(t *testing.T) {
	buildLogFixture(t)
	ctx := context.Background()
	rows := []ReplicaStatus{
		{Status: ReplicaStatusReady},
		{Status: ReplicaStatusFailed, buildTail: &buildTail{
			NodeID: "node-b", Availability: "available", Stderr: []string{"/app/start.sh: bad interpreter"},
		}},
	}
	transitioned, err := completeSnapshotJobTransition(ctx, "job", JobStatusReady, rows, map[string]any{
		"phase": JobPhaseReady, "template_status": StatusPartiallyReady,
	})
	require.NoError(t, err)
	require.True(t, transitioned)
	job, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, JobStatusReady, job.Status)
	require.NotNil(t, job.Diagnostics)
	require.Equal(t, "AppSnapshot", job.Diagnostics.FailingStep)
	require.Contains(t, job.Diagnostics.Cause, "node-b")
	require.Contains(t, job.Diagnostics.Hint, "CRLF")
}
