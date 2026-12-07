// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package telemetry provides tracing for sandbox lifecycle operations.
package telemetry

import (
	"context"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

const Scope = "github.com/tencentcloud/CubeSandbox/Cubelet"

const (
	EnvEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	EnvTracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	EnvServiceName    = "OTEL_SERVICE_NAME"

	defaultServiceName = "cubelet"
)

const SuccessCode = int(errorcode.ErrorCode_Success)

const (
	SpanDelete           = "cubelet.sandbox.delete"
	SpanCreate           = "cubelet.create"
	SpanCreateLock       = "cubelet.create.lifecycle_lock"
	SpanWorkflow         = "cubelet.workflow"
	SpanStep             = "cubelet.workflow.step"
	SpanAction           = "cubelet.workflow.action"
	SpanProbe            = "cubelet.probe"
	SpanRuntimeContainer = "cubelet.runtime.container"
	SpanRuntimeTask      = "cubelet.runtime.task"
	SpanRuntimeStart     = "cubelet.runtime.start"
	SpanImageCreate      = "cubelet.image.create"
	SpanImageAppSnapshot = "cubelet.image.app_snapshot"

	SpanTemplateCommit        = "cubelet.template.commit"
	SpanTemplateCommitLock    = "cubelet.template.commit.lifecycle_lock"
	SpanTemplateCommitPrepare = "cubelet.template.commit.prepare"
	SpanTemplateCommitCapture = "cubelet.template.commit.capture"
	SpanTemplateCommitRootfs  = "cubelet.template.commit.rootfs"
	SpanTemplateCommitResume  = "cubelet.template.commit.resume"
	SpanTemplateCommitPublish = "cubelet.template.commit.publish"

	SpanRollback         = "cubelet.snapshot.rollback"
	SpanRollbackLock     = "cubelet.snapshot.rollback.lifecycle_lock"
	SpanRollbackPrepare  = "cubelet.snapshot.rollback.prepare"
	SpanRollbackRestore  = "cubelet.snapshot.rollback.restore"
	SpanRollbackFinalize = "cubelet.snapshot.rollback.finalize"

	SpanPause         = "cubelet.sandbox.pause"
	SpanPauseLock     = "cubelet.sandbox.pause.lifecycle_lock"
	SpanPausePrepare  = "cubelet.sandbox.pause.prepare"
	SpanPauseCapture  = "cubelet.sandbox.pause.capture"
	SpanPausePublish  = "cubelet.sandbox.pause.publish"
	SpanPauseTeardown = "cubelet.sandbox.pause.teardown"
)

const (
	AttrRequestID    = "cube.request_id"
	AttrSandboxID    = "cube.sandbox_id"
	AttrSnapshotID   = "cube.snapshot_id"
	AttrTemplateID   = "cube.template_id"
	AttrArtifactID   = "cube.artifact_id"
	AttrInstanceType = "cube.instance_type"
	AttrRetCode      = "cube.ret_code"
	AttrWorkflow     = "cube.workflow"
	AttrStep         = "cube.step"
	AttrAction       = "cube.action"
	AttrSnapshotType = "cube.snapshot.type"
	AttrBackend      = "cube.backend"
)

type Shutdown func(context.Context) error

func Setup(ctx context.Context, service string) (Shutdown, error) {
	if strings.TrimSpace(os.Getenv(EnvEndpoint)) == "" && strings.TrimSpace(os.Getenv(EnvTracesEndpoint)) == "" {
		return noopShutdown, nil
	}
	if service == "" {
		service = defaultServiceName
	}
	if v := strings.TrimSpace(os.Getenv(EnvServiceName)); v != "" {
		service = v
	}
	// The exporter reads both endpoint variables and gives the traces-specific one precedence.
	exp, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, err
	}
	return SetupWithExporter(exp, service)
}

func SetupWithExporter(exp sdktrace.SpanExporter, service string) (Shutdown, error) {
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", service))),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, nil
}

func noopShutdown(context.Context) error { return nil }

func Tracer() trace.Tracer { return otel.Tracer(Scope) }

// Start starts a span; nil contexts use Background.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return Tracer().Start(ctx, name, opts...)
}

// StartIfTraced starts a span only inside an existing trace.
func StartIfTraced(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, trace.SpanFromContext(ctx)
	}
	return Start(ctx, name, opts...)
}

// DetachTrace carries only the trace parent from traceFrom into base.
func DetachTrace(base, traceFrom context.Context) context.Context {
	return trace.ContextWithSpanContext(base, trace.SpanContextFromContext(traceFrom))
}

// Error text can include credentials, so spans record only a generic status.
const statusError = "error"

func End(span trace.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		span.SetStatus(codes.Error, statusError)
	}
	span.End()
}

func EndWithCode(span trace.Span, code int) {
	if span == nil {
		return
	}
	span.SetAttributes(attribute.Int(AttrRetCode, code))
	if code != SuccessCode {
		span.SetStatus(codes.Error, statusError)
	}
	span.End()
}

// Attr is an OpenTelemetry span attribute so callers do not import otel/attribute directly.
type Attr = attribute.KeyValue

func Str(k, v string) Attr { return attribute.String(k, v) }

func withAttrs(attrs []Attr) []trace.SpanStartOption {
	if len(attrs) == 0 {
		return nil
	}
	return []trace.SpanStartOption{trace.WithAttributes(attrs...)}
}

// Span wraps an active trace.Span without exposing go.opentelemetry.io/otel types to callers.
type Span struct{ span trace.Span }

func (s Span) SetAttrs(attrs ...Attr) {
	if s.span != nil && len(attrs) > 0 {
		s.span.SetAttributes(attrs...)
	}
}

func (s Span) End(err error)    { End(s.span, err) }
func (s Span) EndCode(code int) { EndWithCode(s.span, code) }

func StartSpan(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	ctx, span := Start(ctx, name, withAttrs(attrs)...)
	return ctx, Span{span: span}
}

func StartSpanIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	ctx, span := StartIfTraced(ctx, name, withAttrs(attrs)...)
	return ctx, Span{span: span}
}

func StartGRPC(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	ctx = ExtractGRPC(ctx)
	opts := append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}, withAttrs(attrs)...)
	ctx, span := Start(ctx, name, opts...)
	return ctx, Span{span: span}
}

func StartGRPCIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	ctx = ExtractGRPC(ctx)
	opts := append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}, withAttrs(attrs)...)
	ctx, span := StartIfTraced(ctx, name, opts...)
	return ctx, Span{span: span}
}

// Stage starts a span and returns a finish function that ends it with err.
func Stage(ctx context.Context, name string, attrs ...Attr) (context.Context, func(error)) {
	ctx, span := Start(ctx, name, withAttrs(attrs)...)
	return ctx, func(err error) { End(span, err) }
}

// StageIfTraced starts a span only inside an existing trace and returns a finish function.
func StageIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, func(error)) {
	ctx, span := StartIfTraced(ctx, name, withAttrs(attrs)...)
	return ctx, func(err error) { End(span, err) }
}

// mdCarrier preserves the lower-case keys required by gRPC metadata.
type mdCarrier metadata.MD

func (c mdCarrier) Get(key string) string {
	if vs := metadata.MD(c).Get(key); len(vs) > 0 {
		return vs[0]
	}
	return ""
}

func (c mdCarrier) Set(key, value string) { metadata.MD(c).Set(key, value) }

func (c mdCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

func ExtractGRPC(ctx context.Context) context.Context {
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok || md == nil {
		return ctx
	}
	return otel.GetTextMapPropagator().Extract(ctx, mdCarrier(md))
}
