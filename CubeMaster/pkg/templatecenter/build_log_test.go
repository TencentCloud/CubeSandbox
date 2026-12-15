// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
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
	require.NoError(t, db.AutoMigrate(&models.TemplateImageJob{}, &BuildEvent{}))
	for _, id := range []string{"job", "other"} {
		require.NoError(t, db.Create(&models.TemplateImageJob{JobID: id, TemplateID: "tpl", Status: JobStatusRunning, Operation: JobOperationCreate, Phase: JobPhaseBuildingExt4}).Error)
	}
	return db
}

func TestBuildLogDeadlinePreservesCause(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	require.True(t, RecordBuildStep(ctx, "job", basetypes.BuildStepUpload, true))
	require.False(t, RecordBuildStep(ctx, "job", "sensitive-value", true))
	require.NoError(t, updateTemplateImageJob(ctx, "job", map[string]any{"phase": JobPhaseCreatingTemplate}))
	a := &node.Node{InsID: "node-a", IP: "192.0.2.1"}
	_, ok := nodeDiagnostic("job", a, "stderr", "sensitive-value")
	require.False(t, ok)
	_, ok = nodeDiagnostic("job", a, "sensitive-value", "accepted")
	require.False(t, ok)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	e, ok := nodeDiagnostic("job", a, "stderr", "crlf_interpreter")
	require.True(t, ok)
	recordBuildEvent(canceled, e)
	recordBuildEvent(canceled, BuildEvent{JobID: "job", Component: "Cubelet", Phase: JobPhaseCreatingTemplate, Level: "error", BudgetMS: 300000, NodeID: a.ID(), NodeIP: a.HostIP(), Message: "Snapshot deadline exceeded"})
	recordTransition(ctx, "other", "CubeMaster", map[string]any{"status": JobStatusFailed, "phase": "sensitive-value"})
	require.NoError(t, updateTemplateImageJob(canceled, "job", map[string]any{"status": JobStatusFailed, "phase": JobPhaseCreatingTemplate, "error_message": "context deadline exceeded"}))
	info, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.NotNil(t, info.Diagnostics)
	require.Equal(t, basetypes.BuildStepUpload, info.Diagnostics.LastCompletedStep)
	require.Equal(t, "AppSnapshot", info.Diagnostics.FailingStep)
	require.EqualValues(t, 300000, info.Diagnostics.BudgetMS)
	require.Contains(t, info.Diagnostics.Hint, "^M")
	require.Len(t, info.Diagnostics.Stderr, 1)
	require.Contains(t, info.Diagnostics.Stderr[0], "node-a 192.0.2.1")
	require.Contains(t, info.ErrorMessage, "last completed")
	require.Contains(t, info.ErrorMessage, "^M")
	copy := cloneTemplateImageJobInfo(info)
	copy.Diagnostics.Stderr[0] = "changed"
	require.NotEqual(t, copy.Diagnostics.Stderr, info.Diagnostics.Stderr)
	var all []BuildEvent
	require.NoError(t, db.Find(&all).Error)
	raw, err := json.Marshal(all)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "sensitive-value")
}

func TestBuildLogCursorAcrossReplicas(t *testing.T) {
	buildLogFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for n := 0; n < 8; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			target := &node.Node{InsID: fmt.Sprintf("node-%d", n), IP: fmt.Sprintf("192.0.2.%d", n+1)}
			for _, code := range []string{"accepted", "envd_started", "permission_denied"} {
				stream := "stderr"
				if code == "accepted" {
					stream = ""
				}
				e, _ := nodeDiagnostic("job", target, stream, code)
				recordBuildEvent(ctx, e)
			}
		}(n)
	}
	wg.Wait()
	RecordBuildStep(ctx, "other", basetypes.BuildStepUpload, true)
	var cursor uint64
	total := 0
	for {
		page, err := ReadBuildLogs(ctx, "job", BuildLogQuery{Since: cursor, Limit: 5})
		require.NoError(t, err)
		require.Len(t, page.Lines, len(page.Events))
		for _, e := range page.Events {
			require.Greater(t, e.ID, cursor)
			require.Equal(t, "job", e.JobID)
			cursor = e.ID
			total++
		}
		require.Equal(t, cursor, page.NextCursor)
		if !page.HasMore {
			break
		}
	}
	require.Equal(t, 24, total)
	for _, nodeFilter := range []string{"node-1", "192.0.2.2"} {
		page, err := ReadBuildLogs(ctx, "job", BuildLogQuery{Node: nodeFilter, Component: "container", Level: "error"})
		require.NoError(t, err)
		require.Len(t, page.Events, 1)
		require.Equal(t, "node-1", page.Events[0].NodeID)
	}
	empty, err := ReadBuildLogs(ctx, "job", BuildLogQuery{Since: cursor})
	require.NoError(t, err)
	require.Empty(t, empty.Events)
	require.Equal(t, cursor, empty.NextCursor)
	require.Equal(t, "available", empty.Availability)
	_, err = ReadBuildLogs(ctx, "job", BuildLogQuery{Since: 1, Offset: 1})
	require.ErrorIs(t, err, ErrInvalidLogQuery)
}

