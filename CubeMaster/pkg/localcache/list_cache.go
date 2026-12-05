// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// listCache holds per-process routing hints; expiry keeps the entry, deletion drops it.
var (
	listCache = &sync.Map{}
)

type SandboxCache struct {
	SandboxID string
	HostID    string
	HostIP    string

	// expireAt bounds routing freshness only; zero means no TTL was applied.
	expireAt time.Time
	// degradedUntil suppresses Redis re-reads for a re-confirmed unroutable host.
	degradedUntil time.Time
	// selfHealUntil suppresses repeated Info read-throughs for the same host.
	selfHealUntil time.Time
}

// InDegradedWindow reports whether an unroutable host is still within its
// re-check window.
func (c *SandboxCache) InDegradedWindow() bool {
	return c != nil && !c.degradedUntil.IsZero() && time.Now().Before(c.degradedUntil)
}

// InSelfHealWindow reports whether the self-heal window is active.
func (c *SandboxCache) InSelfHealWindow() bool {
	return c != nil && !c.selfHealUntil.IsZero() && time.Now().Before(c.selfHealUntil)
}

// InSandboxSelfHealWindow reports whether the entry's self-heal window is active.
func InSandboxSelfHealWindow(sandboxID string) bool {
	return GetSandboxCache(sandboxID).InSelfHealWindow()
}

func cleanSandboxCache() {
	listCache = &sync.Map{}
}

// sandboxCacheTTL returns the configured entry TTL, or 0 when disabled.
func sandboxCacheTTL() time.Duration {
	cfg := config.GetConfig()
	if cfg == nil || cfg.Common == nil {
		return 0
	}
	return cfg.Common.SandboxCacheTTL
}

// SandboxCacheSnapshot is a version token for a cached entry.
type SandboxCacheSnapshot struct {
	entry *SandboxCache
}

// LoadSandboxCacheSnapshot returns a resolved copy plus its version token.
func LoadSandboxCacheSnapshot(sandboxID string) (*SandboxCache, SandboxCacheSnapshot) {
	val, ok := listCache.Load(sandboxID)
	if !ok {
		return nil, SandboxCacheSnapshot{}
	}
	stored, _ := val.(*SandboxCache)
	if stored == nil {
		return nil, SandboxCacheSnapshot{}
	}
	cp := *stored
	cp.HostIP = ResolveNodeIP(cp.HostID, cp.HostIP)
	return &cp, SandboxCacheSnapshot{entry: stored}
}

// GetSandboxCache returns a copy of the entry regardless of age, with HostIP
// resolved by HostID.
func GetSandboxCache(sandboxID string) *SandboxCache {
	cache, _ := LoadSandboxCacheSnapshot(sandboxID)
	return cache
}

func isSandboxCacheFresh(cache *SandboxCache) bool {
	return cache != nil && (cache.expireAt.IsZero() || !time.Now().After(cache.expireAt))
}

// IsFreshSandboxCache reports whether the entry is within its TTL.
func IsFreshSandboxCache(cache *SandboxCache) bool {
	return isSandboxCacheFresh(cache)
}

// GetFreshSandboxCache returns the entry only within its TTL.
func GetFreshSandboxCache(sandboxID string) *SandboxCache {
	cache := GetSandboxCache(sandboxID)
	if !isSandboxCacheFresh(cache) {
		return nil
	}
	return cache
}

func DeleteSandboxCache(sandboxID string) {
	listCache.Delete(sandboxID)
}

// TombstoneSandboxCache retains the ID without a routable host.
func TombstoneSandboxCache(sandboxID string) {
	SetSandboxCache(sandboxID, &SandboxCache{SandboxID: sandboxID})
}

// TombstoneSandboxCacheIfUnchanged retains the ID if the snapshot is current.
func TombstoneSandboxCacheIfUnchanged(sandboxID string, snapshot SandboxCacheSnapshot) bool {
	return SetSandboxCacheIfUnchanged(sandboxID, snapshot, &SandboxCache{SandboxID: sandboxID})
}

