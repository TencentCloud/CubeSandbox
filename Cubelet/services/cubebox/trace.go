// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func traceAppSnapshot(ctx context.Context, req *cubebox.AppSnapshotRequest) (context.Context, func(*cubebox.AppSnapshotResponse)) {
	createReq := req.GetCreateRequest()
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.SpanImageAppSnapshot,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, createReq.GetRequestID()),
			attribute.String(telemetry.AttrTemplateID, createReq.GetAnnotations()[constants.MasterAnnotationAppSnapshotTemplateID]),
		))
	return ctx, func(rsp *cubebox.AppSnapshotResponse) {
		span.SetAttributes(attribute.String(telemetry.AttrSandboxID, rsp.GetSandboxID()))
		telemetry.EndWithCode(span, int(rsp.GetRet().GetRetCode()))
	}
}

func traceRuntimeContainer(ctx context.Context) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanRuntimeContainer)
}

func traceRuntimeTask(ctx context.Context) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanRuntimeTask)
}

func traceRuntimeStart(ctx context.Context) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanRuntimeStart)
}

func traceProbe(ctx context.Context) func(error) {
	_, end := telemetry.Stage(ctx, telemetry.SpanProbe)
	return end
}

type createTrace struct {
	span trace.Span
}

func traceCreate(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (context.Context, *createTrace) {
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.SpanCreate,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrInstanceType, req.GetInstanceType()),
			attribute.String(telemetry.AttrTemplateID,
				req.GetAnnotations()[constants.MasterAnnotationAppSnapshotTemplateID]),
		))
	return ctx, &createTrace{span: span}
}

func (t *createTrace) markResume(req *cubebox.RunCubeSandboxRequest) {
	t.span.SetAttributes(
		attribute.String(telemetry.AttrAction, "resume"),
		attribute.String(telemetry.AttrSnapshotID,
			strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationPauseSnapshotID])),
	)
}

func (t *createTrace) finish(rsp *cubebox.RunCubeSandboxResponse) {
	t.span.SetAttributes(attribute.String(telemetry.AttrSandboxID, rsp.GetSandboxID()))
	telemetry.EndWithCode(t.span, int(rsp.GetRet().GetRetCode()))
}

func traceCreateLock(ctx context.Context, sandboxID string) (context.Context, func()) {
	ctx, span := telemetry.Start(ctx, telemetry.SpanCreateLock,
		trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, sandboxID)))
	return ctx, func() { span.End() }
}

func traceDestroy(ctx context.Context, sandboxID string) (context.Context, func(*cubebox.DestroyCubeSandboxResponse)) {
	ctx, end := telemetry.StageCodeIfTraced(telemetry.ExtractGRPC(ctx), telemetry.SpanDelete,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, sandboxID)))
	return ctx, func(rsp *cubebox.DestroyCubeSandboxResponse) {
		end(int(rsp.GetRet().GetRetCode()))
	}
}

type pauseRootTrace struct {
	span trace.Span
}

func traceUpdate(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, action string) (context.Context, *pauseRootTrace) {
	ctx = telemetry.ExtractGRPC(ctx)
	if action != constants.UpdateActionPause {
		return ctx, nil
	}
	ctx, span := telemetry.Start(ctx, telemetry.SpanPause,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
			attribute.String(telemetry.AttrAction, action),
		))
	return ctx, &pauseRootTrace{span: span}
}

func (t *pauseRootTrace) finish(rsp *cubebox.UpdateCubeSandboxResponse) {
	if t == nil {
		return
	}
	telemetry.EndWithCode(t.span, int(rsp.GetRet().GetRetCode()))
}

func (t *pauseRootTrace) startLock(ctx context.Context, sandboxID string) func() {
	if t == nil {
		return func() {}
	}
	_, span := telemetry.StartIfTraced(ctx, telemetry.SpanPauseLock,
		trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, sandboxID)))
	return func() { span.End() }
}

type pauseTrace struct {
	rootCtx   context.Context
	sandboxID string
	rsp       *cubebox.UpdateCubeSandboxResponse
	stageSpan trace.Span
	stageCtx  context.Context
}

func newPauseTrace(ctx context.Context, sandboxID string, rsp *cubebox.UpdateCubeSandboxResponse) *pauseTrace {
	return &pauseTrace{rootCtx: ctx, sandboxID: sandboxID, rsp: rsp}
}

