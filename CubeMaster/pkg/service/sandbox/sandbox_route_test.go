// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
)

const routeTestSandboxID = "aabbccddeeff00112233445566778899"

// countProxyReads stubs the proxy map getter and reports how often it was used.
func countProxyReads(t *testing.T, pm *basetypes.SandboxProxyMap) *int {
	t.Helper()
	reads := 0
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		reads++
		if pm == nil {
			return nil, false
		}
		return pm, true
	})
	return &reads
}

func seedCache(t *testing.T, sandboxID, hostIP string) {
	t.Helper()
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: hostIP})
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
}

// stubProxyReadFn replaces the proxy read for the duration of the test.
func stubProxyReadFn(t *testing.T, fn func(context.Context, string) (*basetypes.SandboxProxyMap, bool)) {
	t.Helper()
	orig := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = orig })
	getSandboxProxyMapFn = fn
}

// stubProxyRouteGone stubs the teardown check and reports how often it ran.
func stubProxyRouteGone(t *testing.T, gone bool) *int {
	t.Helper()
	calls := 0
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool {
		calls++
		return gone
	})
	return &calls
}

// stubRouteReadGate stubs the breaker and reports how often it was consulted.
func stubRouteReadGate(t *testing.T, allowed bool) *int {
	t.Helper()
	calls := 0
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(localcache.RouteReadAllowed, func() bool {
		calls++
		return allowed
	})
	return &calls
}

func withShortSandboxCacheTTL(t *testing.T) {
	t.Helper()
	cfg := ensureSandboxTestConfig(t)
	orig := cfg.Common.SandboxCacheTTL
	t.Cleanup(func() { cfg.Common.SandboxCacheTTL = orig })
	cfg.Common.SandboxCacheTTL = 20 * time.Millisecond
}

// awaitCacheExpiry waits out the TTL set by withShortSandboxCacheTTL.
func awaitCacheExpiry(t *testing.T) {
	t.Helper()
	time.Sleep(40 * time.Millisecond)
}

// awaitRouteReadsDrained fails when a bounded read is still running.
func awaitRouteReadsDrained(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return localcache.RouteReadInflightForTest() == 0 },
		2*time.Second, 5*time.Millisecond, "a bounded read leaked")
}

// stallProxyReads makes every proxy read block until the returned release is called.
func stallProxyReads(t *testing.T) (release func(), reads *atomic.Int32) {
	t.Helper()
	gate := make(chan struct{})
	reads = &atomic.Int32{}
	stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		reads.Add(1)
		<-gate
		return nil, false
	})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(func() {
		release()
		awaitRouteReadsDrained(t)
	})
	return release, reads
}

func TestSandboxCacheTTLDisabledStillAllowsExplicitExpiry(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	orig := cfg.Common.SandboxCacheTTL
	t.Cleanup(func() { cfg.Common.SandboxCacheTTL = orig })
	cfg.Common.SandboxCacheTTL = -1
	seedCache(t, routeTestSandboxID, "10.0.0.1")
	time.Sleep(40 * time.Millisecond)
	require.NotNil(t, localcache.GetFreshSandboxCache(routeTestSandboxID))

	localcache.ExpireSandboxCache(routeTestSandboxID)
	assert.Nil(t, localcache.GetFreshSandboxCache(routeTestSandboxID))
	assert.Equal(t, "10.0.0.1", localcache.GetSandboxCache(routeTestSandboxID).HostIP)
}