// TombstoneSandboxCacheIfPresent tombstones an existing entry; absent IDs stay
// absent. A concurrent fresher write wins.
func TombstoneSandboxCacheIfPresent(sandboxID string) bool {
	val, ok := listCache.Load(sandboxID)
	if !ok {
		return false
	}
	stored, _ := val.(*SandboxCache)
	if stored == nil || IsTombstone(stored) {
		return false
	}
	return listCache.CompareAndSwap(sandboxID, val,
		prepareSandboxCache(&SandboxCache{SandboxID: sandboxID}))
}

// MarkSandboxSelfHealTried sets the self-heal window on an existing routable entry.
func MarkSandboxSelfHealTried(sandboxID string, until time.Time) bool {
	val, ok := listCache.Load(sandboxID)
	if !ok {
		return false
	}
	stored, _ := val.(*SandboxCache)
	if stored == nil || IsTombstone(stored) || stored.HostIP == "" {
		return false
	}
	cp := *stored
	cp.selfHealUntil = until
	return listCache.CompareAndSwap(sandboxID, val, &cp)
}

// IsTombstone reports whether an entry counts as deleted: it exists but has no
// host attached.
func IsTombstone(cache *SandboxCache) bool {
	return cache != nil && cache.HostID == "" && cache.HostIP == ""
}

// HasSandboxRoute reports whether a sandbox still has a route. An expired
// entry is confirmed against the proxy map; an unreadable Redis fails closed.
func HasSandboxRoute(ctx context.Context, sandboxID string) bool {
	cached := GetSandboxCache(sandboxID)
	if isSandboxCacheFresh(cached) && !IsTombstone(cached) {
		return true
	}
	if cached != nil && !IsTombstone(cached) {
		if !RouteReadAllowed() {
			return true
		}
		var found, gone bool
		if !RouteReadBounded(ctx, func() {
			if pm, ok := GetSandboxProxyMap(ctx, sandboxID); ok && pm != nil &&
				(pm.HostID != "" || pm.HostIP != "") {
				found = true
				return
			}
			gone = ProxyRouteGone(ctx, sandboxID)
		}) {
			return true
		}
		if found {
			return true
		}
		if gone {
			TombstoneSandboxCacheIfPresent(sandboxID)
			return false
		}
		return true
	}
	// Absent or tombstone: query the proxy table directly.
	_, ok := GetSandboxProxyMap(ctx, sandboxID)
	return ok
}

// ExpireSandboxCache marks an entry stale without forgetting the sandbox ID.
func ExpireSandboxCache(sandboxID string) {
	for {
		val, ok := listCache.Load(sandboxID)
		if !ok {
			return
		}
		stored, _ := val.(*SandboxCache)
		if stored == nil {
			return
		}
		cp := *stored
		cp.expireAt = time.Unix(1, 0)
		cp.degradedUntil = time.Time{}
		cp.selfHealUntil = time.Time{}
		if listCache.CompareAndSwap(sandboxID, val, &cp) {
			return
		}
	}
}

// ExpireAllSandboxCache marks every routable entry stale; tombstones and hosts
// are kept as fallback.
func ExpireAllSandboxCache() {
	listCache.Range(func(key, val any) bool {
		stored, _ := val.(*SandboxCache)
		if stored == nil || IsTombstone(stored) {
			return true
		}
		cp := *stored
		cp.expireAt = time.Unix(1, 0)
		cp.degradedUntil = time.Time{}
		cp.selfHealUntil = time.Time{}
		listCache.CompareAndSwap(key, val, &cp)
		return true
	})
}

