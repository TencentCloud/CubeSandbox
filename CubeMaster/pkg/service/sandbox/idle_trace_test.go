// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"net/http"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"go.opentelemetry.io/otel/codes"
)

func TestIdleEvaluationTrace(t *testing.T) {
	for _, tc := range []struct {
		outcome, action, reason, child string
		code                           int
		status                         codes.Code
	}{
		{"policy_changed", "", "", "", http.StatusConflict, codes.Unset},
		{"binding_missing", "", "", "", http.StatusNotFound, codes.Unset},
		{"deferred", "", "lock_unavailable", "", http.StatusServiceUnavailable, codes.Unset},
		{"deferred", "", "policy_read", "", http.StatusServiceUnavailable, codes.Error},
		{"deferred", "", "lock_error", "", http.StatusServiceUnavailable, codes.Error},
		{"failed", "kill", "", telemetry.SpanIdleKill, http.StatusServiceUnavailable, codes.Error},
		{"completed", "pause", "", telemetry.SpanIdlePause, http.StatusOK, codes.Unset},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			rec, flush := installQueueSpanRecorder(t)
			ctx, root := telemetry.Start(context.Background(), "test.root")
			ctx, e := startIdleEvaluation(ctx, IdleCandidate{SandboxID: "sb1", NodeID: "node1"})
			if tc.reason != "" {
				e.deferred(tc.reason)
			}
			if tc.action != "" {
				_, finish := e.action(ctx, tc.action, &tc.code)
				finish()
			}
			e.finish(ctx, &tc.code)
			root.End()
			flush()
			spans := rec.snapshot()
			eval := spansNamed(spans, telemetry.SpanIdleEvaluate)
			if len(eval) != 1 || eval[0].Parent().SpanID() != root.SpanContext().SpanID() || eval[0].Status().Code != tc.status {
				t.Fatalf("unexpected evaluation: %v", eval)
			}
			for key, want := range map[string]string{
				telemetry.AttrSandboxID:  "sb1",
				telemetry.AttrNodeID:     "node1",
				telemetry.AttrAction:     tc.action,
				"cube.idle.outcome":      tc.outcome,
				"cube.idle.defer_reason": tc.reason,
			} {
				if got, ok := attrString(eval[0], key); got != want || ok != (want != "") {
					t.Errorf("%s=%q (present=%v), want %q", key, got, ok, want)
				}
			}
			if tc.child == "" {
				if len(spans) != 2 {
					t.Errorf("unexpected action spans: %v", spans)
				}
				return
			}
			children := spansNamed(spans, tc.child)
			if len(children) != 1 || children[0].Parent().SpanID() != eval[0].SpanContext().SpanID() || children[0].Status().Code != tc.status {
				t.Fatalf("unexpected action: %v", children)
			}
			if id, _ := attrString(children[0], telemetry.AttrSandboxID); id != "sb1" {
				t.Errorf("unexpected sandbox ID: %s", id)
			}
		})
	}
}
