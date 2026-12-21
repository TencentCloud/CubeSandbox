// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package telemetry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

type recordingExporter struct {
	mu    sync.Mutex
	spans []sdktrace.ReadOnlySpan
}

func (e *recordingExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.spans = append(e.spans, spans...)
	return nil
}

func (e *recordingExporter) Shutdown(context.Context) error { return nil }

func (e *recordingExporter) snapshot() []sdktrace.ReadOnlySpan {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]sdktrace.ReadOnlySpan, len(e.spans))
	copy(out, e.spans)
	return out
}

func setupTest(t *testing.T) (*recordingExporter, func()) {
	t.Helper()
	exp := &recordingExporter{}
	shutdown, err := SetupWithExporter(exp, "cubemaster-test")
	if err != nil {
		t.Fatalf("SetupWithExporter: %v", err)
	}
	var once sync.Once
	flush := func() {
		once.Do(func() {
			if err := shutdown(context.Background()); err != nil {
				t.Errorf("shutdown: %v", err)
			}
		})
	}
	t.Cleanup(flush)
	return exp, flush
}

func attr(t *testing.T, span sdktrace.ReadOnlySpan, key string) attribute.Value {
	t.Helper()
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value
		}
	}
	t.Fatalf("span %q has no attribute %q", span.Name(), key)
	return attribute.Value{}
}

func TestSetupDisabledKeepsTracingOff(t *testing.T) {
	t.Setenv(EnvEndpoint, "")
	t.Setenv(EnvTracesEndpoint, "")
	otel.SetTracerProvider(trace.NewNoopTracerProvider())

	shutdown, err := Setup(context.Background(), "cubemaster-test")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("noop shutdown: %v", err)
	}

	if _, span := Start(context.Background(), SpanCreate); span.IsRecording() {
		t.Fatal("tracing must stay off when OTEL_EXPORTER_OTLP_ENDPOINT is unset")
	}
}

func TestSetupTracesEndpointOnlyEnablesTracing(t *testing.T) {
	t.Setenv(EnvEndpoint, "")
	t.Setenv(EnvTracesEndpoint, "http://127.0.0.1:4317")
	otel.SetTracerProvider(trace.NewNoopTracerProvider())

	shutdown, err := Setup(context.Background(), "cubemaster-test")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() {
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}()
	_, span := Start(context.Background(), SpanCreate)
	if !span.IsRecording() {
		t.Fatal("traces-specific endpoint must enable tracing")
	}
}

func TestEndWithCodeMarksBusinessFailure(t *testing.T) {
	exp, flush := setupTest(t)

	_, ok := Start(context.Background(), SpanCreate)
	EndWithCode(ok, SuccessCode)

	_, bad := Start(context.Background(), SpanCreateCubelet)
	EndWithCode(bad, 500)

	flush()
	spans := exp.snapshot()
	if len(spans) != 2 {
		t.Fatalf("want 2 spans, got %d", len(spans))
	}

	for _, span := range spans {
		if span.Name() == SpanCreateCubelet {
			if span.Status().Code != codes.Error {
				t.Errorf("failed create span status = %v, want Error", span.Status().Code)
			}
			if got := attr(t, span, AttrRetCode).AsInt64(); got != 500 {
				t.Errorf("%s = %d, want 500", AttrRetCode, got)
			}
			continue
		}
		if span.Status().Code != codes.Unset {
			t.Errorf("successful span status = %v, want Unset", span.Status().Code)
		}
		if got := attr(t, span, AttrRetCode).AsInt64(); got != SuccessCode {
			t.Errorf("successful %s = %d, want %d", AttrRetCode, got, SuccessCode)
		}
	}
}

