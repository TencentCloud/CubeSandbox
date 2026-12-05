// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
	"github.com/stretchr/testify/assert"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

// doOnServer issues cmd against a throwaway miniredis.
func doOnServer(server *miniredis.Miniredis, cmd string) func(...interface{}) (interface{}, error) {
	return func(args ...interface{}) (interface{}, error) {
		conn, err := redis.Dial("tcp", server.Addr())
		if err != nil {
			return nil, err
		}
		defer func() { _ = conn.Close() }()
		return conn.Do(cmd, args...)
	}
}

// withExistsOn routes the EXISTS seam to miniredis.
func withExistsOn(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	withExistsFn(t, doOnServer(server, "EXISTS"))
	return server
}

func withExistsFn(t *testing.T, fn func(...interface{}) (interface{}, error)) {
	t.Helper()
	orig := redisReadFn
	t.Cleanup(func() { redisReadFn = orig })
	redisReadFn = func(_ string, args ...interface{}) (interface{}, error) { return fn(args...) }
}

func TestProxyRouteGone(t *testing.T) {
	const id = "sb-gone"
	tests := []struct {
		name string
		seed func(*miniredis.Miniredis)
		want bool
	}{
		{name: "both keys absent", seed: func(*miniredis.Miniredis) {}, want: true},
		{name: "current key present", seed: func(s *miniredis.Miniredis) {
			s.HSet(rediskey.SandboxProxy(id), "HostIP", "10.0.0.1")
		}, want: false},
		{name: "legacy key present", seed: func(s *miniredis.Miniredis) {
			s.HSet(rediskey.LegacySandboxProxy(id), "HostIP", "10.0.0.1")
		}, want: false},
		{name: "hash without HostIP is still a route", seed: func(s *miniredis.Miniredis) {
			s.HSet(rediskey.SandboxProxy(id), "SandboxIP", "192.168.0.2")
		}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := withExistsOn(t)
			tt.seed(server)
			assert.Equal(t, tt.want, ProxyRouteGone(context.Background(), id))
		})
	}
}

// TestProxyRouteGoneUnknownOnError: an outage is not evidence of teardown.
func TestProxyRouteGoneUnknownOnError(t *testing.T) {
	withExistsFn(t, func(...interface{}) (interface{}, error) { return nil, errors.New("i/o timeout") })
	assert.False(t, ProxyRouteGone(context.Background(), "sb-err"))
}

// TestSandboxCacheSnapshotRejectsStaleWrite covers write-back being limited to
// the observed version.
func TestSandboxCacheSnapshotRejectsStaleWrite(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, id string) SandboxCacheSnapshot
		wantIP  string
	}{
		{
			name: "write after a concurrent update",
			prepare: func(t *testing.T, id string) SandboxCacheSnapshot {
				SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
				_, snapshot := LoadSandboxCacheSnapshot(id)
				SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.2"})
				return snapshot
			},
			wantIP: "10.0.0.2",
		},
		{
			name: "write from a cold snapshot",
			prepare: func(t *testing.T, id string) SandboxCacheSnapshot {
				DeleteSandboxCache(id)
				_, absent := LoadSandboxCacheSnapshot(id)
				SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.2"})
				return absent
			},
			wantIP: "10.0.0.2",
		},
		{
			name: "write after expiry",
			prepare: func(t *testing.T, id string) SandboxCacheSnapshot {
				SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.2"})
				_, snapshot := LoadSandboxCacheSnapshot(id)
				ExpireSandboxCache(id)
				return snapshot
			},
			wantIP: "10.0.0.2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const id = "sb-snapshot"
			DeleteSandboxCache(id)
			t.Cleanup(func() { DeleteSandboxCache(id) })

			snapshot := tt.prepare(t, id)

			assert.False(t, SetSandboxCacheIfUnchanged(id, snapshot,
				&SandboxCache{SandboxID: id, HostIP: "10.0.0.3"}, false))
			assert.False(t, TombstoneSandboxCacheIfUnchanged(id, snapshot))
			assert.Equal(t, tt.wantIP, GetSandboxCache(id).HostIP)
		})
	}
}