// TestSandboxHostIPResolves covers the cache/proxy/stale resolution ladder.
func TestSandboxHostIPResolves(t *testing.T) {
	proxy := func(ip string) *basetypes.SandboxProxyMap {
		return &basetypes.SandboxProxyMap{SandboxID: routeTestSandboxID, HostIP: ip}
	}
	tests := []struct {
		name       string
		shortTTL   bool
		seed       func(t *testing.T)
		invalidate bool
		blockGate  bool
		proxy      *basetypes.SandboxProxyMap
		gone       bool
		wantIP     string
		wantOK     bool
		wantCached string
		wantReads  int
		wantChecks int
	}{
		{
			name: "fresh hit skips the proxy and the gate", blockGate: true,
			seed:   func(t *testing.T) { seedCache(t, routeTestSandboxID, "10.0.0.1") },
			proxy:  proxy("10.0.0.9"),
			wantIP: "10.0.0.1", wantOK: true, wantCached: "10.0.0.1",
		},
		{
			name: "cold miss backfills from the proxy", proxy: proxy("10.0.0.2"),
			wantIP: "10.0.0.2", wantOK: true, wantCached: "10.0.0.2", wantReads: 1,
		},
		{
			name: "cold miss without a route is not found", wantReads: 1,
		},
		{
			name: "empty proxy host is not a route", wantReads: 1,
			proxy: &basetypes.SandboxProxyMap{SandboxID: routeTestSandboxID},
		},
		{
			name: "expired entry re-reads the proxy", shortTTL: true, proxy: proxy("10.0.0.1"),
			seed:   func(t *testing.T) { seedCache(t, routeTestSandboxID, "10.0.0.9") },
			wantIP: "10.0.0.1", wantOK: true, wantCached: "10.0.0.1", wantReads: 1,
		},
		{
			name: "invalidated entry re-reads the proxy", invalidate: true, proxy: proxy("10.0.0.1"),
			seed:   func(t *testing.T) { seedCache(t, routeTestSandboxID, "10.0.0.9") },
			wantIP: "10.0.0.1", wantOK: true, wantCached: "10.0.0.1", wantReads: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.shortTTL {
				withShortSandboxCacheTTL(t)
			}
			localcache.DeleteSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
			if tt.seed != nil {
				tt.seed(t)
				if tt.shortTTL {
					awaitCacheExpiry(t)
				}
			}
			if tt.invalidate {
				localcache.ExpireSandboxCache(routeTestSandboxID)
			}
			reads := countProxyReads(t, tt.proxy)
			checks := stubProxyRouteGone(t, tt.gone)
			if tt.blockGate {
				stubRouteReadGate(t, false)
			}

			ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)

			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantIP, ip)
			assert.Equal(t, tt.wantReads, *reads)
			assert.Equal(t, tt.wantChecks, *checks)
			cached := localcache.GetSandboxCache(routeTestSandboxID)
			if tt.wantCached == "" {
				assert.Nil(t, cached, "an unresolved host must stay uncached")
				return
			}
			require.NotNil(t, cached)
			assert.Equal(t, tt.wantCached, cached.HostIP)
			assert.NotNil(t, localcache.GetFreshSandboxCache(routeTestSandboxID), "a resolved host must serve the next call")
		})
	}
}

// TestCacheCollectedEntries covers how a cluster scan seeds the routing cache.
func TestCacheCollectedEntries(t *testing.T) {
	const id = "11111111111111111111111111111111"
	reports := func(ips ...string) []clusterSandboxEntry {
		entries := make([]clusterSandboxEntry, 0, len(ips))
		for _, ip := range ips {
			entries = append(entries, clusterSandboxEntry{SandboxID: id, HostIP: ip})
		}
		return entries
	}
	tests := []struct {
		name      string
		shortTTL  bool
		preseed   func(t *testing.T)
		proxy     *basetypes.SandboxProxyMap
		entries   []clusterSandboxEntry
		wantIP    string
		wantReads int
	}{
		{
			name:    "proxy host wins over a ghost",
			proxy:   &basetypes.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.1"},
			entries: reports("10.0.0.1", "10.0.0.2"),
			wantIP:  "10.0.0.1", wantReads: 1,
		},
		{
			name:    "single report reads nothing",
			proxy:   &basetypes.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.1"},
			entries: reports("10.0.0.2"),
			wantIP:  "10.0.0.2",
		},
		{
			name:    "unreported proxy host loses",
			proxy:   &basetypes.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.9"},
			entries: reports("10.0.0.1", "10.0.0.2"),
			wantIP:  "10.0.0.2", wantReads: 1,
		},
		{
			name:    "fresh host beats a single report",
			preseed: func(t *testing.T) { seedCache(t, id, "10.0.0.1") },
			entries: reports("10.0.0.2"),
			wantIP:  "10.0.0.1",
		},
		{
			name:     "expired host is refreshed",
			shortTTL: true,
			preseed:  func(t *testing.T) { seedCache(t, id, "10.0.0.1") },
			entries:  reports("10.0.0.2"),
			wantIP:   "10.0.0.2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.shortTTL {
				withShortSandboxCacheTTL(t)
			}
			localcache.DeleteSandboxCache(id)
			t.Cleanup(func() { localcache.DeleteSandboxCache(id) })
			if tt.preseed != nil {
				tt.preseed(t)
				if tt.shortTTL {
					awaitCacheExpiry(t)
				}
			}
			reads := countProxyReads(t, tt.proxy)

			cacheCollectedSandboxEntries(context.Background(), tt.entries)

			assert.Equal(t, tt.wantReads, *reads)
			cached := localcache.GetSandboxCache(id)
			require.NotNil(t, cached)
			assert.Equal(t, tt.wantIP, cached.HostIP)
		})
	}
}

