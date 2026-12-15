// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package telemetry provides shared OpenTelemetry tracing setup, sampling,
// propagation, and span helpers for CubeSandbox Go services.
package telemetry

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

const (
	EnvEndpoint         = "OTEL_EXPORTER_OTLP_ENDPOINT"
	EnvTracesEndpoint   = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	EnvServiceName      = "OTEL_SERVICE_NAME"
	EnvTracesSampler    = "OTEL_TRACES_SAMPLER"
	EnvTracesSamplerArg = "OTEL_TRACES_SAMPLER_ARG"

	AttrRetCode = "cube.ret_code"
)

// Bounded batch-exporter defaults keep tracing non-blocking when the local
// collector is slow or temporarily unreachable.
const (
	DefaultMaxQueueSize       = 2048
	DefaultMaxExportBatchSize = 512
	DefaultBatchTimeout       = 5 * time.Second
	DefaultExportTimeout      = 5 * time.Second
)

// Error text can include credentials, so spans record only a generic status.
const statusError = "error"

// Shutdown flushes and stops the active tracer provider.
type Shutdown func(context.Context) error

// Config configures OpenTelemetry tracing for a CubeSandbox Go service.
type Config struct {
	Service        string
	DefaultService string
	Version        string
}

// Enabled reports whether an OTLP traces endpoint is configured in the environment.
func Enabled() bool {
	return strings.TrimSpace(os.Getenv(EnvEndpoint)) != "" ||
		strings.TrimSpace(os.Getenv(EnvTracesEndpoint)) != ""
}

// ResolveServiceName returns the effective service.name for resource attributes.
func ResolveServiceName(cfg Config) string {
	service := strings.TrimSpace(cfg.Service)
	if service == "" {
		service = strings.TrimSpace(cfg.DefaultService)
	}
	if v := strings.TrimSpace(os.Getenv(EnvServiceName)); v != "" {
		service = v
	}
	return service
}

// SamplerFromEnv builds a trace sampler from OTEL_TRACES_SAMPLER and
// OTEL_TRACES_SAMPLER_ARG, falling back safely to ParentBased(AlwaysSample).
func SamplerFromEnv() sdktrace.Sampler {
	return ParseSampler(os.Getenv(EnvTracesSampler), os.Getenv(EnvTracesSamplerArg))
}

// ParseSampler parses standard OpenTelemetry sampler settings without failing
// startup on malformed values.
func ParseSampler(name, arg string) sdktrace.Sampler {
	ratio := parseRatio(arg)
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(ratio)
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	case "", "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	default:
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func parseRatio(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1.0
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0.0 || v > 1.0 {
		return 1.0
	}
	return v
}

// Setup initializes OTLP/gRPC tracing when an endpoint is configured.
func Setup(ctx context.Context, cfg Config) (Shutdown, error) {
	if !Enabled() {
		return noopShutdown, nil
	}
	// The exporter reads both endpoint variables and gives the traces-specific one precedence.
	exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithTimeout(DefaultExportTimeout))
	if err != nil {
		return nil, err
	}
	return SetupWithExporter(exp, cfg)
}

// SetupWithExporter installs a TracerProvider backed by exp using CubeSandbox's
// bounded batcher, sampler, and resource conventions.
func SetupWithExporter(exp sdktrace.SpanExporter, cfg Config) (Shutdown, error) {
	service := ResolveServiceName(cfg)
	attrs := []attribute.KeyValue{
		attribute.String("service.name", service),
	}
	if v := strings.TrimSpace(cfg.Version); v != "" {
		attrs = append(attrs, attribute.String("service.version", v))
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		attrs = append(attrs, attribute.String("host.name", strings.TrimSpace(host)))
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(SamplerFromEnv()),
		sdktrace.WithBatcher(
			exp,
			sdktrace.WithMaxQueueSize(DefaultMaxQueueSize),
			sdktrace.WithMaxExportBatchSize(DefaultMaxExportBatchSize),
			sdktrace.WithBatchTimeout(DefaultBatchTimeout),
			sdktrace.WithExportTimeout(DefaultExportTimeout),
		),
		sdktrace.WithResource(resource.NewSchemaless(attrs...)),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, nil
}

func noopShutdown(context.Context) error { return nil }

// Tracer returns an OpenTelemetry tracer for the given instrumentation scope.
func Tracer(scope string) trace.Tracer { return otel.Tracer(scope) }

// Start starts a span under scope; nil contexts use context.Background().
func Start(ctx context.Context, scope, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return Tracer(scope).Start(ctx, name, opts...)
}

// StartIfTraced starts a span only inside an existing valid trace.
func StartIfTraced(ctx context.Context, scope, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		if ctx == nil {
			ctx = context.Background()
		}
		return ctx, trace.SpanFromContext(ctx)
	}
	return Start(ctx, scope, name, opts...)
}

// End ends span, setting generic Error status when err != nil.
func End(span trace.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		span.SetStatus(codes.Error, statusError)
	}
	span.End()
}

// EndWithCode records cube.ret_code and ends span, setting Error status when code != successCode.
func EndWithCode(span trace.Span, code, successCode int) {
	if span == nil {
		return
	}
	span.SetAttributes(attribute.Int(AttrRetCode, code))
	if code != successCode {
		span.SetStatus(codes.Error, statusError)
	}
	span.End()
}

// Attr is an OpenTelemetry span attribute so callers do not import otel/attribute directly.
type Attr = attribute.KeyValue

func Str(k, v string) Attr         { return attribute.String(k, v) }
func Int(k string, v int) Attr     { return attribute.Int(k, v) }
func Int64(k string, v int64) Attr { return attribute.Int64(k, v) }
func Bool(k string, v bool) Attr   { return attribute.Bool(k, v) }

