// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

type deleteTrace struct {
	span trace.Span
	req  *types.DeleteCubeSandboxReq
}

func startDeleteTrace(ctx context.Context, req *types.DeleteCubeSandboxReq) (context.Context, deleteTrace) {
	ctx, span := telemetry.StartIfTraced(ctx, "cubemaster.sandbox.delete")
	return ctx, deleteTrace{span: span, req: req}
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t deleteTrace) finish(rspp **types.DeleteCubeSandboxRes) {
	t.span.SetAttributes(attribute.String(telemetry.AttrSandboxID, t.req.SandboxID))
	if p := recover(); p != nil {
		telemetry.EndWithCode(t.span, -1)
		panic(p)
	}
	code := -1
	if rspp != nil && *rspp != nil && (*rspp).Ret != nil {
		code = (*rspp).Ret.RetCode
	}
	telemetry.EndWithCode(t.span, code)
}

type queueTrace struct {
	queueSpan    trace.Span
	queueSpanEnd sync.Once
}

func (q *queueTrace) startQueueSpan(ctx context.Context, instanceType string) {
	_, q.queueSpan = telemetry.Start(ctx, telemetry.SpanCreateQueue,
		trace.WithAttributes(attribute.String(telemetry.AttrInstanceType, instanceType)))
}

func (q *queueTrace) endQueueSpan() {
	if q.queueSpan == nil {
		return
	}
	q.queueSpanEnd.Do(func() { q.queueSpan.End() })
}

type cubeletRPCSpan struct {
	span trace.Span
}

func traceCreateCubelet(ctx context.Context, attempt int, nodeID string) (context.Context, cubeletRPCSpan) {
	ctx, span := telemetry.Start(ctx, telemetry.SpanCreateCubelet,
		trace.WithAttributes(
			attribute.Int(telemetry.AttrAttempt, attempt),
			attribute.String(telemetry.AttrNodeID, nodeID),
		))
	return ctx, cubeletRPCSpan{span: span}
}

func (s cubeletRPCSpan) endErr(err error) {
	telemetry.End(s.span, err)
}

func (s cubeletRPCSpan) endCode(code int) {
	telemetry.EndWithCode(s.span, code)
}

func traceCreateRedis(ctx context.Context) func(error) {
	_, end := telemetry.Stage(ctx, telemetry.SpanCreateRedis)
	return end
}

func traceCreateSpec(ctx context.Context) func() {
	_, span := telemetry.Start(ctx, telemetry.SpanCreateSpec)
	return func() { span.End() }
}

func traceCreateSchedule(ctx context.Context) func(error) {
	_, end := telemetry.Stage(ctx, telemetry.SpanCreateSchedule)
	return end
}

func traceCreateBackoff(ctx context.Context, wait time.Duration) func() {
	_, span := telemetry.Start(ctx, telemetry.SpanCreateBackoff,
		trace.WithAttributes(attribute.Int64(telemetry.AttrWaitMS, wait.Milliseconds())))
	return func() { span.End() }
}

type updateStages struct {
	root     context.Context
	prepare  string
	runtime  string
	finalize string
	active   trace.Span
	cur      context.Context
}

type updateStagesKey struct{}

func startUpdateStages(ctx context.Context, action string, attrs ...attribute.KeyValue) (*updateStages, context.Context) {
	s := &updateStages{root: ctx, cur: ctx}
	switch action {
	case "pause":
		s.prepare, s.runtime, s.finalize = telemetry.SpanSandboxPausePrepare,
			telemetry.SpanSandboxPauseRuntime, telemetry.SpanSandboxPauseFinalize
	case "resume":
		s.prepare, s.runtime, s.finalize = telemetry.SpanSandboxResumePrepare,
			telemetry.SpanSandboxResumeRuntime, telemetry.SpanSandboxResumeFinalize
	}
	return s, s.enter(ctx, s.prepare, attrs...)
}

