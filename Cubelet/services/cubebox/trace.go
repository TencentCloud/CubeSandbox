// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func isPauseAction(action string) bool {
	return action == constants.UpdateActionPause || action == cubebox.UpdateActionIdlePause
}

// All updates propagate the incoming context, but only Pause opens a server span.
func startUpdateTrace(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, action string) (context.Context, telemetry.Span) {
	if !isPauseAction(action) {
		return telemetry.ExtractGRPC(ctx), telemetry.Span{}
	}
	return telemetry.StartGRPC(ctx, telemetry.SpanPause,
		telemetry.Str(telemetry.AttrRequestID, req.GetRequestID()),
		telemetry.Str(telemetry.AttrSandboxID, req.GetSandboxID()),
		telemetry.Str(telemetry.AttrAction, action),
	)
}

type pauseTrace struct {
	rootCtx   context.Context
	sandboxID string
	rsp       *cubebox.UpdateCubeSandboxResponse
	stageSpan *telemetry.Span
	stageCtx  context.Context
}

func newPauseTrace(ctx context.Context, sandboxID string, rsp *cubebox.UpdateCubeSandboxResponse) *pauseTrace {
	return &pauseTrace{rootCtx: ctx, sandboxID: sandboxID, rsp: rsp}
}

func (t *pauseTrace) endStage(code int) {
	if t.stageSpan == nil {
		return
	}
	t.stageSpan.EndCode(code)
	t.stageSpan = nil
}

func (t *pauseTrace) startStage(name string) context.Context {
	t.endStage(int(t.rsp.GetRet().GetRetCode()))
	c, active := telemetry.StartSpanIfTraced(t.rootCtx, name, telemetry.Str(telemetry.AttrSandboxID, t.sandboxID))
	t.stageSpan = &active
	t.stageCtx = c
	return c
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *pauseTrace) finish() {
	if r := recover(); r != nil {
		if t.stageSpan != nil {
			t.stageSpan.End(errors.New("pause panicked"))
			t.stageSpan = nil
		}
		panic(r)
	}
	t.endStage(int(t.rsp.GetRet().GetRetCode()))
}

func (t *pauseTrace) enterPrepare() context.Context {
	return t.startStage(telemetry.SpanPausePrepare)
}

func (t *pauseTrace) enterCapture(base context.Context) context.Context {
	return telemetry.DetachTrace(base, t.startStage(telemetry.SpanPauseCapture))
}

func (t *pauseTrace) enterPublish(base context.Context) context.Context {
	return telemetry.DetachTrace(base, t.startStage(telemetry.SpanPausePublish))
}

func (t *pauseTrace) enterTeardown(base context.Context) context.Context {
	return telemetry.DetachTrace(base, t.startStage(telemetry.SpanPauseTeardown))
}

func (t *pauseTrace) detach(base context.Context) context.Context {
	return telemetry.DetachTrace(base, t.stageCtx)
}

type rollbackTrace struct {
	sandboxID  string
	snapshotID string
	rsp        *cubebox.RollbackSandboxResponse
	root       telemetry.Span
	stage      *telemetry.Span
}

func startRollbackTrace(ctx context.Context, req *cubebox.RollbackSandboxRequest, rsp *cubebox.RollbackSandboxResponse) (context.Context, *rollbackTrace) {
	ctx, root := telemetry.StartGRPC(ctx, telemetry.SpanRollback,
		telemetry.Str(telemetry.AttrRequestID, req.GetRequestID()),
		telemetry.Str(telemetry.AttrSandboxID, req.GetSandboxID()),
		telemetry.Str(telemetry.AttrSnapshotID, req.GetSnapshotID()),
	)
	return ctx, &rollbackTrace{
		sandboxID:  req.GetSandboxID(),
		snapshotID: req.GetSnapshotID(),
		rsp:        rsp,
		root:       root,
	}
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *rollbackTrace) finish() {
	code := int(t.rsp.GetRet().GetRetCode())
	if r := recover(); r != nil {
		panicked := errors.New("rollback panicked")
		if t.stage != nil {
			t.stage.End(panicked)
			t.stage = nil
		}
		t.root.End(panicked)
		panic(r)
	}
	if t.stage != nil {
		t.stage.EndCode(code)
		t.stage = nil
	}
	t.root.EndCode(code)
}

func (t *rollbackTrace) startStage(ctx context.Context, name string, attrs ...telemetry.Attr) context.Context {
	if t.stage != nil {
		t.stage.EndCode(int(t.rsp.GetRet().GetRetCode()))
		t.stage = nil
	}
	stageCtx, active := telemetry.StartSpanIfTraced(ctx, name, attrs...)
	t.stage = &active
	return stageCtx
}

func (t *rollbackTrace) startLock(ctx context.Context) {
	t.startStage(ctx, telemetry.SpanRollbackLock,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID))
}

func (t *rollbackTrace) startPrepare(ctx context.Context) context.Context {
	return t.startStage(ctx, telemetry.SpanRollbackPrepare,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID),
		telemetry.Str(telemetry.AttrSnapshotID, t.snapshotID),
	)
}

func (t *rollbackTrace) setBackend(backend string) {
	if t.stage != nil {
		t.stage.SetAttrs(telemetry.Str(telemetry.AttrBackend, backend))
	}
}

