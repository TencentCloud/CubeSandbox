// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BuildEvent stores only control-plane identifiers and controlled vocabulary.
// Never put raw status messages, RPC errors, command lines or env in an event.
type BuildEvent struct {
	ID        uint64    `json:"cursor" gorm:"primaryKey"`
	JobID     string    `json:"-"`
	CreatedAt time.Time `json:"ts"`
	Component string    `json:"component"`
	Code      string    `json:"code,omitempty"`
	Phase     string    `json:"phase"`
	Step      string    `json:"step,omitempty"`
	Level     string    `json:"level"`
	NodeID    string    `json:"nodeID,omitempty"`
	NodeIP    string    `json:"nodeIP,omitempty"`
	Stream    string    `json:"stream,omitempty"`
	Message   string    `json:"message"`
	BudgetMS  int64     `json:"budgetMs,omitempty"`
}

func (BuildEvent) TableName() string { return "t_cube_template_build_event" }

type BuildLogQuery struct {
	TemplateID string `form:"template_id"`
	Since      uint64 `form:"since"`
	Limit      int    `form:"limit"`
	Offset     int    `form:"offset"`
	Component  string `form:"component"`
	Node       string `form:"node"`
	Level      string `form:"level"`
}

type BuildLogPage struct {
	TemplateID   string       `json:"templateID"`
	Phase        string       `json:"phase"`
	Progress     int32        `json:"progress"`
	JobStatus    string       `json:"-"`
	Events       []BuildEvent `json:"events"`
	Lines        []string     `json:"lines"`
	NextCursor   uint64       `json:"nextCursor"`
	HasMore      bool         `json:"hasMore"`
	Availability string       `json:"availability"`
}

// Serialize ID allocation per job, not globally: a reader advancing to ID n
// must never miss an earlier uncommitted insert on another Master.
func recordBuildEvent(ctx context.Context, e BuildEvent) {
	recordBuildEvents(ctx, []BuildEvent{e})
}

func recordBuildEvents(ctx context.Context, events []BuildEvent) {
	if len(events) == 0 || events[0].JobID == "" || !isReady() {
		return
	}
	id := events[0].JobID
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	err := store.db.WithContext(bounded).Transaction(func(tx *gorm.DB) error {
		var job models.TemplateImageJob
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("job_id = ?", id).First(&job).Error; err != nil {
			return err
		}
		return tx.Create(&events).Error
	})
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		log.G(ctx).Warnf("cannot persist build event for job %s: %v", id, err)
	}
}

func recordTransition(ctx context.Context, id, component string, values map[string]any) {
	if event, ok := transitionEvent(id, component, values); ok {
		recordBuildEvent(ctx, event)
	}
}

func transitionEvent(id, component string, values map[string]any) (BuildEvent, bool) {
	phase, _ := values["phase"].(string)
	status, _ := values["status"].(string)
	switch phase {
	case JobPhasePulling, JobPhaseUnpacking, JobPhaseBuildingExt4, JobPhaseGeneratingJSON, JobPhaseDistributing, JobPhaseCreatingTemplate, JobPhaseSnapshotting, JobPhaseRegistering, JobPhaseReady:
	default:
		if status != JobStatusFailed && status != JobStatusReady && status != JobStatusBuilt {
			return BuildEvent{}, false
		}
		phase = "BUILD"
	}
	e := BuildEvent{JobID: id, Phase: phase, Component: component, Level: "info", Message: "Entered " + phase}
	switch status {
	case JobStatusFailed:
		e.Level = "error"
		e.Message = "Build failed"
	case JobStatusReady:
		e.Message = "Build ready"
	case JobStatusBuilt:
		e.Message = "Image build completed"
	}
	return e, true
}

