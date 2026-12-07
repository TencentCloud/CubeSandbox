// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
)

func detachBuildTrace(base, traceFrom context.Context) context.Context {
	return telemetry.DetachTrace(base, traceFrom)
}

func traceImageBuild(ctx context.Context, jobID, templateID, requestID string) (context.Context, func(error)) {
	return telemetry.Stage(ctx, telemetry.SpanTemplateImageBuild, trace.WithAttributes(
		attribute.String(telemetry.AttrJobID, jobID),
		attribute.String(telemetry.AttrTemplateID, templateID),
		attribute.String(telemetry.AttrRequestID, requestID),
	))
}

func tracePrepareSource(ctx context.Context, jobID string) (context.Context, func(*image.PreparedSource, error)) {
	ctx, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImagePrepareSource,
		trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
	return ctx, func(source *image.PreparedSource, err error) {
		if source != nil {
			span.SetAttributes(
				attribute.String(telemetry.AttrExportMode, source.ExportMode.Name()),
				attribute.Bool(telemetry.AttrPullDeferred, source.ExportMode != image.ExportModeDocker),
			)
		}
		telemetry.End(span, err)
	}
}

func traceSourceCleanup(ctx context.Context, jobID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateArtifactCleanup,
		trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
}

func traceResidueCleanup(ctx context.Context, jobID, artifactID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateArtifactCleanup,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
		))
}

type buildLockWaitTrace struct {
	span trace.Span
}

func traceBuildLockWait(ctx context.Context, jobID, templateID string) buildLockWaitTrace {
	_, span := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImageBuildLockWait,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
	return buildLockWaitTrace{span: span}
}

func (t buildLockWaitTrace) markReused() {
	t.span.SetAttributes(attribute.Bool(telemetry.AttrReused, true))
}

func (t buildLockWaitTrace) end(err error) {
	telemetry.End(t.span, err)
}

func markBuildReused(ctx context.Context) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool(telemetry.AttrReused, true))
}

func traceArtifactPublish(ctx context.Context, jobID, artifactID, storageBackend string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateArtifactPublish,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrStorageBackend, storageBackend),
		))
}

func traceArtifactCallback(ctx context.Context, jobID, artifactID string) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateArtifactCallback,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
		))
}

func traceReportAttempt(ctx context.Context, terminal bool, jobID string, attempt int) (context.Context, func(error)) {
	if !terminal {
		return ctx, func(error) {}
	}
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateArtifactReportAttempt,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.Int(telemetry.AttrAttempt, attempt),
		))
}

func traceReportBackoff(ctx context.Context, terminal bool, jobID string, attempt int, backoff time.Duration) (context.Context, func(error)) {
	if !terminal {
		return ctx, func(error) {}
	}
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateArtifactReportBackoff,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.Int(telemetry.AttrAttempt, attempt),
			attribute.Int64(telemetry.AttrWaitMS, backoff.Milliseconds()),
		))
}

func injectReportTrace(ctx context.Context, header http.Header) {
	telemetry.InjectHTTP(ctx, header)
}
