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

func detachTemplateTrace(base, traceFrom context.Context) context.Context {
	return telemetry.DetachTrace(base, traceFrom)
}

func traceArtifactCleanup(ctx context.Context, artifactID, templateID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageCleanupMaster,
		trace.WithAttributes(
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
}

func traceTemplateWait(ctx context.Context, templateID string) func() {
	_, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateWait,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
	return func() { span.End() }
}

func distributeSpanAttrs(artifact *models.RootfsArtifact, templateID, jobID string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(telemetry.AttrJobID, jobID),
		attribute.String(telemetry.AttrTemplateID, templateID),
	}
	if artifact != nil {
		attrs = append(attrs, attribute.String(telemetry.AttrArtifactID, artifact.ArtifactID))
	}
	return attrs
}

func traceDistribute(ctx context.Context, artifact *models.RootfsArtifact, templateID, jobID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateDistribute,
		trace.WithAttributes(distributeSpanAttrs(artifact, templateID, jobID)...))
}

func traceNodeSlot(ctx context.Context, nodeID, jobID, templateID string) func() {
	_, end := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateNodeSlot,
		trace.WithAttributes(
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
	return func() { end(nil) }
}

type nodeRPCSpan struct {
	span trace.Span
}

func (s nodeRPCSpan) endErr(err error) {
	telemetry.End(s.span, err)
}

func (s nodeRPCSpan) endCode(code int) {
	telemetry.EndWithCode(s.span, code)
}

func traceNodeImage(ctx context.Context, nodeID, artifactID, jobID, templateID string) (context.Context, nodeRPCSpan) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateNodeImage,
		trace.WithAttributes(
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
	return ctx, nodeRPCSpan{span: span}
}

func traceImageReconcile(ctx context.Context, jobID, templateID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateImageReconcile,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
}

func traceImageComplete(ctx context.Context, jobID, templateID, artifactID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageComplete,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
		))
}

func traceTemplateRegistry(ctx context.Context, jobID, templateID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateRegistry,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
}

func traceTemplateFinalize(ctx context.Context, jobID, templateID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateFinalize,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
}

func traceImageRegister(ctx context.Context, jobID, artifactID, templateID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageRegister,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
}

func traceTemplateReplicate(ctx context.Context, templateID, jobID, artifactID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateReplicate,
		trace.WithAttributes(
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
		))
}

func traceNodeSnapshot(ctx context.Context, nodeID, artifactID, jobID, templateID string) (context.Context, nodeRPCSpan) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateNodeSnapshot,
		trace.WithAttributes(
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
	return ctx, nodeRPCSpan{span: span}
}

func dbReadSpan(ctx context.Context, table string) (context.Context, trace.Span) {
	return telemetry.StartIfTraced(ctx, telemetry.SpanTemplateDB,
		trace.WithAttributes(
			attribute.String(telemetry.AttrOperation, "select"),
			attribute.String(telemetry.AttrTable, table),
		))
}

// A missing snapshot is the normal fallback to a template definition.
func endSnapshotReadSpan(span trace.Span, err error) {
	if errors.Is(err, ErrSnapshotNotFound) {
		err = nil
	}
	telemetry.End(span, err)
}

func traceSnapshotDBRead(ctx context.Context, table string) (context.Context, func(error)) {
	ctx, span := dbReadSpan(ctx, table)
	return ctx, func(err error) { endSnapshotReadSpan(span, err) }
}

func traceDBRead(ctx context.Context, table string) (context.Context, func(error)) {
	ctx, span := dbReadSpan(ctx, table)
	return ctx, func(err error) { telemetry.End(span, err) }
}

func traceTemplateCache(ctx context.Context, templateID string) func(cacheHit bool) {
	_, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCache,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
	return func(cacheHit bool) {
		span.SetAttributes(attribute.Bool(telemetry.AttrCacheHit, cacheHit))
		span.End()
	}
}

func traceTemplateCommitSubmit(ctx context.Context, requestID, sandboxID, templateID, nodeID, nodeIP string) (context.Context, func(jobID string, reused bool, err error)) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitSubmit,
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, requestID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	return ctx, func(jobID string, reused bool, err error) {
		attrs := []attribute.KeyValue{attribute.Bool(telemetry.AttrReused, reused)}
		if jobID != "" {
			attrs = append(attrs, attribute.String(telemetry.AttrJobID, jobID))
		}
		span.SetAttributes(attrs...)
		telemetry.End(span, err)
	}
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

type commitCleanupSpan struct {
	span trace.Span
}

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
	telemetry.End(c.span, *errp)
}

