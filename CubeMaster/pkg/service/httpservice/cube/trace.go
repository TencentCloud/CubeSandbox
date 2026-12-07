// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel/attribute"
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

func traceTemplateJobCallback(ctx context.Context, header http.Header, jobID string, builtReport bool) (context.Context, func(error)) {
	if !builtReport {
		return ctx, func(error) {}
	}
	ctx, span := telemetry.Start(telemetry.ExtractHTTP(ctx, header), telemetry.SpanTemplateImageCallback,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
	return ctx, func(err error) { telemetry.End(span, err) }
}