// TestResolveSandboxIDUsesCacheWithoutScanning covers a known ID needing no scan.
func TestResolveSandboxIDUsesCacheWithoutScanning(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T)
	}{
		{name: "expired entry", prepare: func(t *testing.T) {
			withShortSandboxCacheTTL(t)
			seedCache(t, routeTestSandboxID, "10.0.0.1")
			awaitCacheExpiry(t)
		}},
		{name: "invalidated entry", prepare: func(t *testing.T) {
			seedCache(t, routeTestSandboxID, "10.0.0.1")
			localcache.ExpireSandboxCache(routeTestSandboxID)
		}},
		{name: "tombstone", prepare: func(t *testing.T) {
			localcache.TombstoneSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.prepare(t)
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(collectClusterSandboxIDs, func(context.Context) []clusterSandboxEntry {
				t.Error("a known ID must not trigger a cluster scan")
				return nil
			})
			p.ApplyFunc(collectPausedSandboxIDs, func(context.Context) []clusterSandboxEntry {
				t.Error("a known ID must not trigger a pause binding scan")
				return nil
			})

			got, err := ResolveSandboxID(context.Background(), routeTestSandboxID)
			require.NoError(t, err)
			assert.Equal(t, routeTestSandboxID, got)
		})
	}
}

// TestDealRspData covers how a List answer merges into the routing cache.
func TestDealRspData(t *testing.T) {
	tests := []struct {
		name     string
		shortTTL bool
		wantIP   string
	}{
		{name: "keeps a fresh host", wantIP: "10.0.0.1"},
		{name: "refreshes an expired host", shortTTL: true, wantIP: "10.0.0.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.shortTTL {
				withShortSandboxCacheTTL(t)
			}
			seedCache(t, routeTestSandboxID, "10.0.0.1")
			if tt.shortTTL {
				awaitCacheExpiry(t)
			}
			resChan := make(chan *types.SandboxBriefData, 1)
			done := make(chan struct{})
			resChan <- &types.SandboxBriefData{SandboxID: routeTestSandboxID, HostID: "node-x", HostIP: "10.0.0.9"}
			close(resChan)

			dealRspData(context.Background(), done, resChan, &types.ListCubeSandboxRes{})
			<-done

			assert.Equal(t, tt.wantIP, localcache.GetSandboxCache(routeTestSandboxID).HostIP)
		})
	}
}

// TestListedHostConvergesAfterPeerDestroy covers a List-seeded host on a peer
// replica: the destroy hint expires it and the confirmed teardown removes it.
func TestListedHostConvergesAfterPeerDestroy(t *testing.T) {
	cfg := ensureSandboxTestConfig(t)
	orig := cfg.Common.SandboxCacheTTL
	t.Cleanup(func() { cfg.Common.SandboxCacheTTL = orig })
	cfg.Common.SandboxCacheTTL = time.Minute
	t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
	localcache.SetSandboxCacheIfAbsent(routeTestSandboxID, &localcache.SandboxCache{
		SandboxID: routeTestSandboxID, HostIP: "10.0.0.9",
	})
	localcache.ExpireSandboxCache(routeTestSandboxID)
	countProxyReads(t, nil)
	checks := stubProxyRouteGone(t, true)

	_, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok, "a destroyed sandbox must not keep routing to its old host")
	assert.True(t, localcache.IsTombstone(localcache.GetSandboxCache(routeTestSandboxID)))

	_, ok = SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok)
	assert.Equal(t, 1, *checks, "a settled tombstone must not be re-checked")
}