func withAttrs(attrs []Attr) []trace.SpanStartOption {
	if len(attrs) == 0 {
		return nil
	}
	return []trace.SpanStartOption{trace.WithAttributes(attrs...)}
}

// SetAttrs records attributes on the active span in ctx.
func SetAttrs(ctx context.Context, attrs ...Attr) {
	if ctx != nil && len(attrs) > 0 {
		trace.SpanFromContext(ctx).SetAttributes(attrs...)
	}
}

// RecordRetCode records a business return code on the active span in ctx without ending it.
func RecordRetCode(ctx context.Context, code, successCode int) {
	if ctx == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.Int(AttrRetCode, code))
	if code != successCode {
		span.SetStatus(codes.Error, "")
	}
}

// Span wraps an active trace.Span without exposing go.opentelemetry.io/otel types to callers.
type Span struct {
	span        trace.Span
	successCode int
}

// WrapSpan wraps a raw trace.Span with the service's success return code.
func WrapSpan(span trace.Span, successCode int) Span {
	return Span{span: span, successCode: successCode}
}

func (s Span) SetAttrs(attrs ...Attr) {
	if s.span != nil && len(attrs) > 0 {
		s.span.SetAttributes(attrs...)
	}
}

func (s Span) SetError(msg string) {
	if s.span != nil {
		s.span.SetStatus(codes.Error, msg)
	}
}

func (s Span) End(err error)    { End(s.span, err) }
func (s Span) EndCode(code int) { EndWithCode(s.span, code, s.successCode) }

func StartSpan(ctx context.Context, scope, name string, successCode int, attrs ...Attr) (context.Context, Span) {
	ctx, span := Start(ctx, scope, name, withAttrs(attrs)...)
	return ctx, WrapSpan(span, successCode)
}

func StartSpanIfTraced(ctx context.Context, scope, name string, successCode int, attrs ...Attr) (context.Context, Span) {
	ctx, span := StartIfTraced(ctx, scope, name, withAttrs(attrs)...)
	return ctx, WrapSpan(span, successCode)
}

func StartClientSpan(ctx context.Context, scope, name string, successCode int, attrs ...Attr) (context.Context, Span) {
	opts := append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient)}, withAttrs(attrs)...)
	ctx, span := Start(ctx, scope, name, opts...)
	return ctx, WrapSpan(span, successCode)
}

func StartClientSpanIfTraced(ctx context.Context, scope, name string, successCode int, attrs ...Attr) (context.Context, Span) {
	opts := append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient)}, withAttrs(attrs)...)
	ctx, span := StartIfTraced(ctx, scope, name, opts...)
	return ctx, WrapSpan(span, successCode)
}

func StartServerSpan(ctx context.Context, scope, name string, successCode int, attrs ...Attr) (context.Context, Span) {
	opts := append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}, withAttrs(attrs)...)
	ctx, span := Start(ctx, scope, name, opts...)
	return ctx, WrapSpan(span, successCode)
}

func StartServerSpanIfTraced(ctx context.Context, scope, name string, successCode int, attrs ...Attr) (context.Context, Span) {
	opts := append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}, withAttrs(attrs)...)
	ctx, span := StartIfTraced(ctx, scope, name, opts...)
	return ctx, WrapSpan(span, successCode)
}

// Stage starts a span and returns a finish function that ends it with err.
func Stage(ctx context.Context, scope, name string, attrs ...Attr) (context.Context, func(error)) {
	ctx, span := Start(ctx, scope, name, withAttrs(attrs)...)
	return ctx, func(err error) { End(span, err) }
}

// StageIfTraced starts a span only inside an existing trace and returns a finish function.
func StageIfTraced(ctx context.Context, scope, name string, attrs ...Attr) (context.Context, func(error)) {
	ctx, span := StartIfTraced(ctx, scope, name, withAttrs(attrs)...)
	return ctx, func(err error) { End(span, err) }
}

// TraceID returns the hex trace ID from ctx, or "" when ctx has no valid span.
func TraceID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID().String()
}

// SpanID returns the hex span ID from ctx, or "" when ctx has no valid span.
func SpanID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.SpanID().String()
}

// LogContextFields returns trace_id and span_id for structured log correlation
// when ctx carries a valid SpanContext, or nil otherwise.
func LogContextFields(ctx context.Context) map[string]interface{} {
	if ctx == nil {
		return nil
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return nil
	}
	return map[string]interface{}{
		"trace_id": sc.TraceID().String(),
		"span_id":  sc.SpanID().String(),
	}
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

// InjectGRPC copies outgoing metadata before adding W3C trace context.
func InjectGRPC(ctx context.Context) context.Context {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	otel.GetTextMapPropagator().Inject(ctx, mdCarrier(md))
	return metadata.NewOutgoingContext(ctx, md)
}

// ExtractGRPC extracts W3C trace context from incoming gRPC metadata when ctx
// does not already hold a valid span context.
func ExtractGRPC(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok || md == nil {
		return ctx
	}
	return otel.GetTextMapPropagator().Extract(ctx, mdCarrier(md))
}

func ExtractHTTP(ctx context.Context, header http.Header) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(header))
}

func InjectHTTP(ctx context.Context, header http.Header) {
	if ctx == nil {
		return
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(header))
}

// DetachTrace copies only the trace parent from traceFrom while retaining base
// cancellation and values.
func DetachTrace(base, traceFrom context.Context) context.Context {
	if base == nil {
		base = context.Background()
	}
	if traceFrom == nil {
		return base
	}
	return trace.ContextWithSpanContext(base, trace.SpanContextFromContext(traceFrom))
}