func TestBuildLogRetentionProtectsActiveJobs(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	t.Setenv("CUBE_TEMPLATE_BUILD_LOG_RETENTION", "1h")
	for _, id := range []string{"job", "other"} {
		RecordBuildStep(ctx, id, basetypes.BuildStepUpload, true)
	}
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "other").Update("status", JobStatusReady).Error)
	old := time.Now().Add(-24 * time.Hour)
	require.NoError(t, db.Model(&BuildEvent{}).Where("id > 0").UpdateColumn("created_at", old).Error)
	require.NoError(t, purgeBuildLogs(ctx))
	page, err := ReadBuildLogs(ctx, "other", BuildLogQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("id > 0").UpdateColumn("updated_at", old).Error)
	require.NoError(t, purgeBuildLogs(ctx))
	page, err = ReadBuildLogs(ctx, "job", BuildLogQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	page, err = ReadBuildLogs(ctx, "other", BuildLogQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Events)
	require.Equal(t, "expired", page.Availability)
}

func TestBuildLogRedoReportsAppSnapshot(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job").Updates(map[string]any{
		"operation": JobOperationRedo, "status": JobStatusFailed, "phase": JobPhaseSnapshotting,
	}).Error)
	info, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, "AppSnapshot", info.Diagnostics.FailingStep)
}

func TestBuildLogCauseSurvivesLaterReplicaNoise(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	a := &node.Node{InsID: "a", IP: "192.0.2.1"}
	e, ok := nodeDiagnostic("job", a, "stderr", "crlf_interpreter")
	require.True(t, ok)
	recordBuildEvent(ctx, e)
	recordBuildEvent(ctx, BuildEvent{JobID: "job", Phase: JobPhaseCreatingTemplate, Component: "Cubelet", Level: "error", Message: "Snapshot deadline exceeded", NodeID: "a", BudgetMS: 300000})
	for i := 0; i < 16; i++ {
		b := &node.Node{InsID: fmt.Sprintf("other-%d", i)}
		msg, _ := nodeDiagnostic("job", b, "stderr", "envd_failed")
		recordBuildEvent(ctx, msg)
	}
	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job").Update("phase", JobPhaseCreatingTemplate).Error)
	require.NoError(t, updateTemplateImageJob(ctx, "job", map[string]any{"status": JobStatusFailed, "phase": JobPhaseCreatingTemplate, "error_message": "rpc error: code = DeadlineExceeded desc = timeout"}))
	info, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.NotNil(t, info.Diagnostics)
	require.Contains(t, info.Diagnostics.Hint, "^M")
	require.EqualValues(t, 300000, info.Diagnostics.BudgetMS)
	require.Contains(t, info.ErrorMessage, "^M")
	require.Len(t, info.Diagnostics.Stderr, 8)
}

func TestBuildLogQueryChecksTemplateBeforeReading(t *testing.T) {
	db := buildLogFixture(t)
	ctx := context.Background()
	require.NoError(t, db.Migrator().DropTable(&BuildEvent{}))
	for _, id := range []string{"job", "unknown"} {
		_, err := ReadBuildLogs(ctx, id, BuildLogQuery{TemplateID: "another-template"})
		require.ErrorIs(t, err, ErrTemplateImageJobNotFound)
	}
	// Log storage is optional for the operation itself.
	err := updateTemplateImageJob(ctx, "job", map[string]any{"status": JobStatusFailed, "phase": JobPhaseCreatingTemplate, "error_message": "context deadline exceeded"})
	require.NoError(t, err)
	info, err := GetTemplateImageJobInfo(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, JobStatusFailed, info.Status)
	require.Equal(t, "unavailable", info.Diagnostics.Availability)
}

func TestBuildLogQueueDrainsInOrderWithoutBlockingRPC(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	var ids []uint64
	send, flush := buildLogQueue(func(batch []BuildEvent) {
		if len(ids) == 0 {
			close(started)
			<-gate
		}
		for _, e := range batch {
			ids = append(ids, e.ID)
		}
	})
	send(BuildEvent{ID: 1})
	<-started
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for i := uint64(2); i <= 160; i++ {
			send(BuildEvent{ID: i})
		}
	}()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Error("writer blocked RPC receiver")
	}
	close(gate)
	<-sent
	flush()
	flush()
	require.Len(t, ids, 160)
	for i, id := range ids {
		require.Equal(t, uint64(i+1), id)
	}
}
