// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

var ErrInvalidLogQuery = errors.New("invalid build log pagination")

type BuildEvent struct {
	ID        uint64    `json:"cursor"`
	CreatedAt time.Time `json:"ts"`
	Component string    `json:"component"`
	Phase     string    `json:"phase"`
	Level     string    `json:"level"`
	NodeID    string    `json:"nodeID,omitempty"`
	NodeIP    string    `json:"nodeIP,omitempty"`
	Stream    string    `json:"stream,omitempty"`
	Message   string    `json:"message"`
}

func (e BuildEvent) Line() string {
	node := strings.TrimSpace(e.NodeID + " " + e.NodeIP)
	if node != "" {
		node += " "
	}
	return fmt.Sprintf("[%s] [%s] [%s] %s%s", e.Level, e.Component, e.Phase, node, e.Message)
}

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
	// Live tails can rotate. They never advance a durable pagination cursor.
	Live []BuildEvent `json:"live,omitempty"`
}

// Never marshal the replica or raw RPC error into a public diagnostic.
type buildTail struct {
	NodeID       string   `json:"nodeID"`
	NodeIP       string   `json:"nodeIP"`
	Availability string   `json:"availability"`
	Stdout       []string `json:"stdout,omitempty"`
	Stderr       []string `json:"stderr,omitempty"`
}

type buildReport struct {
	Step          string      `json:"step"`
	LastCompleted string      `json:"lastCompleted,omitempty"`
	BudgetMS      int64       `json:"budgetMs,omitempty"`
	Tails         []buildTail `json:"tails,omitempty"`
	Truncated     bool        `json:"truncated,omitempty"`
}

func buildContext(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, pb.BuildJobMetadata, id)
}

