// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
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

// Internal wake requests only continue a sampled CubeProxy trace.
func traceIdleWake(ctx context.Context, header http.Header, id string) (context.Context, func(int)) {
	if len(header.Values("traceparent")) != 1 {
		return ctx, func(int) {}
	}
	parent := telemetry.ExtractHTTP(ctx, header)
	sc := trace.SpanContextFromContext(parent)
	if !sc.IsValid() || !sc.IsSampled() {
		return ctx, func(int) {}
	}
	ctx, span := telemetry.StartIfTraced(parent, "POST /internal/v1/idle/wake", trace.WithSpanKind(trace.SpanKindServer))
	if len(id) <= 128 {
		span.SetAttributes(attribute.String(telemetry.AttrSandboxID, id))
	}
	return ctx, func(status int) {
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		if status >= 500 {
			span.SetStatus(codes.Error, http.StatusText(status))
		}
		span.End()
	}
}

func traceTemplateJobCallback(ctx context.Context, header http.Header, jobID string, builtReport bool) (context.Context, func(error)) {
	if !builtReport {
		return ctx, func(error) {}
	}
	ctx, span := telemetry.Start(telemetry.ExtractHTTP(ctx, header), telemetry.SpanTemplateImageCallback,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
	return ctx, func(err error) { telemetry.End(span, err) }
}