// Follow clients stop on a terminal status. Publish its event in the same
// transaction so the last page cannot race the insert. The job UPDATE already
// holds the per-job lock used by recordBuildEvents.
func writeJobTransition(ctx context.Context, id, component string, values map[string]any, update func(*gorm.DB) error) error {
	db := store.db.WithContext(ctx)
	status, _ := values["status"].(string)
	if !templateJobTerminal(status) {
		if err := update(db); err != nil {
			return err
		}
		recordTransition(ctx, id, component, values)
		return nil
	}

	event, _ := transitionEvent(id, component, values)
	var insertErr error
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := update(tx); err != nil {
			return err
		}
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		insertErr = tx.WithContext(bounded).Create(&event).Error
		return insertErr
	})
	if insertErr != nil {
		// The transaction rolled back. Retry only the guarded status write
		// when the optional log store is unavailable (e.g. during upgrade).
		log.G(ctx).Warnf("cannot persist terminal build event for job %s: %v", id, insertErr)
		return update(db)
	}
	return err
}

func recordDistributionStep(ctx context.Context, id, step string) {
	recordBuildEvent(ctx, BuildEvent{JobID: id, Phase: JobPhaseDistributing, Component: "CubeMaster",
		Step: step, Code: "step_completed", Level: "info", Message: "Completed " + step})
}

// RecordBuildStep accepts only step names defined in the shared progress API.
func RecordBuildStep(ctx context.Context, id, step string, complete bool) bool {
	switch step {
	case basetypes.BuildStepApplyLayers, basetypes.BuildStepMkfs, basetypes.BuildStepE2fsck, basetypes.BuildStepResize, basetypes.BuildStepVerify, basetypes.BuildStepSHA256, basetypes.BuildStepUpload:
	default:
		return false
	}
	code, msg := "step_started", "Started "+step
	if complete {
		code, msg = "step_completed", "Completed "+step
	}
	recordBuildEvent(ctx, BuildEvent{JobID: id, Phase: JobPhaseBuildingExt4, Component: "CubeTemplateCenter", Step: step, Code: code, Level: "info", Message: msg})
	return true
}

var buildDiagnostics = map[string]string{
	"accepted":            "Snapshot request accepted",
	"legacy":              "Node does not support live build diagnostics",
	"crlf_interpreter":    "Bad interpreter (^M): convert the entrypoint shebang to LF",
	"bad_interpreter":     "Bad interpreter: check the shebang and installed interpreter",
	"interpreter_missing": "Required file not found: check the interpreter path and shebang for CRLF line endings",
	"exec_format":         "Executable format error: check the image architecture",
	"permission_denied":   "Permission denied: check executable permissions",
	"command_missing":     "Command not found: check the image and PATH",
	"file_missing":        "File or directory not found",
	"envd_started":        "envd started",
	"envd_failed":         "envd failed to start or exited unexpectedly",
	"entrypoint_exec":     "Executing the user entrypoint",
	"address_in_use":      "Address already in use",
	"out_of_memory":       "Out of memory",
	"rotated":             "Log rotated",
	"truncated":           "Log truncated",
	"redacted":            "[unclassified output redacted]",
}

func nodeDiagnostic(jobID string, target *node.Node, stream, code string) (BuildEvent, bool) {
	msg, known := buildDiagnostics[code]
	if !known || (stream != "" && stream != "stderr" && stream != "stdout") {
		return BuildEvent{}, false
	}
	e := BuildEvent{JobID: jobID, Component: "Cubelet", NodeID: target.ID(), NodeIP: target.HostIP(), Phase: JobPhaseCreatingTemplate, Stream: stream, Code: code, Message: msg, Level: "info"}
	if stream != "" {
		e.Component = "container"
	}
	switch code {
	case "envd_started":
		e.Component = "envd"
	case "envd_failed":
		e.Component = "envd"
		e.Level = "error"
	case "legacy", "rotated", "truncated":
		e.Level = "warn"
	case "accepted", "entrypoint_exec":
	case "redacted":
		if stream == "stderr" {
			e.Level = "warn"
		}
	default:
		e.Level = "error"
	}
	return e, true
}