func readNodeTail(ctx context.Context, jobID, nodeID, ip string) buildTail {
	t := buildTail{NodeID: nodeID, NodeIP: ip, Availability: "unavailable"}
	if cfg := config.GetConfig(); jobID == "" || ip == "" || cfg == nil || cfg.CubeletConf == nil || cfg.CubeletConf.Grpc == nil {
		return t
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	rsp, err := cubelet.GetTemplateBuildLogs(ctx, cubelet.GetCubeletAddr(ip), &pb.GetTemplateBuildLogsRequest{JobID: jobID})
	switch {
	case status.Code(err) == codes.Unimplemented:
		t.Availability = "unsupported"
	case err != nil || rsp == nil:
		return t
	case rsp.Rotated:
		t.Availability = "rotated"
	case rsp.Truncated:
		t.Availability = "truncated"
	case len(rsp.Stdout)+len(rsp.Stderr) == 0:
		t.Availability = "empty"
	default:
		t.Availability = "available"
	}
	t.Stdout, t.Stderr = rsp.GetStdout(), rsp.GetStderr()
	return t
}

// Each worker reads its own failure tail before the next wave starts.
// Consolidate them once after all replicas have finished.
func completeSnapshotJob(ctx context.Context, id string, replicas []ReplicaStatus, values map[string]any) error {
	if values["status"] != JobStatusFailed && values["template_status"] != StatusPartiallyReady {
		return updateTemplateImageJob(ctx, id, values)
	}
	// A failure tail is attached only after an attempted AppSnapshot RPC,
	// even if an old Cubelet does not implement the log service.
	step := "FinalizeTemplate"
	for i := range replicas {
		if replicas[i].buildTail != nil {
			step = "AppSnapshot"
			break
		}
		if replicas[i].Status == ReplicaStatusFailed {
			step = "PrepareSnapshot"
		}
	}
	return completeReplicaJob(ctx, id, replicas, step, values)
}

// completeReplicaJobTransition is completeReplicaJob for a terminal status
// transition. The write is conditional (status NOT IN READY/FAILED); false
// means the row was already terminal and nothing was written.
func completeReplicaJobTransition(ctx context.Context, id string, replicas []ReplicaStatus, step, status string, values map[string]any) (bool, error) {
	report := buildReport{Step: step}
	if values["phase"] == JobPhaseCreatingTemplate {
		report.LastCompleted = "distribute"
	}
	if step == "AppSnapshot" {
		if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil {
			report.BudgetMS = int64(cfg.CubeletConf.AppSnapshotTimeoutInSec) * 1000
		}
	}
	for i := range replicas {
		if tail := replicas[i].buildTail; tail != nil {
			if len(report.Tails) >= maxLogNodes {
				report.Truncated = true
				break
			}
			report.Tails = append(report.Tails, *tail)
		}
	}
	update := make(map[string]any, len(values)+1)
	for k, v := range values {
		update[k] = v
	}
	if merged, ok := withBuildDiagnostics(ctx, id, status, report, values); ok {
		update["result_json"] = merged
	}
	return transitionTemplateImageJob(ctx, id, status, update)
}

// A control-plane failure takes precedence over individual replica errors.
// Keep their output in the logs without attributing the job to an RPC timeout.
func completeReplicaJob(ctx context.Context, id string, replicas []ReplicaStatus, step string, values map[string]any) error {
	report := buildReport{Step: step}
	if values["phase"] == JobPhaseCreatingTemplate {
		report.LastCompleted = "distribute"
	}
	if step == "AppSnapshot" {
		if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil {
			report.BudgetMS = int64(cfg.CubeletConf.AppSnapshotTimeoutInSec) * 1000
		}
	}
	for i := range replicas {
		if tail := replicas[i].buildTail; tail != nil {
			if len(report.Tails) >= maxLogNodes {
				report.Truncated = true
				break
			}
			report.Tails = append(report.Tails, *tail)
		}
	}
	return writeSnapshotReport(ctx, id, report, values)
}

const maxLogNodes = 16

// Preserve the remote artifact report and unknown fields, including numeric IDs.
// A malformed legacy payload must not block the terminal status write.
func writeSnapshotReport(ctx context.Context, id string, r buildReport, values map[string]any) error {
	if values["status"] == JobStatusFailed {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
	}
	if status, _ := values["status"].(string); status != "" {
		if merged, ok := withBuildDiagnostics(ctx, id, status, r, values); ok {
			values["result_json"] = merged
		}
	}
	return updateTemplateImageJob(ctx, id, values)
}

// withBuildDiagnostics merges the build report into result_json for a terminal
// report that carries tails or failed. status is passed explicitly because the
// transition helpers do not put it into values before this runs. ok is false
// when no merge happened (nothing to merge, or the previous row could not be
// read), so the caller leaves result_json untouched rather than overwriting it.
func withBuildDiagnostics(ctx context.Context, id, status string, r buildReport, values map[string]any) (string, bool) {
	raw, _ := values["result_json"].(string)
	if len(r.Tails) == 0 && status != JobStatusFailed {
		return "", false
	}
	if raw == "" {
		var previous models.TemplateImageJob
		if err := store.db.WithContext(ctx).Select("result_json").Where("job_id = ?", id).First(&previous).Error; err != nil {
			return "", false
		}
		raw = previous.ResultJSON
	}
	fields := map[string]json.RawMessage{}
	if raw == "" || strings.TrimSpace(raw) == "null" || (json.Unmarshal([]byte(raw), &fields) == nil && fields != nil) {
		fields["buildDiagnostics"], _ = json.Marshal(r)
		if data, err := json.Marshal(fields); err == nil {
			return string(data), true
		}
	}
	return "", false
}

// completeSnapshotJobTransition is completeSnapshotJob for a terminal status
// transition: the write is conditional on the job not having ended yet, so a
// concurrent terminal writer is never overwritten. It returns false when the
// row was already terminal (nothing was written).
func completeSnapshotJobTransition(ctx context.Context, id, status string, replicas []ReplicaStatus, values map[string]any) (bool, error) {
	step := "FinalizeTemplate"
	for i := range replicas {
		if replicas[i].buildTail != nil {
			step = "AppSnapshot"
			break
		}
		if replicas[i].Status == ReplicaStatusFailed {
			step = "PrepareSnapshot"
		}
	}
	return completeReplicaJobTransition(ctx, id, replicas, step, status, values)
}

func reportForJob(job *models.TemplateImageJob) buildReport {
	var result struct {
		Report buildReport `json:"buildDiagnostics"`
	}
	if json.Unmarshal([]byte(job.ResultJSON), &result) != nil {
		return buildReport{}
	}
	return result.Report
}

func (t buildTail) events(phase string, ts time.Time) []BuildEvent {
	var events []BuildEvent
	e := BuildEvent{NodeID: t.NodeID, NodeIP: t.NodeIP, CreatedAt: ts, Phase: phase, Component: "container"}
	for _, stream := range []string{"stdout", "stderr"} {
		lines := t.Stdout
		e.Level = "info"
		if stream == "stderr" {
			lines = t.Stderr
			e.Level = "error"
		}
		e.Stream = stream
		for _, msg := range lines {
			e.Message = msg
			events = append(events, e)
		}
	}
	if t.Availability != "available" {
		e.Component, e.Stream, e.Level = "Cubelet", "", "warn"
		e.Message = "Container logs: " + t.Availability
		events = append(events, e)
	}
	return events
}

func (r buildReport) availability() string {
	if r.Truncated {
		return "truncated"
	}
	if len(r.Tails) == 0 {
		return "unavailable"
	}
	for _, tail := range r.Tails {
		if tail.Availability != "available" {
			return tail.Availability
		}
	}
	return "available"
}

func buildDiagnosticsForJob(job *models.TemplateImageJob) *types.BuildDiagnostics {
	r := reportForJob(job)
	d := &types.BuildDiagnostics{Phase: job.Phase, FailingStep: r.Step, LastCompletedStep: r.LastCompleted, BudgetMS: r.BudgetMS, Availability: r.availability()}
	if r.Step != "AppSnapshot" && r.Step != "CommitSandbox" {
		return d
	}
	for _, t := range r.Tails {
		for _, e := range t.events(job.Phase, job.UpdatedAt) {
			if e.Stream != "stderr" {
				continue
			}
			d.Stderr = append(d.Stderr, e.Line())
			if strings.Contains(e.Message, "^M") || strings.Contains(strings.ToLower(e.Message), "bad interpreter") {
				d.Hint = "Check the entrypoint shebang, interpreter path and CRLF line endings"
				d.Cause = e.Line()
			}
		}
	}
	if n := len(d.Stderr); n > 0 {
		if d.Cause == "" {
			d.Cause = d.Stderr[n-1]
		}
		d.Stderr = d.Stderr[max(0, n-8):]
		d.Errors = []string{d.Cause}
	}
	return d
}

// Followers share one immutable sample per job and node per second on this
// Master. Terminal reads bypass this cache so the failure's last line wins.
var liveSamples sync.Map

func readLiveTail(ctx context.Context, jobID, nodeID, ip string) buildTail {
	type sample struct {
		done chan struct{}
		tail buildTail
	}
	key := struct{ job, node, ip string }{jobID, nodeID, ip}
	v, loaded := liveSamples.LoadOrStore(key, &sample{done: make(chan struct{})})
	s := v.(*sample)
	if !loaded {
		go func() {
			// One disconnected follower must not cancel everyone else's read.
			// readNodeTail applies its own one-second RPC timeout.
			expires := time.Now().Add(time.Second)
			s.tail = readNodeTail(context.WithoutCancel(ctx), jobID, nodeID, ip)
			close(s.done)
			time.AfterFunc(time.Until(expires), func() { liveSamples.CompareAndDelete(key, s) })
		}()
	}
	select {
	case <-ctx.Done():
		return buildTail{NodeID: nodeID, NodeIP: ip, Availability: "unavailable"}
	case <-s.done:
		return s.tail
	}
}

// Live sources are selected from job-owned rows, never from caller input.
// One bounded fan-out serves a poll, without holding a DB connection.
func activeTails(ctx context.Context, job *models.TemplateImageJob, node string) ([]buildTail, bool) {
	if job.Operation == JobOperationCommit {
		return []buildTail{readLiveTail(ctx, job.JobID, job.NodeID, job.NodeIP)}, false
	}
	var rows []models.TemplateReplica
	query := store.db.WithContext(ctx).Select("node_id,node_ip").
		Where("template_id = ? AND last_job_id = ? AND phase = ?", job.TemplateID, job.JobID, ReplicaPhaseSnapshotting)
	if node != "" {
		query = query.Where("(node_id = ? OR node_ip = ?)", node, node)
	}
	err := query.Order("node_id").Limit(maxLogNodes + 1).Find(&rows).Error
	if err != nil {
		return nil, false
	}
	tails := make([]buildTail, min(len(rows), maxLogNodes))
	var wg sync.WaitGroup
	for i := range tails {
		wg.Go(func() { tails[i] = readLiveTail(ctx, job.JobID, rows[i].NodeID, rows[i].NodeIP) })
	}
	wg.Wait()
	return tails, len(rows) > len(tails)
}

func (q BuildLogQuery) matches(e BuildEvent) bool {
	return (q.Component == "" || q.Component == e.Component) && (q.Level == "" || q.Level == e.Level) && (q.Node == "" || q.Node == e.NodeID || q.Node == e.NodeIP)
}

func ReadBuildLogs(ctx context.Context, jobID string, q BuildLogQuery) (BuildLogPage, error) {
	page := BuildLogPage{NextCursor: q.Since, Availability: "unavailable", Events: []BuildEvent{}, Lines: []string{}}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Since > math.MaxInt64 || q.Limit < 1 || q.Limit > 500 || q.Offset < 0 || q.Offset > 100000 || (q.Since != 0 && q.Offset != 0) {
		return page, ErrInvalidLogQuery
	}
	if !isReady() {
		return page, ErrTemplateStoreNotInitialized
	}
	var job models.TemplateImageJob
	err := store.db.WithContext(ctx).Select("job_id,template_id,operation,status,phase,progress,node_id,node_ip,created_at,updated_at,result_json").Where("job_id = ?", jobID).First(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return page, ErrTemplateImageJobNotFound
	}
	if err != nil {
		return page, err
	}
	if job.JobID != jobID || (q.TemplateID != "" && job.TemplateID != q.TemplateID) || (!isCreateRedoJobOperation(job.Operation) && job.Operation != JobOperationCommit) {
		return page, ErrTemplateImageJobNotFound
	}
	page.TemplateID, page.JobStatus, page.Phase, page.Progress = job.TemplateID, job.Status, job.Phase, job.Progress
	// Only immutable records have cursors. A poll during a build must not
	// consume the IDs reserved for the final failure details.
	events := []BuildEvent{{CreatedAt: job.CreatedAt, Component: "CubeMaster", Level: "info", Phase: "BUILD", Message: "Build submitted"}}
	state := BuildEvent{CreatedAt: job.UpdatedAt, Phase: job.Phase, Component: "CubeMaster", Level: "info", Message: "Build " + job.Status}
	if templateJobTerminal(job.Status) {
		r := reportForJob(&job)
		page.Availability = r.availability()
		if r.LastCompleted != "" {
			events = append(events, BuildEvent{CreatedAt: job.UpdatedAt, Component: "CubeMaster", Level: "info", Phase: JobPhaseDistributing, Message: "Completed " + r.LastCompleted})
		}
		for _, t := range r.Tails {
			events = append(events, t.events(job.Phase, job.UpdatedAt)...)
		}
		if job.Status == JobStatusFailed {
			state.Level = "error"
		}
		events = append(events, state)
	} else {
		live := []BuildEvent{state}
		switch job.Phase {
		case JobPhaseCreatingTemplate, JobPhaseSnapshotting:
			tails, truncated := activeTails(ctx, &job, q.Node)
			page.Availability = buildReport{Tails: tails, Truncated: truncated}.availability()
			for _, t := range tails {
				live = append(live, t.events(job.Phase, time.Now().UTC())...)
			}
		case JobPhaseBuildingExt4, JobPhaseUnpacking, JobPhasePulling:
			if progress, ok := getTemplateImageJobPullProgress(ctx, jobID); ok && progress != nil {
				switch step := progress.BuildStep; step {
				case basetypes.BuildStepApplyLayers, basetypes.BuildStepMkfs, basetypes.BuildStepE2fsck, basetypes.BuildStepResize, basetypes.BuildStepVerify, basetypes.BuildStepSHA256, basetypes.BuildStepUpload:
					live = append(live, BuildEvent{CreatedAt: time.UnixMilli(progress.UpdatedAtMs), Component: "CubeTemplateCenter", Phase: job.Phase, Level: "info", Message: "Building: " + step})
				}
			}
		}
		for _, e := range live {
			if q.matches(e) {
				page.Live = append(page.Live, e)
			}
		}
	}
	for i, e := range events {
		e.ID = uint64(i + 1)
		if e.ID <= q.Since || !q.matches(e) {
			continue
		}
		if q.Offset > 0 {
			q.Offset--
			continue
		}
		if len(page.Events) == q.Limit {
			page.HasMore = true
			break
		}
		page.NextCursor = e.ID
		page.Events = append(page.Events, e)
		page.Lines = append(page.Lines, e.Line())
	}
	return page, nil
}

func recordCommitFailure(ctx context.Context, id, nodeID, nodeIP string, values map[string]any) error {
	tail := readNodeTail(context.WithoutCancel(ctx), id, nodeID, nodeIP)
	return writeSnapshotReport(ctx, id, buildReport{Step: "CommitSandbox", BudgetMS: commitSandboxRPCTimeout.Milliseconds(), Tails: []buildTail{tail}}, values)
}
