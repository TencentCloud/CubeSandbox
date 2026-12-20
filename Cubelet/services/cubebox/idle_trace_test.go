// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
)

func TestIdleReportTrace(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(prev)
	defer provider.Shutdown(context.Background())
	ctx, parent := provider.Tracer("test").Start(context.Background(), "create")
	defer parent.End()
	for i, status := range []int{http.StatusOK, http.StatusConflict, http.StatusNotFound, http.StatusServiceUnavailable} {
		m := &fakeIdleMaster{repRes: statusclient.IdleReportResult{StatusCode: status}}
		want := codes.Unset
		if status != http.StatusOK {
			m.repErr = errors.New("report rejected")
		}
		if status == http.StatusServiceUnavailable {
			want = codes.Error
		}
		r := &idleObserver{master: m}
		res, err := r.reportIdle(ctx, statusclient.IdleCandidate{SandboxID: "s1", NodeID: "n1"}, 60, uint64(63*time.Second))
		if err != m.repErr || res.StatusCode != status {
			t.Fatalf("changed report result: %v %v", res, err)
		}
		ended := rec.Ended()
		if len(ended) != i+1 {
			t.Fatalf("got %d ended spans", len(ended))
		}
		s := ended[i]
		if s.Name() != "cubelet.idle.report" || s.SpanKind() != trace.SpanKindClient || s.Parent().IsValid() || s.SpanContext().TraceID() == parent.SpanContext().TraceID() || s.Status().Code != want {
			t.Errorf("unexpected report span for %d: %v", status, s)
		}
		attrs := map[string]any{}
		for _, a := range s.Attributes() {
			attrs[string(a.Key)] = a.Value.AsInterface()
		}
		if attrs["cube.sandbox_id"] != "s1" || attrs["cube.idle.timeout_seconds"] != int64(60) || attrs["cube.idle.elapsed_seconds"] != int64(63) || attrs["http.response.status_code"] != int64(status) {
			t.Errorf("unexpected attributes: %v", attrs)
		}
	}
}
