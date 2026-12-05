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
		Help: "Sandbox route events, by direction (publish/consume/resync), op and result.",
	}, []string{"direction", "op", "result"})
)

// RecordRouteResolve counts a route resolution.
func RecordRouteResolve(mode, outcome string) {
	routeResolveTotal.WithLabelValues(mode, outcome).Inc()
}

// recordRouteEventPublish counts a publication attempt and its result.
func recordRouteEventPublish(op, result string) {
	routeEventsTotal.WithLabelValues("publish", opLabel(op), result).Inc()
}

// recordRouteEventConsume counts a consumed hint.
func recordRouteEventConsume(op, action string) {
	routeEventsTotal.WithLabelValues("consume", opLabel(op), action).Inc()
}

// recordRouteResync counts a cursor resync by reason.
func recordRouteResync(reason string) {
	routeEventsTotal.WithLabelValues("resync", "cursor", reason).Inc()
}