// TestScannedGhostHostIsDroppedAfterTeardown covers a ghost converging after teardown.
func TestScannedGhostHostIsDroppedAfterTeardown(t *testing.T) {
	const id = "66666666666666666666666666666666"
	withShortSandboxCacheTTL(t)
	t.Cleanup(func() { localcache.DeleteSandboxCache(id) })
	countProxyReads(t, &basetypes.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.1"})
	cacheCollectedSandboxEntries(context.Background(), []clusterSandboxEntry{
		{SandboxID: id, HostIP: "10.0.0.1"},
		{SandboxID: id, HostIP: "10.0.0.2"},
	})
	awaitCacheExpiry(t)
	countProxyReads(t, nil)
	stubProxyRouteGone(t, true)

	_, ok := SandboxHostIP(context.Background(), id)
	assert.False(t, ok, "a scan-seeded proxy host must not outlive its proxy keys")
}

// TestCachedSandboxHostIPWithUsesCache covers the Info path delegate.
func TestCachedSandboxHostIPWithUsesCache(t *testing.T) {
	seedCache(t, routeTestSandboxID, "10.0.0.1")
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{HostIP: "10.0.0.9", SandboxID: routeTestSandboxID})

	got := cachedSandboxHostIPWith(context.Background(), routeTestSandboxID, localcache.GetSandboxProxyMap)
	assert.Equal(t, "10.0.0.1", got)
	assert.Zero(t, *reads)
}

// TestDealScfSandboxUsesCache covers the Delete path delegate.
func TestDealScfSandboxUsesCache(t *testing.T) {
	localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
		SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{HostIP: "10.0.0.9", SandboxID: routeTestSandboxID})

	tk := &task.Task{}
	ok := dealScfSandbox(context.Background(), &types.DeleteCubeSandboxReq{RequestID: "r", SandboxID: routeTestSandboxID}, tk)
	require.True(t, ok)
	assert.Equal(t, cubelet.GetCubeletAddr("10.0.0.1"), tk.CallEp)
	assert.Equal(t, "node-a", tk.NodeID, "the destroy task must carry the node ID")
	assert.Zero(t, *reads)
}

// TestSandboxHostIPDropsHostAfterTeardown covers converging within one TTL for
// a host learned from a List or scan.
func TestSandboxHostIPDropsHostAfterTeardown(t *testing.T) {
	// The resume tests can leave the route breaker open. An open breaker
	// skips the teardown check and keeps serving the cached host.
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	withShortSandboxCacheTTL(t)
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	countProxyReads(t, nil)
	checks := stubProxyRouteGone(t, true)

	_, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok, "a torn-down sandbox must not route to its old host")
	assert.Equal(t, 1, *checks)
	cached := localcache.GetSandboxCache(routeTestSandboxID)
	require.NotNil(t, cached)
	assert.Empty(t, cached.HostIP)
	assert.Contains(t, localcache.ListKnownSandboxIDs(), routeTestSandboxID)

	stubRouteReadGate(t, false)
	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok, "a tombstone must not serve its old host during an outage")
	assert.Empty(t, ip)
	assert.Equal(t, 1, *checks, "a tombstone must not be re-stamped by later lookups")
}

// TestSandboxHostIPKeepsHostWhenUnsure covers an unconfirmed
// teardown never dropping a host: a plain miss and a stalled EXISTS alike.
func TestSandboxHostIPKeepsHostWhenUnsure(t *testing.T) {
	tests := []struct {
		name string
		stub func(t *testing.T)
	}{
		{name: "explicit miss", stub: func(t *testing.T) { stubProxyRouteGone(t, false) }},
		{name: "stalled check", stub: func(t *testing.T) {
			t.Cleanup(localcache.SetRouteReadBoundForTest(50 * time.Millisecond))
			release := make(chan struct{})
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool {
				select {
				case <-release:
				case <-time.After(500 * time.Millisecond): // an unbounded check fails the test, not hangs it
				}
				return true
			})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				awaitRouteReadsDrained(t)
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withShortSandboxCacheTTL(t)
			t.Cleanup(localcache.ResetRouteBreakerForTest())
			seedCache(t, routeTestSandboxID, "10.0.0.9")
			awaitCacheExpiry(t)
			countProxyReads(t, nil)
			tt.stub(t)

			begin := time.Now()
			ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)

			require.True(t, ok, "an unconfirmed teardown says nothing about the host")
			assert.Equal(t, "10.0.0.9", ip)
			assert.Less(t, time.Since(begin), time.Second)
			require.Nil(t, localcache.GetFreshSandboxCache(routeTestSandboxID), "an unsure read must not re-stamp")
		})
	}
}