func TestTombstoneSandboxCacheRetainsUnknownAndExpiredID(t *testing.T) {
	const id = "sb-tombstone"
	DeleteSandboxCache(id)
	t.Cleanup(func() { DeleteSandboxCache(id) })

	TombstoneSandboxCache(id)
	cached := GetSandboxCache(id)
	assert.NotNil(t, cached)
	assert.Empty(t, cached.HostIP)
	assert.Contains(t, ListKnownSandboxIDs(), id)

	ExpireSandboxCache(id)
	assert.Contains(t, ListKnownSandboxIDs(), id)
}

// TestSetSandboxCacheIfAbsentKeepsTombstone: a stale tombstone is never
// overwritten.
func TestSetSandboxCacheIfAbsentKeepsTombstone(t *testing.T) {
	tests := []struct {
		name   string
		expire func(id string)
	}{
		{name: "after TTL", expire: func(id string) {
			origTTL := config.GetConfig().Common.SandboxCacheTTL
			config.GetConfig().Common.SandboxCacheTTL = time.Millisecond
			defer func() { config.GetConfig().Common.SandboxCacheTTL = origTTL }()
			TombstoneSandboxCache(id)
			time.Sleep(5 * time.Millisecond)
		}},
		{name: "after invalidation hint", expire: func(id string) {
			TombstoneSandboxCache(id)
			ExpireSandboxCache(id)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const id = "sb-tombstone-absent-write"
			DeleteSandboxCache(id)
			t.Cleanup(func() { DeleteSandboxCache(id) })

			tt.expire(id)
			SetSandboxCacheIfAbsent(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.9"})

			assert.True(t, IsTombstone(GetSandboxCache(id)))
		})
	}
}

func TestIsTombstone(t *testing.T) {
	tests := []struct {
		name  string
		cache *SandboxCache
		want  bool
	}{
		{name: "absent entry", cache: nil, want: false},
		{name: "tombstone", cache: &SandboxCache{SandboxID: "sb"}, want: true},
		{name: "host ip only", cache: &SandboxCache{SandboxID: "sb", HostIP: "10.0.0.1"}, want: false},
		{name: "host id only", cache: &SandboxCache{SandboxID: "sb", HostID: "node-1"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsTombstone(tt.cache))
		})
	}
}

// TestHasSandboxRouteExpiredChecksRedisAndFailsClosed covers the orphan-GC
// gate: an expired entry is confirmed against the proxy map, and an unreadable
// Redis keeps the answer open so a live snapshot is never collected.
func TestHasSandboxRouteExpiredChecksRedisAndFailsClosed(t *testing.T) {
	const id = "sb-has-route"
	ResetRouteBreakerForTest()()
	t.Cleanup(ResetRouteBreakerForTest())
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	ExpireSandboxCache(id)
	t.Cleanup(func() { DeleteSandboxCache(id) })

	found := gomonkey.NewPatches()
	t.Cleanup(found.Reset)
	found.ApplyFunc(GetSandboxProxyMap, func(context.Context, string) (*types.SandboxProxyMap, bool) {
		return &types.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.2"}, true
	})
	assert.True(t, HasSandboxRoute(context.Background(), id))
	found.Reset()

	gone := gomonkey.NewPatches()
	t.Cleanup(gone.Reset)
	gone.ApplyFunc(GetSandboxProxyMap, func(context.Context, string) (*types.SandboxProxyMap, bool) {
		return nil, false
	})
	gone.ApplyFunc(ProxyRouteGone, func(context.Context, string) bool { return true })
	assert.False(t, HasSandboxRoute(context.Background(), id))
	assert.True(t, IsTombstone(GetSandboxCache(id)))
	gone.Reset()

	// An open breaker must fail closed for an expired, non-tombstone entry.
	SetSandboxCache(id, &SandboxCache{SandboxID: id, HostIP: "10.0.0.1"})
	ExpireSandboxCache(id)
	TripRouteBreakerForTest(time.Minute)
	assert.True(t, HasSandboxRoute(context.Background(), id))
}
