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
	rejected := errors.New("report rejected")
	for i, tc := range []struct {
		status int
		err    error
		want   codes.Code
	}{
		{http.StatusOK, nil, codes.Unset},
		{http.StatusConflict, rejected, codes.Unset},
		{http.StatusNotFound, rejected, codes.Unset},
		{http.StatusServiceUnavailable, rejected, codes.Unset},
		{http.StatusServiceUnavailable, statusclient.ErrIdleResponseRead, codes.Error},
		{http.StatusBadGateway, rejected, codes.Error},
		{0, context.DeadlineExceeded, codes.Error},
	} {
		status, want := tc.status, tc.want
		m := &fakeIdleMaster{repRes: statusclient.IdleReportResult{StatusCode: status}, repErr: tc.err}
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
		if attrs["cube.sandbox_id"] != "s1" || attrs["cube.idle.timeout_seconds"] != int64(60) || attrs["cube.idle.elapsed_seconds"] != int64(63) || attrs["cube.node_id"] != "n1" {
			t.Errorf("unexpected attributes: %v", attrs)
		}
		if got, ok := attrs["http.response.status_code"]; ok != (status != 0) || (ok && got != int64(status)) {
			t.Errorf("HTTP status = %v, want %d", got, status)
		}
	}
}