func (t *rollbackTrace) startRestore(ctx context.Context, backend string) context.Context {
	return t.startStage(ctx, telemetry.SpanRollbackRestore,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID),
		telemetry.Str(telemetry.AttrSnapshotID, t.snapshotID),
		telemetry.Str(telemetry.AttrBackend, backend),
	)
}

func (t *rollbackTrace) startFinalize(ctx context.Context) context.Context {
	return t.startStage(ctx, telemetry.SpanRollbackFinalize,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID),
		telemetry.Str(telemetry.AttrSnapshotID, t.snapshotID),
	)
}

// endCommitPhase must be deferred directly so recover() observes an in-flight panic.
// Re-panic after marking the phase so the existing recovery handles the response.
func endCommitPhase(span telemetry.Span, errp *error) {
	if r := recover(); r != nil {
		span.End(errors.New("commit phase panicked"))
		panic(r)
	}
	var err error
	if errp != nil {
		err = *errp
	}
	span.End(err)
}

type commitTrace struct {
	sandboxID  string
	templateID string
	rsp        *cubebox.CommitSandboxResponse
	root       telemetry.Span
	phase      *telemetry.Span
}

func startCommitTrace(ctx context.Context, req *cubebox.CommitSandboxRequest, rsp *cubebox.CommitSandboxResponse) (context.Context, *commitTrace) {
	ctx, root := telemetry.StartGRPC(ctx, telemetry.SpanTemplateCommit,
		telemetry.Str(telemetry.AttrRequestID, req.GetRequestID()),
		telemetry.Str(telemetry.AttrSandboxID, req.GetSandboxID()),
		telemetry.Str(telemetry.AttrTemplateID, rsp.TemplateID),
	)
	return ctx, &commitTrace{
		sandboxID:  rsp.SandboxID,
		templateID: rsp.TemplateID,
		rsp:        rsp,
		root:       root,
	}
}

func (t *commitTrace) finish() {
	t.root.EndCode(int(t.rsp.GetRet().GetRetCode()))
}

func (t *commitTrace) endPhase() {
	if t.phase != nil {
		t.phase.EndCode(int(t.rsp.GetRet().GetRetCode()))
		t.phase = nil
	}
}

func (t *commitTrace) startPhase(ctx context.Context, name string, attrs ...telemetry.Attr) context.Context {
	t.endPhase()
	phaseCtx, active := telemetry.StartSpanIfTraced(ctx, name, attrs...)
	t.phase = &active
	return phaseCtx
}

func (t *commitTrace) setBackend(backend string) {
	t.root.SetAttrs(telemetry.Str(telemetry.AttrBackend, backend))
}

func (t *commitTrace) setSnapshotType(snapshotType string) {
	t.root.SetAttrs(telemetry.Str(telemetry.AttrSnapshotType, snapshotType))
}

func (t *commitTrace) startLock(ctx context.Context) {
	t.startPhase(ctx, telemetry.SpanTemplateCommitLock,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID))
}

func (t *commitTrace) startPrepare(ctx context.Context) context.Context {
	return t.startPhase(ctx, telemetry.SpanTemplateCommitPrepare,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID),
		telemetry.Str(telemetry.AttrTemplateID, t.templateID),
	)
}

func (t *commitTrace) startPublish(ctx context.Context) context.Context {
	return t.startPhase(ctx, telemetry.SpanTemplateCommitPublish,
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID),
		telemetry.Str(telemetry.AttrTemplateID, t.templateID),
	)
}

func (t *commitTrace) markPublishIncomplete() {
	if t.phase != nil {
		t.phase.SetError("publish incomplete")
	}
}

func (t *commitTrace) startSubPhase(ctx context.Context, name string, extra ...telemetry.Attr) (context.Context, telemetry.Span) {
	attrs := []telemetry.Attr{
		telemetry.Str(telemetry.AttrSandboxID, t.sandboxID),
		telemetry.Str(telemetry.AttrTemplateID, t.templateID),
	}
	attrs = append(attrs, extra...)
	return telemetry.StartSpanIfTraced(ctx, name, attrs...)
}

// Only an actual candidate report starts a trace, not every timer recheck.
func (r *idleObserver) reportIdle(ctx context.Context, candidate statusclient.IdleCandidate, timeout int64, elapsedNS uint64) (statusclient.IdleReportResult, error) {
	ctx, span := telemetry.Start(ctx, telemetry.SpanIdleReport, trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindClient))
	defer span.End()
	telemetry.SetAttrs(ctx, telemetry.Str(telemetry.AttrSandboxID, candidate.SandboxID),
		telemetry.Str(telemetry.AttrNodeID, candidate.NodeID),
		telemetry.Int64("cube.idle.timeout_seconds", timeout),
		telemetry.Int64("cube.idle.elapsed_seconds", int64(elapsedNS/uint64(time.Second))))
	res, err := r.master.ReportIdle(ctx, candidate)
	if res.StatusCode != 0 {
		telemetry.SetAttrs(ctx, telemetry.Int("http.response.status_code", res.StatusCode))
	}
	// Master distinguishes expected retries from failed actions. A response
	// read failure still counts as a transport error even after receiving 503.
	control := res.StatusCode == http.StatusConflict || res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusServiceUnavailable
	if err != nil && (!control || errors.Is(err, statusclient.ErrIdleResponseRead)) {
		span.SetStatus(codes.Error, "idle report failed")
	}
	return res, err
}
