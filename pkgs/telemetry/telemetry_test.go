// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package telemetry

import (
	"context"
	"net/http"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

func TestSamplerDecisions(t *testing.T) {
	tests := []struct {
		name, arg                          string
		root, sampledParent, droppedParent bool
	}{
		{"", "", true, true, false},
		{"always_on", "", true, true, true},
		{"always_off", "", false, false, false},
		{"traceidratio", "0", false, false, false},
		{"traceidratio", "NaN", true, true, true},
		{"traceidratio", "invalid", true, true, true},
		{"parentbased_traceidratio", "0", false, true, false},
		{"parentbased_traceidratio", "NaN", true, true, false},
		{"parentbased_traceidratio", "1.5", true, true, false},
		{"parentbased_traceidratio", "-0.1", true, true, false},
		{"parentbased_always_off", "", false, true, false},
		{"unknown_sampler", "0.5", true, true, false},
	}
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})
	for _, tc := range tests {
		t.Run(tc.name+"/"+tc.arg, func(t *testing.T) {
			t.Setenv(EnvTracesSampler, tc.name)
			t.Setenv(EnvTracesSamplerArg, tc.arg)
			shutdown, err := SetupWithExporter(tracetest.NewInMemoryExporter(), Config{Service: "test"})
			if err != nil {
				t.Fatal(err)
			}
			defer shutdown(context.Background())
			check := func(ctx context.Context, name string, want bool) {
				_, span := Start(ctx, "test", name)
				defer span.End()
				if got := span.SpanContext().IsSampled(); got != want {
					t.Errorf("%s sampled = %v, want %v", name, got, want)
				}
			}
			ctx := context.Background()
			check(ctx, "root", tc.root)
			check(trace.ContextWithRemoteSpanContext(ctx, parent.WithTraceFlags(trace.FlagsSampled)), "sampled", tc.sampledParent)
			check(trace.ContextWithRemoteSpanContext(ctx, parent), "dropped", tc.droppedParent)
		})
	}
}

type batchProbe struct {
	tracetest.InMemoryExporter
	exported chan string
}

func (p *batchProbe) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	name, _ := spans[0].Resource().Set().Value("service.name")
	p.exported <- name.AsString()
	return nil
}

func TestExporterRespectsBatchSizeAndExplicitService(t *testing.T) {
	t.Setenv(EnvServiceName, "environment")
	t.Setenv(EnvTracesSampler, "always_on")
	t.Setenv("OTEL_BSP_MAX_EXPORT_BATCH_SIZE", "1")
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "60000")
	cfg := Config{Service: "explicit"}
	if ResolveServiceName(cfg) != "environment" {
		t.Fatal("Setup must respect OTEL_SERVICE_NAME")
	}
	exp := &batchProbe{exported: make(chan string, 1)}
	shutdown, err := SetupWithExporter(exp, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(context.Background())
	_, span := Start(context.Background(), "test", "one")
	span.End()
	select {
	case got := <-exp.exported:
		if got != "explicit" {
			t.Fatalf("service.name = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a batch of one should export before the scheduled flush")
	}
}

func TestLogContextFields(t *testing.T) {
	if fields := LogContextFields(context.Background()); fields != nil {
		t.Fatalf("expected nil fields for untraced context, got %v", fields)
	}
	if fields := LogContextFields(nil); fields != nil {
		t.Fatalf("expected nil fields for nil context, got %v", fields)
	}

	exp := tracetest.NewInMemoryExporter()
	shutdown, err := SetupWithExporter(exp, Config{Service: "test-svc", Version: "1.2.3"})
	if err != nil {
		t.Fatalf("SetupWithExporter: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := StartSpan(context.Background(), "test-scope", "op", 200, Str("k", "v"))
	defer span.End(nil)

	fields := LogContextFields(ctx)
	if fields == nil {
		t.Fatal("expected trace_id/span_id fields for traced context")
	}
	if got, _ := fields["trace_id"].(string); got == "" || got != TraceID(ctx) {
		t.Fatalf("unexpected trace_id: %q vs %q", got, TraceID(ctx))
	}
	if got, _ := fields["span_id"].(string); got == "" || got != SpanID(ctx) {
		t.Fatalf("unexpected span_id: %q vs %q", got, SpanID(ctx))
	}
}

func TestHTTPAndGRPCPropagationRoundTrip(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	shutdown, err := SetupWithExporter(exp, Config{Service: "test-svc"})
	if err != nil {
		t.Fatalf("SetupWithExporter: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := StartSpan(context.Background(), "test-scope", "root", 200)
	defer span.End(nil)

	hdr := http.Header{}
	InjectHTTP(ctx, hdr)
	extractedHTTP := ExtractHTTP(context.Background(), hdr)
	if TraceID(extractedHTTP) != TraceID(ctx) {
		t.Fatalf("HTTP round-trip trace_id mismatch: %q vs %q", TraceID(extractedHTTP), TraceID(ctx))
	}

	outCtx := InjectGRPC(ctx)
	md, _ := metadata.FromOutgoingContext(outCtx)
	inCtx := metadata.NewIncomingContext(context.Background(), md)
	extractedGRPC := ExtractGRPC(inCtx)
	if TraceID(extractedGRPC) != TraceID(ctx) {
		t.Fatalf("gRPC round-trip trace_id mismatch: %q vs %q", TraceID(extractedGRPC), TraceID(ctx))
	}

	detached := DetachTrace(context.Background(), ctx)
	if !trace.SpanContextFromContext(detached).IsValid() || TraceID(detached) != TraceID(ctx) {
		t.Fatalf("DetachTrace did not preserve trace_id")
	}
}
