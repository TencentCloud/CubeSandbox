// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubeproxy

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var purgeFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
	Name: "cube_route_owner_purge_failures_total",
	Help: "CubeProxy cache purges that failed after a sandbox route lost its dial fields or was deleted.",
})

// PurgeRouteCache drops sandboxID's CubeProxy cache entries like
// InvalidateBackendCache, for a route whose addresses Cubelet may hand to
// another sandbox (pause, destroy, displacement). It is best effort: CubeProxy
// re-reads every cached route at most timeout_max seconds after caching it,
// so a failure only delays the change on the replicas that missed it, during
// which they may still send the sandbox's traffic to the new owner of its old
// address. A failure is counted for alerting and returned for logging.
func PurgeRouteCache(ctx context.Context, sandboxID, nodeIP string) error {
	err := InvalidateBackendCache(ctx, sandboxID, nodeIP)
	if err != nil {
		purgeFailuresTotal.Inc()
	}
	return err
}