// TestSandboxHostTombstoneAllowsProxyRecovery covers a tombstone being healed by the proxy.
func TestSandboxHostTombstoneAllowsProxyRecovery(t *testing.T) {
	localcache.TombstoneSandboxCache(routeTestSandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
	countProxyReads(t, &basetypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: routeTestSandboxID})

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1", ip)
	cached := localcache.GetSandboxCache(routeTestSandboxID)
	assert.Equal(t, "10.0.0.1", cached.HostIP)
}

// TestSandboxHostBackfillFollowsNodeIPChange covers the backfill keeping the node ID.
func TestSandboxHostBackfillFollowsNodeIPChange(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	localcache.UpsertNode(&node.Node{InsID: "node-a", IP: "10.0.0.2", Healthy: true})
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{HostID: "node-a", HostIP: "10.0.0.1", SandboxID: routeTestSandboxID})

	_, _, ok := SandboxHost(context.Background(), routeTestSandboxID)
	require.True(t, ok)

	id, ip, ok := SandboxHost(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "node-a", id)
	assert.Equal(t, "10.0.0.2", ip, "a cached NodeID must follow the node's new IP")
	assert.Equal(t, 1, *reads, "the second call must be served from the cache")
}

// TestSandboxHostTeardownCheckKeepsHostID covers the node ID surviving an unsure check.
func TestSandboxHostTeardownCheckKeepsHostID(t *testing.T) {
	t.Cleanup(localcache.ResetNodeCacheForTest())
	withShortSandboxCacheTTL(t)
	localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
		SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	awaitCacheExpiry(t)
	countProxyReads(t, nil)
	stubProxyRouteGone(t, false)

	id, _, ok := SandboxHost(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "node-a", id)
	require.Equal(t, "node-a", localcache.GetSandboxCache(routeTestSandboxID).HostID)

	localcache.UpsertNode(&node.Node{InsID: "node-a", IP: "10.0.0.2", Healthy: true})
	assert.Equal(t, "10.0.0.2", localcache.GetSandboxCache(routeTestSandboxID).HostIP)
}

// TestSandboxHostServesStaleWithoutRedisWhileGateClosed covers serving stale while gated.
func TestSandboxHostServesStaleWithoutRedisWhileGateClosed(t *testing.T) {
	withShortSandboxCacheTTL(t)
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: routeTestSandboxID})
	checks := stubProxyRouteGone(t, true)
	stubRouteReadGate(t, false)

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.9", ip, "the stale host is served")
	assert.Zero(t, *reads, "the proxy map must not be read while the gate is closed")
	assert.Zero(t, *checks, "the teardown check must not run while the gate is closed")
	require.Nil(t, localcache.GetFreshSandboxCache(routeTestSandboxID), "a gated read must not re-stamp")
}

// TestSandboxHostWithoutCachedHostFailsFastWhileGateClosed covers a gated cold miss.
func TestSandboxHostWithoutCachedHostFailsFastWhileGateClosed(t *testing.T) {
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: routeTestSandboxID})
	t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
	gate := stubRouteReadGate(t, false)

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok)
	assert.Empty(t, ip)
	assert.Zero(t, *reads, "a cold miss must not read Redis while the gate is closed")
	assert.Equal(t, 1, *gate)
}

// TestSandboxHostGrantedProbeReadsAndTearsDown covers the probe doing the full check.
func TestSandboxHostGrantedProbeReadsAndTearsDown(t *testing.T) {
	withShortSandboxCacheTTL(t)
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	reads := countProxyReads(t, nil)
	checks := stubProxyRouteGone(t, true)
	gate := stubRouteReadGate(t, true)

	_, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok)
	assert.Equal(t, 1, *reads)
	assert.Equal(t, 1, *checks)
	assert.Equal(t, 1, *gate, "one permit covers the proxy read and the teardown check")
}

