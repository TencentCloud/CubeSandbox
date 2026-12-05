// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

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
	found.ApplyFunc(GetSandboxProxyMap, func(context.Context, string) (*types.SandboxProxyMap, bool) {
		return &types.SandboxProxyMap{SandboxID: id, HostIP: "10.0.0.2"}, true
	})
	assert.True(t, HasSandboxRoute(context.Background(), id))
	found.Reset()

	gone := gomonkey.NewPatches()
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