func TestGinMiddlewareContinuesTraceAndNamesRoute(t *testing.T) {
	exp, flush := setupTest(t)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(GinMiddleware())
	r.POST("/cube/sandbox", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/cube/sandbox", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.POST("/cube/sandbox/list", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodPost, "/cube/sandbox", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	r.ServeHTTP(httptest.NewRecorder(), req)

	for _, other := range []struct{ method, path string }{
		{http.MethodGet, "/cube/sandbox"},
		{http.MethodPost, "/cube/sandbox/list"},
	} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(other.method, other.path, nil))
	}
	flush()

	spans := exp.snapshot()
	if len(spans) != 1 {
		t.Fatalf("want only the create request spanned, got %d spans", len(spans))
	}
	span := spans[0]
	if span.Name() != "POST /cube/sandbox" {
		t.Errorf("span name = %q, want the route pattern", span.Name())
	}
	if span.SpanKind() != trace.SpanKindServer {
		t.Errorf("span kind = %v, want server", span.SpanKind())
	}
	if got := span.Parent().TraceID().String(); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("parent trace id = %s, want the incoming traceparent trace id", got)
	}
	if got := attr(t, span, "http.response.status_code").AsInt64(); got != http.StatusOK {
		t.Errorf("http.response.status_code = %d, want 200", got)
	}
}

