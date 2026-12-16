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

type nodeStatusSnapshot struct {
	healthy   int
	isolated  int
	unhealthy int
	ok        bool
}

var (
	nodeMu       sync.RWMutex
	nodeSnapshot nodeStatusSnapshot
	registerOnce sync.Once
)

func ensureRegistered() {
	registerOnce.Do(func() {
		prometheus.MustRegister(nodeStatusCollector{})
	})
}

func refreshNodeStatus(parent context.Context, fn NodeStatusProvider) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	healthy, isolated, unhealthy, ok := fn(ctx)
	nodeMu.Lock()
	if !ok {
		nodeSnapshot = nodeStatusSnapshot{}
	} else {
		nodeSnapshot = nodeStatusSnapshot{
			healthy:   healthy,
			isolated:  isolated,
			unhealthy: unhealthy,
			ok:        true,
		}
	}
	nodeMu.Unlock()
}

// StartNodeStatusPoller periodically refreshes managed node counts in the
// background so Prometheus scrapes never trigger full DB/Redis scans inline.
func StartNodeStatusPoller(ctx context.Context, interval time.Duration, fn NodeStatusProvider) {
	ensureRegistered()
	if fn == nil {
		return
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		refreshNodeStatus(ctx, fn)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refreshNodeStatus(ctx, fn)
			}
		}
	}()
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
	snap := nodeSnapshot
	nodeMu.RUnlock()
	if !snap.ok {
		return
	}
	ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(snap.healthy), "healthy")
	ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(snap.isolated), "isolated")
	ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(snap.unhealthy), "unhealthy")
}
