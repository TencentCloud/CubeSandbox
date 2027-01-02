// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

// sandboxHost is the node a sandbox runs on; ID survives a node IP change.
type sandboxHost struct {
	ID string
	IP string
}

// routeResolveSource reports where a route came from.
type routeResolveSource uint8

const (
	routeSourceNone routeResolveSource = iota
	routeSourceLocalCache
	routeSourceRedis
	routeSourceStaleFallback
)

// routeResolution is the single resolver's output.
type routeResolution struct {
	Host   sandboxHost
	Proxy  *basetypes.SandboxProxyMap
	OK     bool
	Source routeResolveSource
}

// resolveSandboxRoute is the single resolution ladder. bypassCache skips the
// process cache for lifecycle decisions. One resolve metric per call.
func resolveSandboxRoute(ctx context.Context, sandboxID string, bypassCache bool,
	getProxy func(context.Context, string) (*basetypes.SandboxProxyMap, bool)) routeResolution {
	mode := "cached"
	if bypassCache {
		mode = "authoritative"
	}
	record := func(outcome string) { localcache.RecordRouteResolve(mode, outcome) }

	cached, snapshot := localcache.LoadSandboxCacheSnapshot(sandboxID)
	if !bypassCache && localcache.IsFreshSandboxCache(cached) && cached.HostIP != "" {
		if cached.IsDegraded() && !localcache.NodeConfirmedGone(cached.HostID, cached.HostIP) {
			record("degraded_hit")
			return routeResolution{
				Host: sandboxHost{ID: cached.HostID, IP: cached.HostIP}, OK: true, Source: routeSourceLocalCache,
			}
		}
		if localcache.IsCachedNodeRoutable(cached.HostID, cached.HostIP) {
			record("cache_hit")
			return routeResolution{
				Host: sandboxHost{ID: cached.HostID, IP: cached.HostIP}, OK: true, Source: routeSourceLocalCache,
			}
		}
		// Unroutable, or degraded on a node since removed: fall through to Redis.
	}

	stale := cached
	if stale != nil && stale.HostIP == "" {
		stale = nil
	}
	pm, state := localcache.ReadProxyRouteWith(ctx, sandboxID, stale != nil, getProxy)
	// A cached read never serves a host on a node Master has confirmed gone:
	// after a cross-node resume the cache can still name the node the sandbox
	// left, and that node may be removed later. The entry itself is kept for
	// short-ID resolution until the next route write replaces it. An
	// authoritative read reports the route as stored.
	skipGone := !bypassCache
	if skipGone && stale != nil && localcache.NodeConfirmedGone(stale.HostID, stale.HostIP) {
		stale = nil
	}
	switch state {
	case localcache.RouteReadFound:
		if skipGone && localcache.NodeConfirmedGone(pm.HostID, pm.HostIP) {
			// The shared route can name a removed node too. It is the newest
			// answer, so do not cache it or serve an older cached host in its
			// place: report a miss, and Info can still try the pause binding.
			record("redis_node_gone")
			return routeResolution{Source: routeSourceNone}
		}
		host := cacheProxyHost(sandboxID, snapshot, pm)
		record("redis_hit")
		return routeResolution{Host: host, Proxy: pm, OK: true, Source: routeSourceRedis}
	case localcache.RouteReadGone:
		if !localcache.TombstoneSandboxCacheIfUnchanged(sandboxID, snapshot) {
			// A lost CAS means a concurrent route write won; serve it.
			if v := localcache.GetFreshSandboxCache(sandboxID); v != nil && v.HostIP != "" {
				record("cache_hit")
				return routeResolution{
					Host: sandboxHost{ID: v.HostID, IP: v.HostIP}, OK: true, Source: routeSourceLocalCache,
				}
			}
		}
		record("redis_gone")
		return routeResolution{Source: routeSourceNone}
	}
	if stale == nil {
		record("miss")
		return routeResolution{Source: routeSourceNone}
	}
	// An inconclusive read serves the stale host without refreshing its TTL.
	record("stale_fallback")
	return routeResolution{
		Host: sandboxHost{ID: stale.HostID, IP: stale.HostIP}, OK: true, Source: routeSourceStaleFallback,
	}
}

// sandboxRouteWith resolves a sandbox's node through the shared ladder.
func sandboxRouteWith(ctx context.Context, sandboxID string,
	getProxy func(context.Context, string) (*basetypes.SandboxProxyMap, bool)) (sandboxHost, *basetypes.SandboxProxyMap, bool) {
	res := resolveSandboxRoute(ctx, sandboxID, false, getProxy)
	return res.Host, res.Proxy, res.OK
}

// sandboxRouteAuthoritative reads the shared proxy map regardless of cache
// freshness; lifecycle decisions use it.
func sandboxRouteAuthoritative(ctx context.Context, sandboxID string) routeResolution {
	return resolveSandboxRoute(ctx, sandboxID, true, getSandboxProxyMapFn)
}

// cacheProxyHost caches a proxy host unless a newer route replaced the snapshot.
func cacheProxyHost(sandboxID string, snapshot localcache.SandboxCacheSnapshot,
	pm *basetypes.SandboxProxyMap) sandboxHost {
	cacheResolvedHost(sandboxID, snapshot, pm.HostID, pm.HostIP)
	return sandboxHost{ID: pm.HostID, IP: pm.HostIP}
}

// cacheResolvedHost caches a host; an unroutable target gets a degraded TTL.
func cacheResolvedHost(sandboxID string, snapshot localcache.SandboxCacheSnapshot, hostID, hostIP string) {
	localcache.SetSandboxCacheIfUnchanged(sandboxID, snapshot, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: hostID, HostIP: hostIP,
	}, !localcache.IsCachedNodeRoutable(hostID, hostIP))
}

// expireResolvedRouteOnFailure drops a fresh cached route after an RPC failure.
func expireResolvedRouteOnFailure(sandboxID, hostIP string) {
	cached := localcache.GetFreshSandboxCache(sandboxID)
	if cached == nil || strings.TrimSpace(cached.HostIP) != strings.TrimSpace(hostIP) {
		return
	}
	localcache.ExpireSandboxCache(sandboxID)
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

// sandboxRoute is SandboxHost with the proxy map returned for callers that
// need its metadata.
func sandboxRoute(ctx context.Context, sandboxID string) (sandboxHost, *basetypes.SandboxProxyMap, bool) {
	return sandboxRouteWith(ctx, sandboxID, getSandboxProxyMapFn)
}
