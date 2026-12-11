// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package build

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func metricValue(m prometheus.Metric) float64 {
	var pb dto.Metric
	_ = m.Write(&pb)
	if pb.Counter != nil {
		return pb.Counter.GetValue()
	}
	if pb.Gauge != nil {
		return pb.Gauge.GetValue()
	}
	return 0
}

func TestExecutorMetrics(t *testing.T) {
	okBefore := metricValue(buildTotal.WithLabelValues("success"))
	failBefore := metricValue(buildTotal.WithLabelValues("failure"))
	limitBefore := metricValue(buildTotal.WithLabelValues("rejected_limit"))

	block := make(chan struct{})
	started := make(chan struct{})
	exec := NewExecutor(1)
	exec.SetLookupFunc(func(context.Context, string, *types.CreateTemplateFromImageReq) error { return nil })
	exec.SetBuildFunc(func(_ context.Context, jobID string, _ *types.CreateTemplateFromImageReq, _, _ string, _ []byte) error {
		if jobID == "job-ok" {
			close(started)
			<-block
			return nil
		}
		return errors.New("boom")
	})

	if err := exec.Submit("job-ok", &types.CreateTemplateFromImageReq{}, "", "", nil); err != nil {
		t.Fatalf("submit job-ok: %v", err)
	}
	<-started
	if got := metricValue(buildsInflight); got < 1 {
		t.Fatalf("buildsInflight=%v, want >= 1", got)
	}
	if err := exec.Submit("job-limit", &types.CreateTemplateFromImageReq{}, "", "", nil); !errors.Is(err, ErrBuildConcurrencyLimit) {
		t.Fatalf("expected ErrBuildConcurrencyLimit, got %v", err)
	}
	close(block)
	exec.Shutdown()

	exec2 := NewExecutor(1)
	exec2.SetLookupFunc(func(context.Context, string, *types.CreateTemplateFromImageReq) error { return nil })
	exec2.SetBuildFunc(func(context.Context, string, *types.CreateTemplateFromImageReq, string, string, []byte) error {
		return errors.New("boom")
	})
	if err := exec2.Submit("job-fail", &types.CreateTemplateFromImageReq{}, "", "", nil); err != nil {
		t.Fatalf("submit job-fail: %v", err)
	}
	exec2.Shutdown()

	if got := metricValue(buildTotal.WithLabelValues("success")) - okBefore; got != 1 {
		t.Fatalf("success delta=%v, want 1", got)
	}
	if got := metricValue(buildTotal.WithLabelValues("failure")) - failBefore; got != 1 {
		t.Fatalf("failure delta=%v, want 1", got)
	}
	if got := metricValue(buildTotal.WithLabelValues("rejected_limit")) - limitBefore; got != 1 {
		t.Fatalf("rejected_limit delta=%v, want 1", got)
	}
	if got := metricValue(buildsInflight); got != 0 {
		t.Fatalf("buildsInflight=%v, want 0", got)
	}
}