func (t *pauseTrace) endStage(code int) {
	if t.stageSpan == nil {
		return
	}
	telemetry.EndWithCode(t.stageSpan, code)
	t.stageSpan = nil
}

func (t *pauseTrace) startStage(name string) context.Context {
	t.endStage(int(t.rsp.GetRet().GetRetCode()))
	c, active := telemetry.StartIfTraced(t.rootCtx, name,
		trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, t.sandboxID)))
	t.stageSpan = active
	t.stageCtx = c
	return c
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *pauseTrace) finish() {
	if r := recover(); r != nil {
		if t.stageSpan != nil {
			telemetry.End(t.stageSpan, errors.New("pause panicked"))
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

// endRollbackTrace must be deferred directly so recover() observes the in-flight panic.
func endRollbackTrace(stage *trace.Span, root trace.Span, rsp *cubebox.RollbackSandboxResponse) {
	code := int(rsp.GetRet().GetRetCode())
	if r := recover(); r != nil {
		panicked := errors.New("rollback panicked")
		telemetry.End(*stage, panicked)
		telemetry.End(root, panicked)
		panic(r)
	}
	telemetry.EndWithCode(*stage, code)
	telemetry.EndWithCode(root, code)
}

type rollbackTrace struct {
	ctx        context.Context
	sandboxID  string
	snapshotID string
	rsp        *cubebox.RollbackSandboxResponse
	root       trace.Span
	stage      trace.Span
}

func startRollbackTrace(ctx context.Context, req *cubebox.RollbackSandboxRequest, rsp *cubebox.RollbackSandboxResponse) (context.Context, *rollbackTrace) {
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, root := telemetry.Start(ctx, telemetry.SpanRollback,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
			attribute.String(telemetry.AttrSnapshotID, req.GetSnapshotID()),
		))
	return ctx, &rollbackTrace{
		ctx:        ctx,
		sandboxID:  req.GetSandboxID(),
		snapshotID: req.GetSnapshotID(),
		rsp:        rsp,
		root:       root,
	}
}

func (t *rollbackTrace) endStage() {
	if t.stage == nil {
		return
	}
	telemetry.EndWithCode(t.stage, int(t.rsp.GetRet().GetRetCode()))
	t.stage = nil
}

func (t *rollbackTrace) startStage(name string, attrs ...attribute.KeyValue) context.Context {
	t.endStage()
	stageCtx, active := telemetry.StartIfTraced(t.ctx, name, trace.WithAttributes(attrs...))
	t.stage = active
	return stageCtx
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *rollbackTrace) finish() {
	code := int(t.rsp.GetRet().GetRetCode())
	if r := recover(); r != nil {
		panicked := errors.New("rollback panicked")
		telemetry.End(t.stage, panicked)
		telemetry.End(t.root, panicked)
		panic(r)
	}
	telemetry.EndWithCode(t.stage, code)
	telemetry.EndWithCode(t.root, code)
}

func (t *rollbackTrace) startLock() {
	t.startStage(telemetry.SpanRollbackLock,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID))
}

func (t *rollbackTrace) startPrepare() context.Context {
	return t.startStage(telemetry.SpanRollbackPrepare,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID),
		attribute.String(telemetry.AttrSnapshotID, t.snapshotID),
	)
}

func (t *rollbackTrace) setBackend(backend string) {
	if t.stage != nil {
		t.stage.SetAttributes(attribute.String(telemetry.AttrBackend, backend))
	}
}

func (t *rollbackTrace) startRestore(backend string) context.Context {
	return t.startStage(telemetry.SpanRollbackRestore,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID),
		attribute.String(telemetry.AttrSnapshotID, t.snapshotID),
		attribute.String(telemetry.AttrBackend, backend),
	)
}

func (t *rollbackTrace) startFinalize() context.Context {
	return t.startStage(telemetry.SpanRollbackFinalize,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID),
		attribute.String(telemetry.AttrSnapshotID, t.snapshotID),
	)
}

