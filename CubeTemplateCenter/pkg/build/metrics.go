// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package build

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	buildsInflight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "cube_tc_builds_inflight",
		Help: "Current number of template builds executing in CubeTemplateCenter.",
	})

	buildTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cube_tc_build_total",
		Help: "Total template build submissions and completions by result.",
	}, []string{"result"})

	buildDurationSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "cube_tc_build_duration_seconds",
		Help:    "Template build execution duration in seconds.",
		Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1200, 1800},
	})
)