// r must come from a recover() called directly by the deferred closure, never via a helper.
func endSnapshotStageSpan(span trace.Span, err error, r any) {
	if r != nil {
		telemetry.End(span, errors.Join(err, fmt.Errorf("snapshot stage panicked: %v", r)))
		panic(r)
	}
	telemetry.End(span, err)
}

type snapshotPrepareStageKey struct{}

type snapshotPrepareStage struct {
	span trace.Span
}

func withSnapshotPrepareStage(ctx context.Context, stage *snapshotPrepareStage) context.Context {
	return context.WithValue(ctx, snapshotPrepareStageKey{}, stage)
}

func snapshotPrepareStageFrom(ctx context.Context) *snapshotPrepareStage {
	stage, _ := ctx.Value(snapshotPrepareStageKey{}).(*snapshotPrepareStage)
	return stage
}

func (s *snapshotPrepareStage) end(err error) {
	if s == nil || s.span == nil {
		return
	}
	telemetry.End(s.span, err)
	s.span = nil
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (s *snapshotPrepareStage) finish(errp *error) {
	var err error
	if errp != nil {
		err = *errp
	}
	endSnapshotStageSpan(s.span, err, recover())
}

type snapshotRegisterStageKey struct{}

type snapshotRegisterStage struct {
	span trace.Span
}

func withSnapshotRegisterStage(ctx context.Context, stage *snapshotRegisterStage) context.Context {
	return context.WithValue(ctx, snapshotRegisterStageKey{}, stage)
}

func snapshotRegisterStageFrom(ctx context.Context) *snapshotRegisterStage {
	stage, _ := ctx.Value(snapshotRegisterStageKey{}).(*snapshotRegisterStage)
	return stage
}

func (s *snapshotRegisterStage) end(err error) {
	if s == nil || s.span == nil {
		return
	}
	telemetry.End(s.span, err)
	s.span = nil
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (s *snapshotRegisterStage) finish() {
	endSnapshotStageSpan(s.span, nil, recover())
}

func (s *snapshotRegisterStage) contextFor(ctx context.Context) context.Context {
	if s != nil && s.span != nil {
		return trace.ContextWithSpan(ctx, s.span)
	}
	return ctx
}

type snapshotCreatePrepareTrace struct {
	span trace.Span
}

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
func (t snapshotCreatePrepareTrace) finish(stage *snapshotPrepareStage, jobID, snapshotID *string, reused *bool, errp *error) {
	r := recover()
	attrs := []attribute.KeyValue{attribute.Bool(telemetry.AttrReused, *reused)}
	if *jobID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrJobID, *jobID))
	}
	if *snapshotID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrSnapshotID, *snapshotID))
	}
	t.span.SetAttributes(attrs...)
	if stage != nil && *errp == nil && r == nil {
		stage.span = t.span
		return
	}
	endSnapshotStageSpan(t.span, *errp, r)
}

type snapshotCreateJobTrace struct {
	captureSpan  trace.Span
	registerSpan trace.Span
}

func newSnapshotCreateJobTrace() *snapshotCreateJobTrace {
	return &snapshotCreateJobTrace{}
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *snapshotCreateJobTrace) finish(captureErrp, registerErrp *error) {
	if r := recover(); r != nil {
		panicErr := fmt.Errorf("snapshot create panicked: %v", r)
		telemetry.End(t.captureSpan, panicErr)
		telemetry.End(t.registerSpan, panicErr)
		panic(r)
	}
	telemetry.End(t.captureSpan, *captureErrp)
	telemetry.End(t.registerSpan, *registerErrp)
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

type snapshotRollbackPrepareTrace struct {
	span trace.Span
}

func traceSnapshotRollbackPrepare(ctx context.Context, stage *snapshotPrepareStage, requestID, sandboxID, snapshotID string) (context.Context, snapshotRollbackPrepareTrace) {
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

func newSnapshotRollbackJobTrace() *snapshotRollbackJobTrace {
	return &snapshotRollbackJobTrace{}
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t *snapshotRollbackJobTrace) finish(errp *error) {
	endSnapshotStageSpan(t.activeSpan, *errp, recover())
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

type snapshotCleanupTrace struct {
	span trace.Span
}

func traceSnapshotCreateCleanup(ctx context.Context, jobID, snapshotID, nodeIP string) (context.Context, snapshotCleanupTrace) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanSnapshotCreateCleanup,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrSnapshotID, snapshotID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	return ctx, snapshotCleanupTrace{span: span}
}

// finish must be deferred directly so recover() observes an in-flight panic.
func (t snapshotCleanupTrace) finish(errp *error) {
	endSnapshotStageSpan(t.span, *errp, recover())
}