func buildLogRetention() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("CUBE_TEMPLATE_BUILD_LOG_RETENTION")); err == nil && d > 0 {
		return d
	}
	return 7 * 24 * time.Hour
}

func purgeBuildLogs(ctx context.Context) error {
	db := store.db.WithContext(ctx)
	// Active jobs are protected regardless of age. Also reap events whose job
	// was purged after the retention window.
	keep := db.Unscoped().Table(constants.TemplateImageJobTableName).Select("job_id").
		Where("updated_at >= ? OR (deleted_at IS NULL AND status NOT IN ?)", time.Now().Add(-buildLogRetention()), []string{JobStatusReady, JobStatusFailed})
	var ids []uint64
	if err := db.Model(&BuildEvent{}).Where("created_at < ? AND job_id NOT IN (?)", time.Now().Add(-buildLogRetention()), keep).Order("id").Limit(2000).Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	return db.Delete(&BuildEvent{}, ids).Error
}

func ReadBuildLogs(ctx context.Context, jobID string, q BuildLogQuery) (BuildLogPage, error) {
	page := BuildLogPage{NextCursor: q.Since, Availability: "available", Events: []BuildEvent{}, Lines: []string{}}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Since > math.MaxInt64 || q.Limit < 1 || q.Limit > 500 || q.Offset < 0 || q.Offset > 100000 || (q.Since != 0 && q.Offset != 0) {
		return page, ErrInvalidLogQuery
	}
	// Polling must not depend on Redis, artifact lookups or the status DTO.
	// Check the parent scope before querying any events.
	if !isReady() {
		return page, ErrTemplateStoreNotInitialized
	}
	var job models.TemplateImageJob
	err := store.db.WithContext(ctx).Select("job_id", "template_id", "status", "phase", "progress", "updated_at").Where("job_id = ?", jobID).First(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return page, ErrTemplateImageJobNotFound
	}
	if err != nil {
		return page, err
	}
	if job.JobID != jobID || (q.TemplateID != "" && q.TemplateID != job.TemplateID) {
		return page, ErrTemplateImageJobNotFound
	}
	page.TemplateID, page.JobStatus, page.Phase, page.Progress = job.TemplateID, job.Status, job.Phase, job.Progress
	base := store.db.WithContext(ctx).Model(&BuildEvent{}).Where("job_id = ?", jobID)
	query := base.Session(&gorm.Session{}).Where("id > ?", q.Since)
	if q.Component != "" {
		query = query.Where("component = ?", q.Component)
	}
	if q.Node != "" {
		query = query.Where("(node_id = ? OR node_ip = ?)", q.Node, q.Node)
	}
	if q.Level != "" {
		query = query.Where("level = ?", q.Level)
	}
	if err := query.Order("id ASC").Offset(q.Offset).Limit(q.Limit + 1).Find(&page.Events).Error; err != nil {
		return page, err
	}
	if len(page.Events) > q.Limit {
		page.HasMore = true
		page.Events = page.Events[:q.Limit]
	}
	if len(page.Events) == 0 {
		// A follow request at the end of the stream only needs an existence check.
		var ids []uint64
		if err := base.Limit(1).Pluck("id", &ids).Error; err != nil {
			return page, err
		}
		if len(ids) == 0 {
			page.Availability = "unavailable"
			if (job.Status == JobStatusReady || job.Status == JobStatusFailed) && job.UpdatedAt.Before(time.Now().Add(-buildLogRetention())) {
				page.Availability = "expired"
			}
		}
	}
	for _, e := range page.Events {
		page.NextCursor = e.ID
		page.Lines = append(page.Lines, e.Line())
	}
	return page, nil
}

var ErrInvalidLogQuery = errors.New("invalid build log pagination")

func (e BuildEvent) Line() string {
	return fmt.Sprintf("[%s] [%s] [%s] %s %s", e.Level, e.Component, e.Phase, strings.TrimSpace(e.NodeID+" "+e.NodeIP), e.Message)
}