// TestSandboxHostOutageOnsetNeverWaitsPastTheBound covers the bound on outage onset.
func TestSandboxHostOutageOnsetNeverWaitsPastTheBound(t *testing.T) {
	withShortSandboxCacheTTL(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(localcache.SetRouteReadBoundForTest(100 * time.Millisecond))
	const n = 24
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%030d%02d", 0, i)
		seedCache(t, ids[i], "10.0.0.9")
	}
	awaitCacheExpiry(t)
	_, reads := stallProxyReads(t)

	var wg sync.WaitGroup
	var slowest atomic.Int64
	start := make(chan struct{})
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			<-start
			begin := time.Now()
			ip, ok := SandboxHostIP(context.Background(), id)
			assert.True(t, ok)
			assert.Equal(t, "10.0.0.9", ip, "the stale host is served")
			if d := int64(time.Since(begin)); d > slowest.Load() {
				slowest.Store(d)
			}
		}(id)
	}
	close(start)
	wg.Wait()

	assert.Less(t, time.Duration(slowest.Load()), 2*time.Second, "no request may wait for the stalled Redis")
	assert.LessOrEqual(t, reads.Load(), int32(24), "reads in flight stay capped")
	assert.False(t, localcache.RouteReadHealthy(), "the stall opened the breaker")
}

// TestSandboxHostStalledProxyReadSkipsExistsAndServesStale covers skipping EXISTS after a stall.
func TestSandboxHostStalledProxyReadSkipsExistsAndServesStale(t *testing.T) {
	withShortSandboxCacheTTL(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(localcache.SetRouteReadBoundForTest(50 * time.Millisecond))
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	stallProxyReads(t)
	checks := stubProxyRouteGone(t, true)

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)

	require.True(t, ok)
	assert.Equal(t, "10.0.0.9", ip)
	assert.Zero(t, *checks, "EXISTS would only stall again")
}

// TestSandboxHostLateReadDoesNotWriteTheCache covers a read the caller gave up
// on, for a cold miss and for an expired entry.
func TestSandboxHostLateReadDoesNotWriteTheCache(t *testing.T) {
	tests := []struct {
		name       string
		stale      bool
		wantOK     bool
		wantIP     string
		wantCached string
	}{
		{name: "cold miss", wantOK: false},
		{name: "expired entry", stale: true, wantOK: true, wantIP: "10.0.0.9", wantCached: "10.0.0.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.stale {
				withShortSandboxCacheTTL(t)
			}
			t.Cleanup(localcache.ResetRouteBreakerForTest())
			t.Cleanup(localcache.SetRouteReadBoundForTest(20 * time.Millisecond))
			localcache.DeleteSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
			if tt.stale {
				seedCache(t, routeTestSandboxID, "10.0.0.9")
				awaitCacheExpiry(t)
			}
			release := make(chan struct{})
			var once sync.Once
			releaseRead := func() { once.Do(func() { close(release) }) }
			stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
				<-release
				return &basetypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: routeTestSandboxID}, true
			})
			t.Cleanup(func() {
				releaseRead()
				awaitRouteReadsDrained(t)
			})

			begin := time.Now()
			ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)

			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantIP, ip)
			assert.Less(t, time.Since(begin), time.Second)
			assert.False(t, localcache.RouteReadHealthy(), "the timeout must open the breaker")

			releaseRead()
			awaitRouteReadsDrained(t)
			cached := localcache.GetSandboxCache(routeTestSandboxID)
			if tt.wantCached == "" {
				assert.Nil(t, cached, "a late cold read must not backfill")
				return
			}
			assert.Equal(t, tt.wantCached, cached.HostIP, "a read the caller gave up on must not rewrite the route")
		})
	}
}

func TestSandboxHostReadCannotClobberConcurrentHost(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "cold"
		if stale {
			name = "stale"
		}
		t.Run(name, func(t *testing.T) {
			withShortSandboxCacheTTL(t)
			t.Cleanup(localcache.ResetRouteBreakerForTest())
			localcache.DeleteSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
			if stale {
				seedCache(t, routeTestSandboxID, "10.0.0.9")
				awaitCacheExpiry(t)
			}

			started := make(chan struct{})
			release := make(chan struct{})
			stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
				close(started)
				<-release
				return &basetypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: routeTestSandboxID}, true
			})
			result := make(chan bool, 1)
			go func() {
				_, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
				result <- ok
			}()

			<-started
			localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
				SandboxID: routeTestSandboxID, HostIP: "10.0.0.2",
			})
			close(release)
			require.True(t, <-result)
			assert.Equal(t, "10.0.0.2", localcache.GetSandboxCache(routeTestSandboxID).HostIP)
		})
	}
}

