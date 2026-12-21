// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"net/http"
	"strings"
	"sync"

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

type updateStages struct {
	root     context.Context
	prepare  string
	runtime  string
	finalize string
	active   trace.Span
}

type updateStagesKey struct{}

func startUpdateStages(ctx context.Context, action string, attrs ...attribute.KeyValue) (*updateStages, context.Context) {
	s := &updateStages{root: ctx}
	switch action {
	case "pause":
		s.prepare, s.runtime, s.finalize = telemetry.SpanSandboxPausePrepare,
			telemetry.SpanSandboxPauseRuntime, telemetry.SpanSandboxPauseFinalize
	case "resume":
		s.prepare, s.runtime, s.finalize = telemetry.SpanSandboxResumePrepare,
			telemetry.SpanSandboxResumeRuntime, telemetry.SpanSandboxResumeFinalize
	default:
		return nil, ctx
	}
	return s, s.enter(ctx, s.prepare, attrs...)
}

func startUpdateTrace(ctx context.Context, req *types.UpdateRequest) (*updateStages, context.Context) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(telemetry.AttrAction, req.Action))
	return startUpdateStages(ctx, req.Action,
		attribute.String(telemetry.AttrSandboxID, req.SandboxID),
		attribute.String(telemetry.AttrRequestID, req.RequestID))
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (s *updateStages) finish(rspp **types.Res) {
	if r := recover(); r != nil {
		s.end(int(errorcode.ErrorCode_MasterInternalError))
		panic(r)
	}
	code := int(errorcode.ErrorCode_MasterInternalError)
	if rspp != nil && *rspp != nil && (*rspp).Ret != nil {
		code = (*rspp).Ret.RetCode
	}
	s.end(code)
}

func (s *updateStages) enter(base context.Context, name string, attrs ...attribute.KeyValue) context.Context {
	if s.active != nil {
		telemetry.EndWithCode(s.active, telemetry.SuccessCode)
	}
	stageCtx, span := telemetry.StartIfTraced(telemetry.DetachTrace(base, s.root), name,
		trace.WithAttributes(attrs...))
	s.active = span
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

type idleEvaluation struct {
	sandboxID string
	span      telemetry.Span
	attempted bool
	reason    string
}

func startIdleEvaluation(ctx context.Context, c IdleCandidate) (context.Context, *idleEvaluation) {
	ctx, span := telemetry.StartSpanIfTraced(ctx, telemetry.SpanIdleEvaluate,
		telemetry.Str(telemetry.AttrSandboxID, c.SandboxID), telemetry.Str(telemetry.AttrNodeID, c.NodeID))
	return ctx, &idleEvaluation{span: span, sandboxID: c.SandboxID}
}

// A retry may be expected or caused by a dependency failure.
func (e *idleEvaluation) deferred(reason string) { e.reason = reason }

func (e *idleEvaluation) finish(ctx context.Context, code *int) {
	if r := recover(); r != nil {
		e.span.SetError("idle evaluation panic")
		e.span.End(nil)
		panic(r)
	}
	outcome := "deferred"
	switch *code {
	case http.StatusOK:
		outcome = "completed"
	case http.StatusConflict:
		outcome = "policy_changed"
	case http.StatusNotFound:
		outcome = "binding_missing"
	default:
		if e.attempted {
			outcome = "failed"
			e.span.SetError("idle action failed")
		} else {
			switch e.reason {
			case "sandbox_exited", "pause_binding_active", "lock_unavailable":
				telemetry.MarkIdleDeferred(ctx)
			default:
				e.span.SetError("idle evaluation unavailable")
			}
		}
	}
	e.span.SetAttrs(telemetry.Str("cube.idle.outcome", outcome))
	if outcome == "deferred" && e.reason != "" {
		e.span.SetAttrs(telemetry.Str("cube.idle.defer_reason", e.reason))
	}
	e.span.End(nil)
}

// Called only after acquiring the lock and revalidating the current policy.
func (e *idleEvaluation) action(ctx context.Context, action string, code *int) (context.Context, func()) {
	e.attempted = true
	e.span.SetAttrs(telemetry.Str(telemetry.AttrAction, action))
	name := telemetry.SpanIdleKill
	if action == "pause" {
		name = telemetry.SpanIdlePause
	}
	ctx, span := telemetry.StartSpanIfTraced(ctx, name, telemetry.Str(telemetry.AttrSandboxID, e.sandboxID))
	return ctx, func() {
		if *code != http.StatusOK {
			span.SetError("idle action failed")
		}
		span.End(nil)
	}
}