func buildDiagnosticsForJob(ctx context.Context, job *models.TemplateImageJob) *types.BuildDiagnostics {
	d := &types.BuildDiagnostics{Phase: job.Phase, Availability: "unavailable"}
	// Keep independent tails. A burst of replica failures must not displace
	// stderr or the last successful step of the build.
	q := store.db.WithContext(ctx).Model(&BuildEvent{}).Where("job_id = ?", job.JobID)
	for _, filter := range []struct {
		where, value string
		dest         *[]string
	}{
		{"level = ?", "error", &d.Errors}, {"stream = ?", "stderr", &d.Stderr},
	} {
		var events []BuildEvent
		if err := q.Session(&gorm.Session{}).Where(filter.where, filter.value).Order("id DESC").Limit(8).Find(&events).Error; err != nil {
			return d
		}
		for _, e := range events {
			d.Availability = "available"
			*filter.dest = append(*filter.dest, e.Line())
		}
	}

	// The first classified fault and the most recent deadline can precede
	// both tails when several replicas fail. Never infer a code from prose.
	var causes []BuildEvent
	if err := q.Session(&gorm.Session{}).Where("level = ? AND code <> '' AND stream <> ''", "error").Order("id ASC").Limit(1).Find(&causes).Error; err == nil && len(causes) > 0 {
		d.Cause = causes[0].Line()
		d.Hint = buildDiagnostics[causes[0].Code]
	}
	var budgets []int64
	if err := q.Session(&gorm.Session{}).Where("phase = ? AND budget_ms > ? AND level = ?", job.Phase, 0, "error").Order("id DESC").Limit(1).Pluck("budget_ms", &budgets).Error; err == nil && len(budgets) > 0 {
		d.BudgetMS = budgets[0]
	}
	var steps []BuildEvent
	if err := q.Session(&gorm.Session{}).Where("step <> ''").Order("id DESC").Limit(32).Find(&steps).Error; err == nil {
		for i, e := range steps {
			d.Availability = "available"
			if e.Code == "step_completed" {
				d.LastCompletedStep = e.Step
				break
			}
			if i == 0 && e.Phase == job.Phase {
				d.FailingStep = e.Step
			}
		}
	}
	if d.FailingStep == "" {
		switch job.Phase {
		case JobPhaseCreatingTemplate:
			d.FailingStep = "AppSnapshot"
		case JobPhaseSnapshotting:
			if job.Operation == JobOperationCommit {
				d.FailingStep = "CommitSandbox"
			} else {
				d.FailingStep = "AppSnapshot"
			}
		}
	}
	if d.Availability == "unavailable" && !job.UpdatedAt.IsZero() && job.UpdatedAt.Before(time.Now().Add(-buildLogRetention())) {
		d.Availability = "expired"
	}
	return d
}

// Persist a bounded diagnostic even for old clients which only read the job
// error. Read after cancellation with a separate budget; a logging failure
// must never prevent the terminal status write.
func withDeadlineDiagnostics(ctx context.Context, id, phase string, values map[string]any) {
	message, _ := values["error_message"].(string)
	lower := strings.ToLower(message)
	if !isReady() || (!strings.Contains(lower, "deadline exceeded") && !strings.Contains(lower, "deadlineexceeded")) {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	d := buildDiagnosticsForJob(bounded, &models.TemplateImageJob{JobID: id, Phase: phase})
	parts := []string{message}
	if d.LastCompletedStep != "" {
		parts = append(parts, "last completed: "+d.LastCompletedStep)
	}
	if d.BudgetMS > 0 {
		parts = append(parts, fmt.Sprintf("budget: %dms", d.BudgetMS))
	}
	if d.Cause != "" && !slices.Contains(d.Stderr, d.Cause) {
		parts = append(parts, "cause: "+d.Cause)
	}
	if len(d.Stderr) > 0 {
		parts = append(parts, "stderr: "+strings.Join(d.Stderr, " | "))
	}
	values["error_message"] = strings.Join(parts, "; ")
}