func TestSandboxHostInconclusiveReadDoesNotClobberConcurrentHost(t *testing.T) {
	withShortSandboxCacheTTL(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(localcache.RouteReadBounded, func(_ context.Context, read func()) bool {
		read()
		return false
	})
	stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
			SandboxID: routeTestSandboxID, HostIP: "10.0.0.2",
		})
		return nil, false
	})

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.9", ip)
	assert.Equal(t, "10.0.0.2", localcache.GetSandboxCache(routeTestSandboxID).HostIP)
}

func TestSandboxHostOldTeardownCannotClobberConcurrentHost(t *testing.T) {
	withShortSandboxCacheTTL(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	countProxyReads(t, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	p := gomonkey.NewPatches()
	t.Cleanup(p.Reset)
	p.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool {
		close(started)
		<-release
		return true
	})
	result := make(chan bool, 1)
	go func() {
		_, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
		result <- ok
	}()

	<-started
	localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
		SandboxID: routeTestSandboxID, HostIP: "10.0.0.2",
	})
	close(release)
	require.True(t, <-result, "a lost tombstone CAS must serve the concurrent host")
	assert.Equal(t, "10.0.0.2", localcache.GetSandboxCache(routeTestSandboxID).HostIP)
}

// TestSandboxHostProxyReadPanicServesStale covers a read panic degrading to stale.
func TestSandboxHostProxyReadPanicServesStale(t *testing.T) {
	withShortSandboxCacheTTL(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		panic("redis conf is nil")
	})
	stubProxyRouteGone(t, true)

	var ip string
	var ok bool
	require.NotPanics(t, func() { ip, ok = SandboxHostIP(context.Background(), routeTestSandboxID) })

	require.True(t, ok)
	assert.Equal(t, "10.0.0.9", ip)
}

// TestSandboxHostProbeThatSucceedsStillTearsDown covers a successful probe tearing down.
func TestSandboxHostProbeThatSucceedsStillTearsDown(t *testing.T) {
	withShortSandboxCacheTTL(t)
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	seedCache(t, routeTestSandboxID, "10.0.0.9")
	awaitCacheExpiry(t)
	localcache.TripRouteBreakerForTest(-time.Second)
	stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		localcache.ResetRouteBreakerForTest()
		return nil, false
	})
	checks := stubProxyRouteGone(t, true)

	_, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	assert.False(t, ok, "the probe confirms the teardown")
	assert.Equal(t, 1, *checks)
}

// TestResolveSandboxHostFallsBackToPauseBinding keeps the legacy fallback chain.
func TestResolveSandboxHostFallsBackToPauseBinding(t *testing.T) {
	tests := []struct {
		name      string
		record    *pausesnap.Record
		wantID    string
		wantIP    string
		wantOK    bool
		wantReads int
	}{
		{name: "cold miss reads the proxy once", wantOK: false, wantReads: 1},
		{name: "binding supplies the node IP", record: &pausesnap.Record{SandboxID: routeTestSandboxID, NodeIP: "10.0.0.7"},
			wantIP: "10.0.0.7", wantOK: true, wantReads: 1},
		{name: "binding supplies the node ID", record: &pausesnap.Record{SandboxID: routeTestSandboxID, NodeID: "node-p", NodeIP: "10.0.0.7"},
			wantID: "node-p", wantIP: "10.0.0.7", wantOK: true, wantReads: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			localcache.DeleteSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
			reads := countProxyReads(t, nil)
			p := gomonkey.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return tt.record, nil
			})
			t.Cleanup(p.Reset)

			id, ip, source := resolveSandboxHost(context.Background(), routeTestSandboxID)
			assert.Equal(t, tt.wantOK, source != hostSourceNone)
			assert.Equal(t, tt.wantID, id)
			assert.Equal(t, tt.wantIP, ip)
			assert.Equal(t, tt.wantReads, *reads)
		})
	}
}