// endCommitPhase must be deferred directly so recover() observes an in-flight panic.
// Re-panic after marking the phase so the existing recovery handles the response.
func endCommitPhase(span trace.Span, errp *error) {
	if r := recover(); r != nil {
		telemetry.End(span, errors.New("commit phase panicked"))
		panic(r)
	}
	telemetry.End(span, *errp)
}

type commitTrace struct {
	ctx        context.Context
	sandboxID  string
	templateID string
	rsp        *cubebox.CommitSandboxResponse
	root       trace.Span
	phase      trace.Span
}

func startCommitTrace(ctx context.Context, req *cubebox.CommitSandboxRequest, rsp *cubebox.CommitSandboxResponse) (context.Context, *commitTrace) {
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, root := telemetry.Start(ctx, telemetry.SpanTemplateCommit,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
			attribute.String(telemetry.AttrTemplateID, rsp.TemplateID),
		))
	return ctx, &commitTrace{
		ctx:        ctx,
		sandboxID:  rsp.SandboxID,
		templateID: rsp.TemplateID,
		rsp:        rsp,
		root:       root,
	}
}

func (t *commitTrace) finish() {
	telemetry.EndWithCode(t.root, int(t.rsp.GetRet().GetRetCode()))
}

func (t *commitTrace) endPhase() {
	if t.phase != nil {
		telemetry.EndWithCode(t.phase, int(t.rsp.GetRet().GetRetCode()))
		t.phase = nil
	}
}

func (t *commitTrace) startPhase(name string, attrs ...attribute.KeyValue) context.Context {
	t.endPhase()
	phaseCtx, active := telemetry.StartIfTraced(t.ctx, name, trace.WithAttributes(attrs...))
	t.phase = active
	return phaseCtx
}

func (t *commitTrace) setBackend(backend string) {
	t.root.SetAttributes(attribute.String(telemetry.AttrBackend, backend))
}

func (t *commitTrace) setSnapshotType(snapshotType string) {
	t.root.SetAttributes(attribute.String(telemetry.AttrSnapshotType, snapshotType))
}

func (t *commitTrace) startLock() {
	t.startPhase(telemetry.SpanTemplateCommitLock,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID))
}

func (t *commitTrace) startPrepare() context.Context {
	return t.startPhase(telemetry.SpanTemplateCommitPrepare,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID),
		attribute.String(telemetry.AttrTemplateID, t.templateID),
	)
}

func (t *commitTrace) startPublish() context.Context {
	return t.startPhase(telemetry.SpanTemplateCommitPublish,
		attribute.String(telemetry.AttrSandboxID, t.sandboxID),
		attribute.String(telemetry.AttrTemplateID, t.templateID),
	)
}

func (t *commitTrace) markPublishIncomplete() {
	if t.phase != nil {
		t.phase.SetStatus(codes.Error, "publish incomplete")
	}
}

type commitPhaseSpan struct {
	span trace.Span
}

// end must be deferred directly so recover() observes an in-flight panic.
func (p commitPhaseSpan) end(errp *error) {
	if r := recover(); r != nil {
		telemetry.End(p.span, errors.New("commit phase panicked"))
		panic(r)
	}
	telemetry.End(p.span, *errp)
}

func (t *commitTrace) startRootfs(ctx context.Context) (context.Context, commitPhaseSpan) {
	c, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitRootfs,
		trace.WithAttributes(
			attribute.String(telemetry.AttrSandboxID, t.sandboxID),
			attribute.String(telemetry.AttrTemplateID, t.templateID),
		))
	return c, commitPhaseSpan{span: span}
}

func (t *commitTrace) startCapture(ctx context.Context, snapshotType string) (context.Context, commitPhaseSpan) {
	c, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitCapture,
		trace.WithAttributes(
			attribute.String(telemetry.AttrSandboxID, t.sandboxID),
			attribute.String(telemetry.AttrTemplateID, t.templateID),
			attribute.String(telemetry.AttrSnapshotType, snapshotType),
		))
	return c, commitPhaseSpan{span: span}
}

func (t *commitTrace) startResume(ctx context.Context) (context.Context, commitPhaseSpan) {
	c, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitResume,
		trace.WithAttributes(
			attribute.String(telemetry.AttrSandboxID, t.sandboxID),
			attribute.String(telemetry.AttrTemplateID, t.templateID),
		))
	return c, commitPhaseSpan{span: span}
}
