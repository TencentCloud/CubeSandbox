// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// traceParent aliases trace.SpanContext so background dispatch callers and tests
// pass a parent trace context without importing OpenTelemetry packages.
type traceParent = trace.SpanContext

func traceParentFromContext(ctx context.Context) traceParent {
	return trace.SpanContextFromContext(ctx)
}

func contextWithTraceParent(base context.Context, parent traceParent) context.Context {
	return trace.ContextWithSpanContext(base, parent)
}

func detachHTTPTrace(base, traceFrom context.Context) context.Context {
	return telemetry.DetachTrace(base, traceFrom)
}

func recordHTTPRetCode(ctx context.Context, code int) {
	telemetry.RecordRetCode(ctx, code)
}

func traceCreateTemplate(ctx context.Context) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanCreateTemplate)
}

func traceTemplateRequest(ctx context.Context, templateID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateRequest,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
}

func traceTemplateKind(ctx context.Context, templateID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateKind,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
}

func markTemplateLocalitySkipped(ctx context.Context) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool(telemetry.AttrLocalitySkipped, true))
}

func traceTemplateLocality(ctx context.Context, templateID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateLocality,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
}

func traceTemplateBind(ctx context.Context, templateID string) func(error) {
	_, end := telemetry.Stage(ctx, telemetry.SpanTemplateBind,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
	return end
}

type sandboxCreateTrace struct {
	span trace.Span
}

func traceSandboxCreate(ctx context.Context, req *types.CreateCubeSandboxReq) (context.Context, sandboxCreateTrace) {
	ctx, span := telemetry.Start(ctx, telemetry.SpanCreate, trace.WithAttributes(
		attribute.String(telemetry.AttrRequestID, req.RequestID),
		attribute.String(telemetry.AttrInstanceType, req.InstanceType),
	))
	return ctx, sandboxCreateTrace{span: span}
}

func (t sandboxCreateTrace) setCreated(sandboxID, nodeID string) {
	t.span.SetAttributes(
		attribute.String(telemetry.AttrSandboxID, sandboxID),
		attribute.String(telemetry.AttrNodeID, nodeID),
	)
}

func (t sandboxCreateTrace) finish(req *types.CreateCubeSandboxReq, retCode int) {
	t.span.SetAttributes(
		attribute.String(telemetry.AttrTemplateID, req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]),
		attribute.String(AttrCreateMode, createMode(req)),
	)
	telemetry.EndWithCode(t.span, retCode)
}

func traceRegisterRef(ctx context.Context, templateID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanRegisterRef,
		trace.WithAttributes(attribute.String(telemetry.AttrTemplateID, templateID)))
}

func setSpanRequestID(ctx context.Context, requestID string) {
	if requestID == "" {
		return
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(telemetry.AttrRequestID, requestID))
}

func setSpanSandboxID(ctx context.Context, sandboxID string) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(telemetry.AttrSandboxID, sandboxID))
}

func setSpanRollbackTarget(ctx context.Context, sandboxID, snapshotID string) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String(telemetry.AttrSandboxID, sandboxID),
		attribute.String(telemetry.AttrSnapshotID, snapshotID),
	)
}

func setSpanJobID(ctx context.Context, jobID string) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(telemetry.AttrJobID, jobID))
}

func setSpanSnapshotCreated(ctx context.Context, snapshotID, jobID string) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String(telemetry.AttrSnapshotID, snapshotID),
		attribute.String(telemetry.AttrJobID, jobID),
	)
}

type templateImageSubmitTrace struct {
	span trace.Span
}

func traceTemplateImageSubmit(ctx context.Context) (context.Context, templateImageSubmitTrace) {
	ctx, span := telemetry.Start(ctx, telemetry.SpanTemplateImageSubmit)
	return ctx, templateImageSubmitTrace{span: span}
}

func (t templateImageSubmitTrace) setJob(jobID, templateID, requestID, instanceType string) {
	t.span.SetAttributes(
		attribute.String(telemetry.AttrJobID, jobID),
		attribute.String(telemetry.AttrTemplateID, templateID),
		attribute.String(telemetry.AttrRequestID, requestID),
		attribute.String(telemetry.AttrInstanceType, instanceType),
	)
}

func (t templateImageSubmitTrace) finish(retCode int) {
	telemetry.EndWithCode(t.span, retCode)
}

func traceTemplateImageDispatch(ctx context.Context, jobID, templateID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateImageDispatch,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
}

type templateSubmitAttemptTrace struct {
	span trace.Span
}

func traceTemplateSubmitAttempt(ctx context.Context, jobID string, attempt int) (context.Context, templateSubmitAttemptTrace) {
	ctx, span := telemetry.Start(ctx, telemetry.SpanTemplateSubmitAttempt,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.Int(telemetry.AttrAttempt, attempt),
		))
	return ctx, templateSubmitAttemptTrace{span: span}
}

func (t templateSubmitAttemptTrace) setHTTPStatus(statusCode int) {
	t.span.SetAttributes(attribute.Int("http.response.status_code", statusCode))
}

func (t templateSubmitAttemptTrace) markDuplicate() {
	t.span.SetAttributes(attribute.Bool(telemetry.AttrDuplicate, true))
}

func (t templateSubmitAttemptTrace) end(err error) {
	telemetry.End(t.span, err)
}

func traceTemplateDispatchBackoff(ctx context.Context, jobID string, attempt int, wait time.Duration) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateDispatchBackoff,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.Int(telemetry.AttrAttempt, attempt),
			attribute.Int64(telemetry.AttrWaitMS, wait.Milliseconds()),
		))
}

func traceTemplateJobCallback(ctx context.Context, header http.Header, jobID string, builtReport bool) (context.Context, func(error)) {
	if !builtReport {
		return ctx, func(error) {}
	}
	ctx = telemetry.ExtractHTTP(ctx, header)
	return telemetry.Stage(ctx, telemetry.SpanTemplateImageCallback,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
}
