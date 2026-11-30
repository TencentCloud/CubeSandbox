// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

var (
	claimSandboxProxyMapFn        = localcache.ClaimSandboxProxyMap
	stripSandboxProxyDialFieldsFn = localcache.StripSandboxProxyDialFields
	purgeProxyBackendCacheFn      = cubeproxy.InvalidateBackendCache

	routePurgeFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cube_route_owner_purge_failures_total",
		Help: "CubeProxy cache purges that failed after a sandbox route lost its dial fields.",
	})
)

// publishSandboxProxyMap writes proxy as the only route to its data-plane
// addresses and purges the CubeProxy caches of any sandbox it displaced.
// A CubeProxy replica that kept such a cache entry would otherwise route the
// displaced sandbox's traffic to proxy's sandbox until the entry expired.
func publishSandboxProxyMap(ctx context.Context, proxy *proxytypes.SandboxProxyMap) error {
	evictions, err := claimSandboxProxyMapFn(ctx, proxy)
	purgeEvictedRoutes(ctx, evictions)
	return err
}

// releasePausedSandboxRoute removes the dial fields of a sandbox whose pause
// has completed. Cubelet released its host ports and sandbox IP during the
// pause and may hand them to another sandbox; until Resume writes fresh ones,
// CubeProxy must answer 404 instead of dialing those addresses. Failures are
// logged only: the claim check on the next sandbox to receive an address
// still evicts this route.
func releasePausedSandboxRoute(ctx context.Context, sandboxID, nodeIP string) {
	stripped, err := stripSandboxProxyDialFieldsFn(ctx, sandboxID, nodeIP)
	if err != nil {
		log.G(ctx).Warnf("pause: release route of sandbox %s on %s: %v", sandboxID, nodeIP, err)
		return
	}
	if !stripped {
		return
	}
	if err := purgeProxyBackendCacheFn(ctx, sandboxID, nodeIP); err != nil {
		routePurgeFailuresTotal.Inc()
		log.G(ctx).Errorf("pause: purge CubeProxy cache of sandbox %s: %v", sandboxID, err)
		// A cache hit renews the entry's TTL, so a missed purge stays open
		// until the proxy restarts. Retry in the background; the next Resume
		// rewrites the route and purges again, superseding this entry.
		routePurgeRetry.enqueue(sandboxID, nodeIP)
	}
}

// purgeEvictedRoutes drops CubeProxy route caches of displaced sandboxes. A
// failure does not fail the caller's write; it is logged and counted.
func purgeEvictedRoutes(ctx context.Context, evictions []localcache.RouteEviction) {
	seen := make(map[string]struct{}, len(evictions))
	for _, ev := range evictions {
		if _, dup := seen[ev.SandboxID]; dup {
			continue
		}
		seen[ev.SandboxID] = struct{}{}
		if err := purgeProxyBackendCacheFn(ctx, ev.SandboxID, ev.NodeIP); err != nil {
			routePurgeFailuresTotal.Inc()
			log.G(ctx).Errorf("route owner: purge CubeProxy cache of displaced sandbox %s (now %s %s owned by %s): %v",
				ev.SandboxID, ev.Kind, ev.Address, ev.Claimant, err)
			routePurgeRetry.enqueue(ev.SandboxID, ev.NodeIP)
		}
	}
}