func startUpdateTrace(ctx context.Context, req *types.UpdateRequest) (*updateStages, context.Context) {
	stages, sctx := startUpdateStages(ctx, req.Action,
		attribute.String(telemetry.AttrSandboxID, req.SandboxID),
		attribute.String(telemetry.AttrRequestID, req.RequestID))
	trace.SpanFromContext(stages.root).SetAttributes(attribute.String(telemetry.AttrAction, req.Action))
	return stages, sctx
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (s *updateStages) finish(rspp **types.Res) {
	if r := recover(); r != nil {
		s.end(int(errorcode.ErrorCode_MasterInternalError))
		panic(r)
	}
	s.end(int((*rspp).Ret.RetCode))
}

func (s *updateStages) enter(base context.Context, name string, attrs ...attribute.KeyValue) context.Context {
	if s.active != nil {
		telemetry.EndWithCode(s.active, telemetry.SuccessCode)
	}
	stageCtx, span := telemetry.StartIfTraced(telemetry.DetachTrace(base, s.root), name,
		trace.WithAttributes(attrs...))
	s.active = span
	s.cur = stageCtx
	return context.WithValue(stageCtx, updateStagesKey{}, s)
}

func (s *updateStages) end(code int) {
	if s == nil || s.active == nil {
		return
	}
	telemetry.EndWithCode(s.active, code)
	s.active = nil
}

func (s *updateStages) annotate(attrs ...attribute.KeyValue) {
	if s == nil {
		return
	}
	trace.SpanFromContext(s.root).SetAttributes(attrs...)
}

func updateStagesFrom(ctx context.Context) *updateStages {
	s, _ := ctx.Value(updateStagesKey{}).(*updateStages)
	return s
}

func currentStageCtx(ctx context.Context) context.Context {
	if s := updateStagesFrom(ctx); s != nil && s.cur != nil {
		return s.cur
	}
	return ctx
}

func pauseStageAttrs(sandboxID, snapID, nodeID, hostIP, backend string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrSandboxID, sandboxID),
		attribute.String(telemetry.AttrSnapshotID, snapID),
	}
	if nodeID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrNodeID, nodeID))
	}
	if hostIP != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrNodeIP, hostIP))
	}
	if b := strings.TrimSpace(backend); b != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrBackend, b))
	}
	return attrs
}

func resumeStageAttrs(sandboxID, snapID, targetIP, backend string, crossNode bool) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrSandboxID, sandboxID),
		attribute.String(telemetry.AttrSnapshotID, snapID),
		attribute.Bool(telemetry.AttrCrossNode, crossNode),
	}
	if targetIP != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrNodeIP, targetIP))
	}
	if b := strings.TrimSpace(backend); b != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrBackend, b))
	}
	return attrs
}

func enterPauseRuntimeStage(ctx context.Context, sandboxID, snapID, nodeID, hostIP, backend string) context.Context {
	s := updateStagesFrom(ctx)
	if s == nil {
		return ctx
	}
	attrs := pauseStageAttrs(sandboxID, snapID, nodeID, hostIP, backend)
	s.annotate(attrs...)
	return s.enter(ctx, s.runtime, attrs...)
}

func enterPauseFinalizeStage(ctx context.Context, sandboxID, snapID, nodeID, hostIP, backend string) context.Context {
	s := updateStagesFrom(ctx)
	if s == nil {
		return ctx
	}
	return s.enter(ctx, s.finalize, pauseStageAttrs(sandboxID, snapID, nodeID, hostIP, backend)...)
}

func enterResumeRuntimeStage(ctx context.Context, sandboxID, snapID, targetIP, backend string, crossNode bool) context.Context {
	s := updateStagesFrom(ctx)
	if s == nil {
		return ctx
	}
	attrs := resumeStageAttrs(sandboxID, snapID, targetIP, backend, crossNode)
	s.annotate(attrs...)
	return s.enter(ctx, s.runtime, attrs...)
}

func enterResumeFinalizeStage(ctx context.Context, sandboxID, snapID, targetIP, backend string, crossNode bool) context.Context {
	s := updateStagesFrom(ctx)
	if s == nil {
		return ctx
	}
	return s.enter(ctx, s.finalize, resumeStageAttrs(sandboxID, snapID, targetIP, backend, crossNode)...)
}
