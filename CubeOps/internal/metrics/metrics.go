// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	HeartbeatErrorsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cube_ops_heartbeat_errors_total",
		Help: "Total node heartbeat status update errors.",
	})

	WarehouseJobsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cube_ops_warehouse_jobs_total",
		Help: "Total completed warehouse import jobs by result.",
	}, []string{"result"})
)

type NodeStatusProvider func(ctx context.Context) (healthy, isolated, unhealthy int, ok bool)

var (
	nodeMu       sync.RWMutex
	nodeProvider NodeStatusProvider
	registerOnce sync.Once
)

func SetNodeStatusProvider(fn NodeStatusProvider) {
	nodeMu.Lock()
	nodeProvider = fn
	nodeMu.Unlock()
	registerOnce.Do(func() {
		prometheus.MustRegister(nodeStatusCollector{})
	})
}

type nodeStatusCollector struct{}

var nodesDesc = prometheus.NewDesc(
	"cube_ops_nodes_total",
	"Current managed nodes by status.",
	[]string{"status"},
	nil,
)

func (nodeStatusCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- nodesDesc
}

func (nodeStatusCollector) Collect(ch chan<- prometheus.Metric) {
	nodeMu.RLock()
	fn := nodeProvider
	nodeMu.RUnlock()
	if fn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	healthy, isolated, unhealthy, ok := fn(ctx)
	if !ok {
		return
	}
	ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(healthy), "healthy")
	ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(isolated), "isolated")
	ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(unhealthy), "unhealthy")
}