func TestGinMiddlewareTracesSandboxDelete(t *testing.T) {
	exp, flush := setupTest(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(GinMiddleware())
	r.DELETE("/cube/sandbox", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	// The :sandbox_id variant is a separate tracedRoutes key; registering it
	// here catches a key/path mismatch that would silently drop its spans.
	r.DELETE("/cube/sandbox/:sandbox_id", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.DELETE("/cube/template", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	for _, path := range []string{"/cube/sandbox", "/cube/sandbox/sbx-1", "/cube/template"} {
		req := httptest.NewRequest(http.MethodDelete, path, nil)
		req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	flush()

	spans := exp.snapshot()
	if len(spans) != 2 {
		t.Fatalf("want the two sandbox delete spans, got %d", len(spans))
	}
	byName := make(map[string]sdktrace.ReadOnlySpan, len(spans))
	for _, span := range spans {
		byName[span.Name()] = span
	}

	for _, name := range []string{"DELETE /cube/sandbox", "DELETE /cube/sandbox/:sandbox_id"} {
		span, ok := byName[name]
		if !ok {
			names := make([]string, 0, len(spans))
			for _, span := range spans {
				names = append(names, span.Name())
			}
			t.Fatalf("missing span %q, got %v", name, names)
		}
		if span.SpanKind() != trace.SpanKindServer {
			t.Errorf("%s: span kind = %v, want server", name, span.SpanKind())
		}
		if id := span.Parent().SpanID().String(); id != "00f067aa0ba902b7" {
			t.Errorf("%s: parent span ID = %q, want incoming traceparent span ID", name, id)
		}
		if status := attr(t, span, "http.response.status_code").AsInt64(); status != http.StatusNoContent {
			t.Errorf("%s: HTTP response status = %d, want %d", name, status, http.StatusNoContent)
		}
	}
}

func TestGinMiddlewareTracesSnapshotCreateRoute(t *testing.T) {
	exp, flush := setupTest(t)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(GinMiddleware())
	r.POST("/cube/snapshot", func(c *gin.Context) { c.Status(http.StatusOK) })
	// A sibling POST route under the same prefix must stay untraced.
	r.POST("/cube/snapshot/:snapshot_id/restore", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodPost, "/cube/snapshot", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	r.ServeHTTP(httptest.NewRecorder(), req)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/cube/snapshot/snap-1/restore", nil))
	flush()

	spans := exp.snapshot()
	if len(spans) != 1 {
		t.Fatalf("want only the snapshot create route spanned, got %d spans", len(spans))
	}
	span := spans[0]
	if span.Name() != "POST /cube/snapshot" {
		t.Errorf("span name = %q, want POST /cube/snapshot", span.Name())
	}
	if span.SpanKind() != trace.SpanKindServer {
		t.Errorf("span kind = %v, want server", span.SpanKind())
	}
	if got := span.Parent().TraceID().String(); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("parent trace id = %s, want the incoming traceparent trace id", got)
	}
}

func TestGinMiddlewareTracesRollbackRoutes(t *testing.T) {
	exp, flush := setupTest(t)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(GinMiddleware())
	r.POST("/cube/sandbox/:sandbox_id/rollback", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.POST("/cube/sandbox/rollback", func(c *gin.Context) { c.Status(http.StatusOK) })
	// A sibling POST route under the same prefix must stay untraced.
	r.POST("/cube/sandbox/:sandbox_id/logs", func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, path := range []string{"/cube/sandbox/sb-1/rollback", "/cube/sandbox/rollback"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/cube/sandbox/sb-1/logs", nil))
	flush()

	spans := exp.snapshot()
	if len(spans) != 2 {
		t.Fatalf("want both rollback routes spanned, got %d spans", len(spans))
	}
	names := map[string]bool{}
	for _, span := range spans {
		names[span.Name()] = true
		if span.SpanKind() != trace.SpanKindServer {
			t.Errorf("span %q kind = %v, want server", span.Name(), span.SpanKind())
		}
		if got := span.Parent().TraceID().String(); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
			t.Errorf("span %q parent trace id = %s, want the incoming traceparent trace id", span.Name(), got)
		}
	}
	for _, want := range []string{"POST /cube/sandbox/:sandbox_id/rollback", "POST /cube/sandbox/rollback"} {
		if !names[want] {
			t.Errorf("missing rollback span %q, got %v", want, names)
		}
	}
}

func TestInjectGRPCWritesTraceparentForDownstream(t *testing.T) {
	exp, flush := setupTest(t)

	ctx, parent := Start(context.Background(), SpanCreate)
	parent.End()

	out := InjectGRPC(ctx)
	md, ok := metadata.FromOutgoingContext(out)
	if !ok {
		t.Fatal("InjectGRPC produced no outgoing metadata")
	}
	if len(md.Get("traceparent")) == 0 {
		t.Fatal("InjectGRPC wrote no traceparent")
	}

	childCtx := ExtractGRPC(metadata.NewIncomingContext(context.Background(), md))
	_, child := Start(childCtx, SpanRegisterRef)
	child.End()

	flush()
	spans := exp.snapshot()
	if len(spans) != 2 {
		t.Fatalf("want 2 spans, got %d", len(spans))
	}
	for _, span := range spans {
		if span.Name() != SpanRegisterRef {
			continue
		}
		if span.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("child parent span id = %s, want %s", span.Parent().SpanID(), parent.SpanContext().SpanID())
		}
		if span.SpanContext().TraceID() != parent.SpanContext().TraceID() {
			t.Error("child did not continue the parent trace")
		}
		return
	}
	t.Fatal("child span was not exported")
}

func TestStartIfTracedSuppressesSpanWithoutParent(t *testing.T) {
	exp, flush := setupTest(t)

	_, span := StartIfTraced(context.Background(), SpanTemplateDB)
	span.SetAttributes(attribute.String(AttrTable, "t_cube_snapshot"))
	if span.IsRecording() {
		t.Error("no parent span context: span must not record")
	}
	span.End()
	flush()

	if spans := exp.snapshot(); len(spans) != 0 {
		t.Fatalf("want no spans outside a trace, got %d", len(spans))
	}
}

func TestStartIfTracedKeepsSpanUnderParent(t *testing.T) {
	exp, flush := setupTest(t)

	ctx, parent := Start(context.Background(), SpanCreate)
	_, child := StartIfTraced(ctx, SpanTemplateDB)
	child.End()
	parent.End()
	flush()

	for _, span := range exp.snapshot() {
		if span.Name() != SpanTemplateDB {
			continue
		}
		if span.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("child parent span id = %s, want %s", span.Parent().SpanID(), parent.SpanContext().SpanID())
		}
		return
	}
	t.Fatal("child span was not exported")
}

func TestDetachTraceKeepsParentButNotCancellation(t *testing.T) {
	exp, flush := setupTest(t)

	parentCtx, parent := Start(context.Background(), SpanCreate)
	parent.End()
	requestCtx, cancel := context.WithCancel(parentCtx)
	cancel()

	base, baseCancel := context.WithTimeout(context.Background(), time.Minute)
	defer baseCancel()

	ctx := DetachTrace(base, requestCtx)
	if err := ctx.Err(); err != nil {
		t.Fatalf("detached ctx inherited the request cancellation: %v", err)
	}
	if _, ok := ctx.Deadline(); !ok {
		t.Error("detached ctx dropped the base deadline")
	}
	_, child := StartIfTraced(ctx, SpanTemplateDB)
	child.End()
	flush()

	for _, span := range exp.snapshot() {
		if span.Name() != SpanTemplateDB {
			continue
		}
		if span.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("detached child parent span id = %s, want the request span %s",
				span.Parent().SpanID(), parent.SpanContext().SpanID())
		}
		if span.SpanContext().TraceID() != parent.SpanContext().TraceID() {
			t.Error("detached child did not continue the request trace")
		}
		return
	}
	t.Fatal("detached child span was not exported")
}

func TestStageAndRecordRetCodeHelpers(t *testing.T) {
	exp, flush := setupTest(t)

	_, finishUntraced := StageIfTraced(context.Background(), SpanTemplateDB)
	finishUntraced(nil)

	ctx, finishRoot := Stage(context.Background(), SpanCreate, Str(AttrRequestID, "req-1"))
	SetAttrs(ctx, Str(AttrSandboxID, "sb-1"))
	RecordRetCode(ctx, 500)
	_, finishChild := StageIfTraced(ctx, SpanTemplateDB)
	finishChild(errors.New("db failure"))
	_, codeChild := StartSpanIfTraced(ctx, SpanCreateCubelet)
	codeChild.EndCode(SuccessCode)
	finishRoot(nil)
	flush()

	spans := exp.snapshot()
	if len(spans) != 3 {
		t.Fatalf("want 3 spans, got %d", len(spans))
	}
	byName := make(map[string]sdktrace.ReadOnlySpan, len(spans))
	for _, s := range spans {
		byName[s.Name()] = s
	}
	if byName[SpanCreate].Status().Code != codes.Error || byName[SpanCreate].Status().Description != "" {
		t.Errorf("root status = (%v, %q), want (Error, \"\")", byName[SpanCreate].Status().Code, byName[SpanCreate].Status().Description)
	}
	if got := attr(t, byName[SpanCreate], AttrRetCode).AsInt64(); got != 500 {
		t.Errorf("root ret_code = %d, want 500", got)
	}
	if byName[SpanTemplateDB].Status().Code != codes.Error {
		t.Errorf("db child status = %v, want Error", byName[SpanTemplateDB].Status().Code)
	}
	if byName[SpanCreateCubelet].Status().Code != codes.Unset {
		t.Errorf("cubelet child status = %v, want Unset", byName[SpanCreateCubelet].Status().Code)
	}
}

func TestIdleCandidateMiddleware(t *testing.T) {
	exp, flush := setupTest(t)
	r := gin.New()
	const path = "/internal/v1/idle/candidates"
	r.POST(path, IdleCandidateMiddleware, func(c *gin.Context) {
		switch c.Query("case") {
		case "panic":
			panic("test panic")
		case "deferred":
			MarkIdleDeferred(c.Request.Context())
		case "unexpected":
			c.Status(http.StatusBadGateway)
			return
		}
		c.Status(http.StatusServiceUnavailable)
	})
	for _, kind := range []string{"deferred", "failed", "unexpected", "panic"} {
		req := httptest.NewRequest(http.MethodPost, path+"?case="+kind, nil)
		req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		func() {
			if kind == "panic" {
				defer func() {
					if recover() != "test panic" {
						t.Error("panic did not propagate")
					}
				}()
			}
			r.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	flush()
	spans := exp.snapshot()
	if len(spans) != 4 {
		t.Fatalf("got %d spans", len(spans))
	}
	for i, s := range spans {
		want := codes.Error
		if i == 0 {
			want = codes.Unset
		}
		if s.Name() != "POST "+path || s.Parent().SpanID().String() != "00f067aa0ba902b7" || s.Status().Code != want {
			t.Errorf("span %d: %v", i, s)
		}
		if i < 2 && attr(t, s, "http.response.status_code").AsInt64() != 503 {
			t.Errorf("missing 503 for span %d", i)
		}
	}
}
