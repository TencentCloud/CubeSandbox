// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package telemetry

import (
	"context"
	"net/http"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

func TestParseSampler(t *testing.T) {
	tests := []struct {
		name string
		arg  string
		want string
	}{
		{"", "", "ParentBased{root:AlwaysOnSampler"},
		{"always_on", "", "AlwaysOnSampler"},
		{"always_off", "", "AlwaysOffSampler"},
		{"traceidratio", "0.25", "TraceIDRatioBased{0.25}"},
		{"parentbased_traceidratio", "0.1", "ParentBased{root:TraceIDRatioBased{0.1}"},
		{"parentbased_always_off", "", "ParentBased{root:AlwaysOffSampler"},
		// Invalid ratio or unknown sampler safely falls back to AlwaysOn instead of failing.
		{"traceidratio", "not-a-number", "AlwaysOnSampler"},
		{"traceidratio", "1.5", "AlwaysOnSampler"},
		{"traceidratio", "-0.1", "AlwaysOnSampler"},
		{"unknown_sampler", "0.5", "ParentBased{root:AlwaysOnSampler"},
	}

	for _, tc := range tests {
		s := ParseSampler(tc.name, tc.arg)
		if got := s.Description(); len(got) < len(tc.want) || got[:len(tc.want)] != tc.want {
			t.Errorf("ParseSampler(%q, %q) = %q, want prefix %q", tc.name, tc.arg, got, tc.want)
		}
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

func TestHTTPAndGRPCPaginationRoundTrip(t *testing.T) {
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
