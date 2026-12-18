// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
)

func distributeSpanAttrs(artifact *models.RootfsArtifact, templateID, jobID string) []telemetry.Attr {
	attrs := []telemetry.Attr{
		telemetry.Str(telemetry.AttrJobID, jobID),
		telemetry.Str(telemetry.AttrTemplateID, templateID),
	}
	if artifact != nil {
		attrs = append(attrs, telemetry.Str(telemetry.AttrArtifactID, artifact.ArtifactID))
	}
	return attrs
}

// A missing snapshot is the normal fallback to a template definition.
func endSnapshotReadSpan(span trace.Span, err error) {
	if errors.Is(err, ErrSnapshotNotFound) {
		err = nil
	}
	telemetry.End(span, err)
}

func traceSnapshotDBRead(ctx context.Context, table string) (context.Context, func(error)) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateDB,
		trace.WithAttributes(
			attribute.String(telemetry.AttrOperation, "select"),
			attribute.String(telemetry.AttrTable, table),
		))
	return ctx, func(err error) { endSnapshotReadSpan(span, err) }
}

func derefErr(errp *error) error {
	if errp == nil {
		return nil
	}
	return *errp
}

// r must come from a recover() called directly by the deferred function, never via a helper.
func endSnapshotStageSpan(span trace.Span, err error, r any) {
	if r != nil {
		telemetry.End(span, errors.Join(err, fmt.Errorf("snapshot stage panicked: %v", r)))
		panic(r)
	}
	telemetry.End(span, err)
}

type templateCommitRunTrace struct {
	runSpan      trace.Span
	snapshotSpan trace.Span
	registerSpan trace.Span
}

func startTemplateCommitRun(ctx context.Context, jobID, requestID, templateID, sandboxID, nodeID, nodeIP string) (context.Context, *templateCommitRunTrace) {
	ctx, runSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitRun,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrRequestID, requestID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	return ctx, &templateCommitRunTrace{runSpan: runSpan}
}

func (t *templateCommitRunTrace) startSnapshot(ctx context.Context, sandboxID, templateID, nodeIP string) context.Context {
	snapshotCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitSnapshot,
		trace.WithAttributes(
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	t.snapshotSpan = span
	return snapshotCtx
}

func (t *templateCommitRunTrace) endSnapshotErr(err error) {
	telemetry.End(t.snapshotSpan, err)
	t.snapshotSpan = nil
}

func (t *templateCommitRunTrace) endSnapshotCode(retCode int) {
	telemetry.EndWithCode(t.snapshotSpan, retCode)
	t.snapshotSpan = nil
}

func (t *templateCommitRunTrace) startRegister(ctx context.Context, jobID, templateID string) context.Context {
	registerCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitRegister,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
	t.registerSpan = span
	return registerCtx
}

func (t *templateCommitRunTrace) finish(jobErr error) {
	telemetry.End(t.registerSpan, jobErr)
	telemetry.End(t.snapshotSpan, jobErr)
	telemetry.End(t.runSpan, jobErr)
}

type commitCleanupSpan struct{ span trace.Span }

func traceTemplateCommitCleanup(ctx context.Context, templateID, nodeIP string) (context.Context, commitCleanupSpan) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitCleanup,
		trace.WithAttributes(
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	return ctx, commitCleanupSpan{span: span}
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (c commitCleanupSpan) finish(errp *error) {
	if r := recover(); r != nil {
		telemetry.End(c.span, errors.New("cleanup panicked"))
		panic(r)
	}
	telemetry.End(c.span, derefErr(errp))
}

type snapshotPrepareStageKey struct{}
type snapshotRegisterStageKey struct{}

// snapshotStage holds a single span handed off across synchronous snapshot stages.
type snapshotStage struct{ span trace.Span }

func withSnapshotPrepareStage(ctx context.Context, s *snapshotStage) context.Context {
	return context.WithValue(ctx, snapshotPrepareStageKey{}, s)
}

func snapshotPrepareStageFrom(ctx context.Context) *snapshotStage {
	s, _ := ctx.Value(snapshotPrepareStageKey{}).(*snapshotStage)
	return s
}

func withSnapshotRegisterStage(ctx context.Context, s *snapshotStage) context.Context {
	return context.WithValue(ctx, snapshotRegisterStageKey{}, s)
}

func snapshotRegisterStageFrom(ctx context.Context) *snapshotStage {
	s, _ := ctx.Value(snapshotRegisterStageKey{}).(*snapshotStage)
	return s
}

func (s *snapshotStage) end(err error) {
	if s == nil || s.span == nil {
		return
	}
	telemetry.End(s.span, err)
	s.span = nil
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (s *snapshotStage) finish(errp *error) {
	r := recover()
	if s == nil {
		if r != nil {
			panic(r)
		}
		return
	}
	endSnapshotStageSpan(s.span, derefErr(errp), r)
}

func (s *snapshotStage) contextFor(ctx context.Context) context.Context {
	if s != nil && s.span != nil {
		return trace.ContextWithSpan(ctx, s.span)
	}
	return ctx
}

type snapshotCreatePrepareTrace struct{ span trace.Span }

func traceSnapshotCreatePrepare(ctx context.Context, requestID, sandboxID, nodeID, nodeIP string) (context.Context, snapshotCreatePrepareTrace) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotCreatePrepare,
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, requestID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	return ctx, snapshotCreatePrepareTrace{span: span}
}

func (t snapshotCreatePrepareTrace) setBackend(backend string) {
	t.span.SetAttributes(attribute.String(telemetry.AttrBackend, backend))
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t snapshotCreatePrepareTrace) finish(stage *snapshotStage, jobID, snapshotID *string, reused *bool, errp *error) {
	r := recover()
	var attrs []attribute.KeyValue
	if reused != nil {
		attrs = append(attrs, attribute.Bool(telemetry.AttrReused, *reused))
	}
	if jobID != nil && *jobID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrJobID, *jobID))
	}
	if snapshotID != nil && *snapshotID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrSnapshotID, *snapshotID))
	}
	t.span.SetAttributes(attrs...)
	err := derefErr(errp)
	if stage != nil && err == nil && r == nil {
		stage.span = t.span
		return
	}
	endSnapshotStageSpan(t.span, err, r)
}

