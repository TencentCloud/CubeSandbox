// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

// sandboxHost is the node a sandbox runs on; ID survives a node IP change.
type sandboxHost struct {
	ID string
	IP string
}

// sandboxRouteWith resolves a sandbox's node: fresh cache, then proxy, then a
// stale value when reads are inconclusive.
func sandboxRouteWith(ctx context.Context, sandboxID string,
	getProxy func(context.Context, string) (*basetypes.SandboxProxyMap, bool)) (sandboxHost, *basetypes.SandboxProxyMap, bool) {
	if v := localcache.GetFreshSandboxCache(sandboxID); v != nil && v.HostIP != "" {
		return sandboxHost{ID: v.HostID, IP: v.HostIP}, nil, true
	}
	stale, snapshot := localcache.LoadSandboxCacheSnapshot(sandboxID)
	if stale != nil && stale.HostIP == "" {
		stale = nil
	}
	var pm *basetypes.SandboxProxyMap
	var ok, gone bool
	if gatedRouteRead(ctx, func() { pm, ok = getProxy(ctx, sandboxID) }) {
		if ok && pm != nil && pm.HostIP != "" {
			return cacheProxyHost(sandboxID, snapshot, pm), pm, true
		}
		// A miss is conclusive only when both keys are absent.
		if stale != nil && routeReadHealthyFn() &&
			routeReadBoundedFn(ctx, func() { gone = proxyRouteGoneFn(ctx, sandboxID) }) && gone {
			if !localcache.TombstoneSandboxCacheIfUnchanged(sandboxID, snapshot) {
				// A lost CAS means a concurrent route write won; serve it.
				if v := localcache.GetFreshSandboxCache(sandboxID); v != nil && v.HostIP != "" {
					return sandboxHost{ID: v.HostID, IP: v.HostIP}, nil, true
				}
			}
			return sandboxHost{}, nil, false
		}
	}
	if stale == nil {
		return sandboxHost{}, nil, false
	}
	// An inconclusive read serves the stale host without refreshing its TTL.
	return sandboxHost{ID: stale.HostID, IP: stale.HostIP}, nil, true
}

// gatedRouteRead runs read only when the breaker allows and it returns in time.
func gatedRouteRead(ctx context.Context, read func()) bool {
	return routeReadAllowedFn() && routeReadBoundedFn(ctx, read)
}

// cacheProxyHost caches a proxy host unless a newer route replaced the snapshot.
func cacheProxyHost(sandboxID string, snapshot localcache.SandboxCacheSnapshot,
	pm *basetypes.SandboxProxyMap) sandboxHost {
	localcache.SetSandboxCacheIfUnchanged(sandboxID, snapshot, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: pm.HostID, HostIP: pm.HostIP,
	})
	return sandboxHost{ID: pm.HostID, IP: pm.HostIP}
}

// SandboxHost is the shared entry point for callers that also need the node ID.
func SandboxHost(ctx context.Context, sandboxID string) (string, string, bool) {
	host, _, ok := sandboxRouteWith(ctx, sandboxID, getSandboxProxyMapFn)
	return host.ID, host.IP, ok
}

// SandboxHostIP is the shared entry point for callers that only need the host.
func SandboxHostIP(ctx context.Context, sandboxID string) (string, bool) {
	_, ip, ok := SandboxHost(ctx, sandboxID)
	return ip, ok
}

// sandboxRoute also exposes the proxy entry when it supplied the host.
func sandboxRoute(ctx context.Context, sandboxID string) (sandboxHost, *basetypes.SandboxProxyMap, bool) {
	return sandboxRouteWith(ctx, sandboxID, getSandboxProxyMapFn)
}