func prepareSandboxCache(cache *SandboxCache) *SandboxCache {
	cp := *cache
	if cp.HostID == "" && cp.HostIP != "" {
		if n, ok := GetNodesByIp(cp.HostIP); ok {
			cp.HostID = n.ID()
		}
	}
	cp.expireAt = time.Time{}
	cp.degradedUntil = time.Time{}
	cp.selfHealUntil = time.Time{}
	if ttl := sandboxCacheTTL(); ttl > 0 {
		cp.expireAt = time.Now().Add(ttl)
	}
	return &cp
}

// DegradedRouteWindow is the re-check window for an unroutable host.
func DegradedRouteWindow() time.Duration {
	const defaultWindow = 5 * time.Second
	if ttl := sandboxCacheTTL(); ttl > 0 && ttl < defaultWindow {
		return ttl
	}
	return defaultWindow
}

func SetSandboxCache(sandboxID string, cache *SandboxCache) {
	if cache == nil {
		return
	}
	listCache.Store(sandboxID, prepareSandboxCache(cache))
}

// SetSandboxCacheIfUnchanged writes only if the observed version is current.
// A zero snapshot requires the key to remain absent.
func SetSandboxCacheIfUnchanged(sandboxID string, snapshot SandboxCacheSnapshot, cache *SandboxCache) bool {
	return SetSandboxCacheIfUnchangedWithDegraded(sandboxID, snapshot, cache, time.Time{})
}

// SetSandboxCacheIfUnchangedWithDegraded adds a degraded re-check window.
func SetSandboxCacheIfUnchangedWithDegraded(sandboxID string, snapshot SandboxCacheSnapshot,
	cache *SandboxCache, degradedUntil time.Time) bool {
	if cache == nil {
		return false
	}
	cp := prepareSandboxCache(cache)
	cp.degradedUntil = degradedUntil
	if snapshot.entry == nil {
		_, loaded := listCache.LoadOrStore(sandboxID, cp)
		return !loaded
	}
	return listCache.CompareAndSwap(sandboxID, snapshot.entry, cp)
}

// SetSandboxCacheIfAbsent rewrites a stale or missing entry, but never a
// fresh host or a tombstone.
func SetSandboxCacheIfAbsent(sandboxID string, cache *SandboxCache) {
	if cache == nil {
		return
	}
	for {
		prev, snapshot := LoadSandboxCacheSnapshot(sandboxID)
		if isSandboxCacheFresh(prev) || IsTombstone(prev) {
			return
		}
		if SetSandboxCacheIfUnchanged(sandboxID, snapshot, cache) {
			return
		}
	}
}

// SetSandboxCacheIfNotExists writes only when the ID was never cached.
func SetSandboxCacheIfNotExists(sandboxID string, cache *SandboxCache) {
	if cache == nil {
		return
	}
	listCache.LoadOrStore(sandboxID, prepareSandboxCache(cache))
}

func ListKnownSandboxIDs() []string {
	ids := make([]string, 0)
	listCache.Range(func(key, _ any) bool {
		if sandboxID, ok := key.(string); ok && sandboxID != "" {
			ids = append(ids, sandboxID)
		}
		return true
	})
	return ids
}

func (l *local) cleanSandboxCache(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	checkDeadline := time.Now().Add(config.GetConfig().Common.CleanSandboxCacheInterval)
	for {
		select {
		case <-ticker.C:
			recov.WithRecover(func() {
				if checkDeadline.After(time.Now()) {

					return
				}
				defer func() {
					checkDeadline = time.Now().Add(config.GetConfig().Common.CleanSandboxCacheInterval)
				}()
				cleanSandboxCache()
				CubeLog.WithContext(context.Background()).Errorf("clean_sandbox_cache")
			}, func(panicError interface{}) {
				checkDeadline = time.Now().Add(config.GetConfig().Common.CleanSandboxCacheInterval)
				CubeLog.WithContext(context.Background()).Fatalf("loop panic:%v", panicError)
			})
		case <-ctx.Done():
			return
		}
	}
}