// TestSandboxHostColdMissBurstIsNotRefused covers a healthy burst of cold
// misses: none may be refused into NotFound.
func TestSandboxHostColdMissBurstIsNotRefused(t *testing.T) {
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	t.Cleanup(localcache.SetRouteReadBoundForTest(5 * time.Second))
	const n = 24
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%032x", time.Now().UnixNano()+int64(i))
		t.Cleanup(func() { localcache.DeleteSandboxCache(ids[i]) })
	}
	release := make(chan struct{})
	entered := &atomic.Int32{}
	stubProxyReadFn(t, func(context.Context, string) (*basetypes.SandboxProxyMap, bool) {
		entered.Add(1)
		<-release
		return &basetypes.SandboxProxyMap{SandboxID: routeTestSandboxID, HostIP: "10.0.0.9"}, true
	})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		awaitRouteReadsDrained(t)
	})

	results := make([]bool, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			<-start
			_, results[i] = SandboxHostIP(context.Background(), id)
		}(i, id)
	}
	close(start)

	require.Eventually(t, func() bool { return entered.Load() == n }, 2*time.Second, 5*time.Millisecond,
		"a healthy burst must reach Redis instead of being refused")
	unblock()
	wg.Wait()
	for i, ok := range results {
		assert.True(t, ok, "cold miss %d must resolve", i)
	}
}

// TestSandboxRouteRefreshesWhenCachedNodeUnroutable covers a node that is
// removed, unhealthy or marked down: a fresh cache entry naming it must not
// short-circuit the proxy-map read.
func TestSandboxRouteRefreshesWhenCachedNodeUnroutable(t *testing.T) {
	cases := []struct {
		name  string
		nodes []*node.Node
	}{
		{
			name:  "node removed",
			nodes: []*node.Node{{InsID: "node-x", IP: "10.0.0.9", Healthy: true}},
		},
		{
			name: "node unhealthy",
			nodes: []*node.Node{
				{InsID: "node-a", IP: "10.0.0.1", Healthy: false},
				{InsID: "node-x", IP: "10.0.0.9", Healthy: true},
			},
		},
		{
			name: "node marked down",
			nodes: []*node.Node{{
				InsID: "node-a", IP: "10.0.0.1", Healthy: true,
				NodeLabels: map[string]string{constants.NodeDispositionLabel: constants.NodeDispositionDown},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := localcache.ResetNodeCacheForTest()
			t.Cleanup(restore)
			for _, n := range tc.nodes {
				localcache.SetNodeForTest(n)
			}
			localcache.DeleteSandboxCache(routeTestSandboxID)
			t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
			localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
				SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
			})
			reads := countProxyReads(t, &basetypes.SandboxProxyMap{
				SandboxID: routeTestSandboxID, HostID: "node-b", HostIP: "10.0.0.2",
			})

			ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
			require.True(t, ok)
			assert.Equal(t, "10.0.0.2", ip, "an unroutable cached node must fall through to the proxy map")
			assert.Equal(t, 1, *reads)
		})
	}
}

// TestSandboxRouteDegradedWindowPreventsRedisStorm covers a proxy map that
// still names the unroutable node: the re-read is re-used for a short window,
// and an explicit expiry breaks it immediately.
func TestSandboxRouteDegradedWindowPreventsRedisStorm(t *testing.T) {
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{InsID: "node-x", IP: "10.0.0.9", Healthy: true})
	localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: false})
	localcache.DeleteSandboxCache(routeTestSandboxID)
	t.Cleanup(func() { localcache.DeleteSandboxCache(routeTestSandboxID) })
	localcache.SetSandboxCache(routeTestSandboxID, &localcache.SandboxCache{
		SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})
	reads := countProxyReads(t, &basetypes.SandboxProxyMap{
		SandboxID: routeTestSandboxID, HostID: "node-a", HostIP: "10.0.0.1",
	})

	ip, ok := SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1", ip)
	assert.Equal(t, 1, *reads, "the first read confirms the failed node")

	ip, ok = SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1", ip)
	assert.Equal(t, 1, *reads, "the degraded window must suppress a second Redis read")

	localcache.ExpireSandboxCache(routeTestSandboxID)
	_, ok = SandboxHostIP(context.Background(), routeTestSandboxID)
	require.True(t, ok)
	assert.Equal(t, 2, *reads, "an explicit expiry must break the window")
}
