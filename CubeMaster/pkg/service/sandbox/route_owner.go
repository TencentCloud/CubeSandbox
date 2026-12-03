// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

var (
	claimSandboxProxyMapFn        = localcache.ClaimSandboxProxyMap
	stripSandboxProxyDialFieldsFn = localcache.StripSandboxProxyDialFields
	// purgeProxyBackendCacheFn is best effort and counts a failure, so
	// callers only log the returned error.
	purgeProxyBackendCacheFn = cubeproxy.PurgeRouteCache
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

// releasePausedSandboxRoute removes the dial fields of a sandbox that Cubelet
// has paused. Cubelet released its host ports and sandbox IP during the pause
// and may hand them to another sandbox; until Resume writes fresh ones,
// CubeProxy must answer 502 "The sandbox was not found" instead of dialing
// those addresses. It runs as soon as Cubelet reports success, before the
// pause metadata is recorded. A timed-out pause RPC does not call it: the
// sandbox may still be running. Failures are logged only: the claim check on
// the next sandbox to receive an address still evicts this route.
func releasePausedSandboxRoute(ctx context.Context, sandboxID, nodeID, nodeIP string) {
	stripped, err := stripSandboxProxyDialFieldsFn(ctx, sandboxID, nodeID, nodeIP)
	if err != nil {
		log.G(ctx).Warnf("pause: release route of sandbox %s on %s: %v", sandboxID, nodeIP, err)
		return
	}
	if !stripped {
		return
	}
	if err := purgeProxyBackendCacheFn(ctx, sandboxID, nodeIP); err != nil {
		log.G(ctx).Errorf("pause: purge CubeProxy cache of sandbox %s: %v", sandboxID, err)
	}
}

// purgeDeletedSandboxRoute drops the CubeProxy caches of a sandbox whose route
// was just deleted. Destroy released its host ports and sandbox IP, so until
// the entry expires a replica would send the destroyed sandbox's traffic to
// whichever sandbox gets those addresses next; the new owner's claim cannot
// evict it, because the route and its owner indexes are already gone. The
// destroy itself has succeeded, so a failure is only logged.
func purgeDeletedSandboxRoute(ctx context.Context, sandboxID, nodeIP string) {
	if err := purgeProxyBackendCacheFn(ctx, sandboxID, nodeIP); err != nil {
		log.G(ctx).Errorf("destroy: purge CubeProxy cache of sandbox %s: %v", sandboxID, err)
	}
}

// purgeEvictedRoutes drops CubeProxy route caches of displaced sandboxes. A
// failure does not fail the caller's write; it is logged.
func purgeEvictedRoutes(ctx context.Context, evictions []localcache.RouteEviction) {
	seen := make(map[string]struct{}, len(evictions))
	for _, ev := range evictions {
		if _, dup := seen[ev.SandboxID]; dup {
			continue
		}
		seen[ev.SandboxID] = struct{}{}
		if err := purgeProxyBackendCacheFn(ctx, ev.SandboxID, ev.NodeIP); err != nil {
			log.G(ctx).Errorf("route owner: purge CubeProxy cache of displaced sandbox %s (now %s %s owned by %s): %v",
				ev.SandboxID, ev.Kind, ev.Address, ev.Claimant, err)
		}
	}
}
