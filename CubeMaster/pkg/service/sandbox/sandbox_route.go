// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"
	"time"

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
	routeSourceDegradedCache
	routeSourceRedis
	routeSourceStaleFallback
)

type routeResolveResult struct {
	HostID string
	HostIP string
	Source routeResolveSource
}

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

	if !bypassCache {
		if v := localcache.GetFreshSandboxCache(sandboxID); v != nil && v.HostIP != "" {
			if localcache.IsCachedNodeRoutable(v.HostID, v.HostIP) {
				record("cache_hit")
				return routeResolution{
					Host: sandboxHost{ID: v.HostID, IP: v.HostIP}, OK: true, Source: routeSourceLocalCache,
				}
			}
			if v.InDegradedWindow() {
				// Inside the degraded window: serve the cache without re-reading Redis.
				record("degraded_hit")
				return routeResolution{
					Host: sandboxHost{ID: v.HostID, IP: v.HostIP}, OK: true, Source: routeSourceDegradedCache,
				}
			}
			// Unroutable and outside the window: fall through to Redis.
		}
	}

	stale, snapshot := localcache.LoadSandboxCacheSnapshot(sandboxID)
	if stale != nil && stale.HostIP == "" {
		stale = nil
	}
	var pm *basetypes.SandboxProxyMap
	var ok, gone bool
	if gatedRouteRead(ctx, func() { pm, ok = getProxy(ctx, sandboxID) }) {
		if ok && pm != nil && pm.HostIP != "" {
			host := cacheProxyHost(sandboxID, snapshot, pm)
			record("redis_hit")
			return routeResolution{Host: host, Proxy: pm, OK: true, Source: routeSourceRedis}
		}
		// A miss is conclusive only when both keys are absent.
		if stale != nil && routeReadHealthyFn() &&
			routeReadBoundedFn(ctx, func() { gone = proxyRouteGoneFn(ctx, sandboxID) }) && gone {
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
func sandboxRouteAuthoritative(ctx context.Context, sandboxID string) routeResolveResult {
	res := resolveSandboxRoute(ctx, sandboxID, true, getSandboxProxyMapFn)
	return routeResolveResult{HostID: res.Host.ID, HostIP: res.Host.IP, Source: res.Source}
}

// fromLocalCache reports whether the route came from this process's cache.
func fromLocalCache(source routeResolveSource) bool {
	return source == routeSourceLocalCache || source == routeSourceDegradedCache
}

// gatedRouteRead runs read only when the breaker allows and it returns in time.
func gatedRouteRead(ctx context.Context, read func()) bool {
	return routeReadAllowedFn() && routeReadBoundedFn(ctx, read)
}

// cacheProxyHost caches a proxy host unless a newer route replaced the snapshot.
func cacheProxyHost(sandboxID string, snapshot localcache.SandboxCacheSnapshot,
	pm *basetypes.SandboxProxyMap) sandboxHost {
	cacheResolvedHost(sandboxID, snapshot, pm.HostID, pm.HostIP)
	return sandboxHost{ID: pm.HostID, IP: pm.HostIP}
}

// cacheResolvedHost caches a host and adds a degraded window when unroutable.
func cacheResolvedHost(sandboxID string, snapshot localcache.SandboxCacheSnapshot, hostID, hostIP string) {
	var degradedUntil time.Time
	if !localcache.IsCachedNodeRoutable(hostID, hostIP) {
		degradedUntil = time.Now().Add(localcache.DegradedRouteWindow())
	}
	localcache.SetSandboxCacheIfUnchangedWithDegraded(sandboxID, snapshot, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: hostID, HostIP: hostIP,
	}, degradedUntil)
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
