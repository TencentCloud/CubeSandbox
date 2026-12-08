// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Two low-cardinality series cover route resolution and the event pipe.
var (
	routeResolveTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cube_route_resolve_total",
		Help: "Sandbox route resolutions, by mode (cached/authoritative) and outcome.",
	}, []string{"mode", "outcome"})

	routeEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cube_route_events_total",
		Help: "Sandbox route events, by direction (publish/consume) and result.",
	}, []string{"direction", "result"})
)

// RecordRouteResolve counts a route resolution.
func RecordRouteResolve(mode, outcome string) {
	routeResolveTotal.WithLabelValues(mode, outcome).Inc()
}

// recordRouteEventPublish counts a publication attempt and its result.
func recordRouteEventPublish(result string) {
	routeEventsTotal.WithLabelValues("publish", result).Inc()
}

// recordRouteEventConsume counts a consumed hint.
func recordRouteEventConsume(result string) {
	routeEventsTotal.WithLabelValues("consume", result).Inc()
}
