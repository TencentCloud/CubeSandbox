// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func TestMetricsEndpointExposesCubeOpsSeries(t *testing.T) {
	refreshNodeStatus(func(context.Context) (int, int, int, bool) {
		return 3, 1, 2, true
	})
	t.Cleanup(func() {
		nodeMu.Lock()
		nodeSnapshot = nodeStatusSnapshot{}
		nodeMu.Unlock()
	})

	HeartbeatErrorsTotal.Inc()
	WarehouseJobsTotal.WithLabelValues("succeeded").Inc()

	rec := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`cube_ops_nodes_total{status="healthy"} 3`,
		`cube_ops_nodes_total{status="isolated"} 1`,
		`cube_ops_nodes_total{status="unhealthy"} 2`,
		`cube_ops_heartbeat_errors_total`,
		`cube_ops_warehouse_jobs_total{result="succeeded"}`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in /metrics output", want)
		}
	}
}