type snapshotCreateJobTrace struct {
	captureSpan  trace.Span
	registerSpan trace.Span
}

func newSnapshotCreateJobTrace() *snapshotCreateJobTrace { return &snapshotCreateJobTrace{} }

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *snapshotCreateJobTrace) finish(captureErrp, registerErrp *error) {
	if r := recover(); r != nil {
		panicErr := fmt.Errorf("snapshot create panicked: %v", r)
		telemetry.End(t.captureSpan, panicErr)
		telemetry.End(t.registerSpan, panicErr)
		panic(r)
	}
	telemetry.End(t.captureSpan, derefErr(captureErrp))
	telemetry.End(t.registerSpan, derefErr(registerErrp))
}

func (t *snapshotCreateJobTrace) startCapture(ctx context.Context, jobID, snapshotID, sandboxID, nodeID, nodeIP string) context.Context {
	captureCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotCreateCapture,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	t.captureSpan = span
	return captureCtx
}

func (t *snapshotCreateJobTrace) setCaptureBackend(backend string) {
	if t.captureSpan != nil {
		t.captureSpan.SetAttributes(attribute.String(telemetry.AttrBackend, backend))
	}
}

func (t *snapshotCreateJobTrace) endCaptureOK() {
	telemetry.End(t.captureSpan, nil)
	t.captureSpan = nil
}

func (t *snapshotCreateJobTrace) startRegister(ctx context.Context, jobID, snapshotID, sandboxID, nodeID, nodeIP string) context.Context {
	registerCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotCreateRegister,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	t.registerSpan = span
	return registerCtx
}

type snapshotRollbackPrepareTrace struct{ span trace.Span }

func traceSnapshotRollbackPrepare(ctx context.Context, stage *snapshotStage, requestID, sandboxID, snapshotID string) (context.Context, snapshotRollbackPrepareTrace) {
	prepareCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotRollbackPrepare,
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, requestID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
		))
	stage.span = span
	return prepareCtx, snapshotRollbackPrepareTrace{span: span}
}

func (t snapshotRollbackPrepareTrace) setBackend(backend string) {
	t.span.SetAttributes(attribute.String(telemetry.AttrBackend, backend))
}

func (t snapshotRollbackPrepareTrace) setOutcome(reused bool, jobID, nodeID, nodeIP string) {
	attrs := []attribute.KeyValue{attribute.Bool(telemetry.AttrReused, reused)}
	if jobID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrJobID, jobID))
	}
	if nodeID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrNodeID, nodeID))
	}
	if nodeIP != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrNodeIP, nodeIP))
	}
	t.span.SetAttributes(attrs...)
}

type snapshotRollbackJobTrace struct {
	activeSpan   trace.Span
	restoreSpan  trace.Span
	registerSpan trace.Span
}

func newSnapshotRollbackJobTrace() *snapshotRollbackJobTrace { return &snapshotRollbackJobTrace{} }

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *snapshotRollbackJobTrace) finish(errp *error) {
	endSnapshotStageSpan(t.activeSpan, derefErr(errp), recover())
}

func (t *snapshotRollbackJobTrace) startRestore(ctx context.Context, jobID, snapshotID, sandboxID, nodeID, nodeIP, backend string) context.Context {
	restoreCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotRollbackRestore,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
			attribute.String(telemetry.AttrBackend, backend),
		))
	t.restoreSpan = span
	t.activeSpan = span
	return restoreCtx
}

func (t *snapshotRollbackJobTrace) markRestoreError() {
	if t.restoreSpan != nil {
		t.restoreSpan.SetStatus(codes.Error, "")
	}
}

func (t *snapshotRollbackJobTrace) markRestoreRetCode(code int) {
	if t.restoreSpan != nil {
		t.restoreSpan.SetAttributes(attribute.Int(telemetry.AttrRetCode, code))
	}
}

func (t *snapshotRollbackJobTrace) endRestoreOK() {
	telemetry.End(t.restoreSpan, nil)
	t.restoreSpan = nil
	t.activeSpan = nil
}

func (t *snapshotRollbackJobTrace) startRegister(ctx context.Context, jobID, snapshotID, sandboxID, nodeID, nodeIP string) context.Context {
	registerCtx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotRollbackRegister,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	t.registerSpan = span
	t.activeSpan = span
	return registerCtx
}

func (t *snapshotRollbackJobTrace) markRegisterError() {
	if t.registerSpan != nil {
		t.registerSpan.SetStatus(codes.Error, "")
	}
}

func (t *snapshotRollbackJobTrace) handoffOrEndRegister(ctx context.Context) {
	if stage := snapshotRegisterStageFrom(ctx); stage != nil {
		stage.span = t.registerSpan
	} else {
		telemetry.End(t.registerSpan, nil)
	}
	t.registerSpan = nil
	t.activeSpan = nil
}

func traceSnapshotCreateCleanup(ctx context.Context, jobID, snapshotID, nodeIP string) (context.Context, *snapshotStage) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotCreateCleanup,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	return ctx, &snapshotStage{span: span}
}
