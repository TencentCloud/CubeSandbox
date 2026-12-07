// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubRedisReadFn points the read seam at fn for the duration of the test.
func stubRedisReadFn(t *testing.T, fn func(string, ...interface{}) (interface{}, error)) {
	t.Helper()
	orig := redisReadFn
	t.Cleanup(func() { redisReadFn = orig })
	redisReadFn = fn
}

// grantNextProbe moves the breaker past its cooldown.
func grantNextProbe(t *testing.T) {
	t.Helper()
	routeReadNextProbe.Store(time.Now().Add(-time.Second).UnixNano())
}

// shortRouteReadBound shrinks the bounded read for the test.
func shortRouteReadBound(t *testing.T) {
	t.Helper()
	t.Cleanup(SetRouteReadBoundForTest(50 * time.Millisecond))
}

// waitInflightDrained keeps a late read from outliving its test.
func waitInflightDrained(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return routeReadInflight.Load() == 0 },
		2*time.Second, 5*time.Millisecond, "a bounded read leaked")
}

// TestRouteReadGate covers which outcomes open and close the gate.
func TestRouteReadGate(t *testing.T) {
	transportErr := &net.OpError{Op: "read", Err: errors.New("i/o timeout")}
	tests := []struct {
		name    string
		reports []error
		expire  bool // move past the cooldown before asserting
		want    []bool
	}{
		{name: "healthy Redis never rations reads", want: []bool{true, true}},
		{name: "absent key", reports: []error{redis.ErrNil}, want: []bool{true}},
		{name: "server error", reports: []error{redis.Error("WRONGTYPE Operation against a key")}, want: []bool{true}},
		{name: "route without a host", reports: []error{errEmptyHostIP}, want: []bool{true}},
		{name: "timeout trips the gate", reports: []error{transportErr}, want: []bool{false, false}},
		{name: "eof trips the gate", reports: []error{io.EOF}, want: []bool{false}},
		{name: "pool exhaustion trips the gate", reports: []error{redis.ErrPoolExhausted}, want: []bool{false}},
		{name: "cooldown expiry grants one probe", reports: []error{transportErr}, expire: true, want: []bool{true, false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(ResetRouteBreakerForTest())
			for _, err := range tt.reports {
				reportRouteRead(err)
			}
			if tt.expire {
				grantNextProbe(t)
			}
			for _, want := range tt.want {
				assert.Equal(t, want, RouteReadAllowed())
			}
		})
	}
}

// TestRouteReadProbeLifecycle covers a granted probe reaching a decision.
func TestRouteReadProbeLifecycle(t *testing.T) {
	t.Run("a successful probe restores normal reads", func(t *testing.T) {
		t.Cleanup(ResetRouteBreakerForTest())
		grantNextProbe(t)
		require.True(t, RouteReadAllowed())
		require.False(t, RouteReadAllowed())

		reportRouteRead(nil)
		assert.True(t, RouteReadAllowed())
		assert.True(t, RouteReadHealthy())
	})
	t.Run("a failed probe starts a new cooldown", func(t *testing.T) {
		t.Cleanup(ResetRouteBreakerForTest())
		grantNextProbe(t)
		require.True(t, RouteReadAllowed())

		reportRouteRead(io.EOF)
		assert.False(t, RouteReadAllowed())
	})
	t.Run("a lost probe lease grants a fresh probe", func(t *testing.T) {
		t.Cleanup(ResetRouteBreakerForTest())
		grantNextProbe(t)
		require.True(t, RouteReadAllowed())

		grantNextProbe(t)
		assert.True(t, RouteReadAllowed(), "an expired lease grants a fresh probe")
	})
	t.Run("a health check never consumes the probe", func(t *testing.T) {
		t.Cleanup(ResetRouteBreakerForTest())
		assert.True(t, RouteReadHealthy())

		grantNextProbe(t)
		assert.False(t, RouteReadHealthy(), "a tripped breaker is not healthy even past its cooldown")
		assert.True(t, RouteReadAllowed(), "checking health left the probe available")
		assert.False(t, RouteReadHealthy(), "a granted probe has not succeeded yet")

		reportRouteRead(nil)
		assert.True(t, RouteReadHealthy())
	})
}

// TestRouteReadGrantsOneProbeUnderConcurrency covers exactly one probe under load.
func TestRouteReadGrantsOneProbeUnderConcurrency(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	grantNextProbe(t)

	var granted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if RouteReadAllowed() {
				granted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int32(1), granted.Load())
}

// TestProxyReadReportsToBreaker covers a failed read tripping the gate.
func TestProxyReadReportsToBreaker(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())

	stubRedisReadFn(t, func(string, ...interface{}) (interface{}, error) { return []interface{}{}, nil })
	_, ok := GetSandboxProxyMap(context.Background(), "sb-absent")
	assert.False(t, ok)
	assert.True(t, RouteReadAllowed(), "an absent key must not open the gate")

	stubRedisReadFn(t, func(string, ...interface{}) (interface{}, error) { return nil, io.EOF })
	_, ok = GetSandboxProxyMap(context.Background(), "sb-down")
	assert.False(t, ok)
	assert.False(t, RouteReadAllowed(), "a failed read must open the gate")
}

// TestProxyReadSkipsLegacyKeyAfterStall covers not paying a stall twice.
func TestProxyReadSkipsLegacyKeyAfterStall(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	var calls atomic.Int32
	stubRedisReadFn(t, func(string, ...interface{}) (interface{}, error) {
		calls.Add(1)
		return nil, io.EOF
	})

	_, ok := GetSandboxProxyMap(context.Background(), "sb-down")
	assert.False(t, ok)
	assert.Equal(t, int32(1), calls.Load(), "one stall must not be paid twice")
}

// TestProxyReadStillFallsBackToLegacyKeyWhenAbsent covers the legacy key fallback.
func TestProxyReadStillFallsBackToLegacyKeyWhenAbsent(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	var calls atomic.Int32
	stubRedisReadFn(t, func(string, ...interface{}) (interface{}, error) {
		if calls.Add(1) == 1 {
			return []interface{}{}, nil
		}
		return []interface{}{[]byte("HostIP"), []byte("10.0.0.7")}, nil
	})

	pm, ok := GetSandboxProxyMap(context.Background(), "sb-legacy")
	require.True(t, ok)
	assert.Equal(t, "10.0.0.7", pm.HostIP)
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyRouteGoneReportsToBreaker(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	withExistsFn(t, func(...interface{}) (interface{}, error) { return nil, io.EOF })
	assert.False(t, ProxyRouteGone(context.Background(), "sb-down"))
	assert.False(t, RouteReadAllowed(), "a failed EXISTS must open the gate too")
}

// TestRouteReadBounded covers a read settling before the bound.
func TestRouteReadBounded(t *testing.T) {
	t.Run("a finished read is visible to the caller", func(t *testing.T) {
		t.Cleanup(ResetRouteBreakerForTest())
		shortRouteReadBound(t)
		var ran bool

		assert.True(t, RouteReadBounded(context.Background(), func() { ran = true }))
		assert.True(t, ran, "a finished read is visible to the caller")
		assert.True(t, RouteReadHealthy(), "a fast read must not trip the breaker")
		waitInflightDrained(t)
	})
	t.Run("a read panic trips the breaker", func(t *testing.T) {
		t.Cleanup(ResetRouteBreakerForTest())
		shortRouteReadBound(t)

		var finished bool
		assert.NotPanics(t, func() {
			finished = RouteReadBounded(context.Background(), func() { panic("redis conf is nil") })
		})
		assert.False(t, finished)
		assert.False(t, RouteReadHealthy(), "a panic is an outage, not a miss")
		waitInflightDrained(t)
	})
}

// TestRouteReadBoundedGivesUpOnAStalledRead covers releasing the caller at the bound.
func TestRouteReadBoundedGivesUpOnAStalledRead(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	shortRouteReadBound(t)
	release := make(chan struct{})
	t.Cleanup(func() { waitInflightDrained(t) })
	defer close(release)

	begin := time.Now()
	ok := RouteReadBounded(context.Background(), func() { <-release })

	assert.False(t, ok, "a read still running at the bound is not usable")
	assert.Less(t, time.Since(begin), time.Second)
	assert.False(t, RouteReadHealthy(), "the stall opens the breaker without waiting for the read to fail")
}

// TestRouteReadBoundedLateReadStillReports covers a late read still reporting.
func TestRouteReadBoundedLateReadStillReports(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	shortRouteReadBound(t)
	release := make(chan struct{})
	require.False(t, RouteReadBounded(context.Background(), func() {
		<-release
		reportRouteRead(nil)
	}))
	require.False(t, RouteReadHealthy())

	close(release)
	waitInflightDrained(t)
	assert.True(t, RouteReadHealthy(), "a late success restores normal reads")
}

func TestRouteReadBoundedTripDoesNotOverwriteAProbeLease(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	shortRouteReadBound(t)
	lease := time.Now().Add(30 * time.Second).UnixNano()
	routeReadNextProbe.Store(lease)
	release := make(chan struct{})
	t.Cleanup(func() { waitInflightDrained(t) })
	defer close(release)

	require.False(t, RouteReadBounded(context.Background(), func() { <-release }))

	assert.Equal(t, lease, routeReadNextProbe.Load(), "an open breaker keeps its own deadline")
}

// TestRouteReadBoundedCapsOnlyAnOpenBreaker covers the cap applying to stalls.
func TestRouteReadBoundedCapsOnlyAnOpenBreaker(t *testing.T) {
	tests := []struct {
		name    string
		trip    bool
		wantAll bool
	}{
		{name: "a healthy burst is not refused", wantAll: true},
		{name: "an open breaker caps new reads", trip: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(ResetRouteBreakerForTest())
			shortRouteReadBound(t)
			release := make(chan struct{})
			t.Cleanup(func() { waitInflightDrained(t) })
			defer close(release)
			if tt.trip {
				TripRouteBreakerForTest(time.Minute)
			}

			var started atomic.Int32
			var wg sync.WaitGroup
			for i := 0; i < routeReadMaxInflight*3; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					RouteReadBounded(context.Background(), func() {
						started.Add(1)
						<-release
					})
				}()
			}
			wg.Wait()

			if tt.wantAll {
				assert.Equal(t, int32(routeReadMaxInflight*3), started.Load(),
					"a healthy read must not be refused")
				return
			}
			assert.GreaterOrEqual(t, started.Load(), int32(routeReadMaxInflight))
			assert.Less(t, started.Load(), int32(routeReadMaxInflight*3),
				"an open breaker must cap new reads")
		})
	}
}

// TestRouteReadCapReleasesTheProbeLease covers a refused probe returning the gate.
func TestRouteReadCapReleasesTheProbeLease(t *testing.T) {
	t.Cleanup(ResetRouteBreakerForTest())
	shortRouteReadBound(t)
	release := make(chan struct{})
	var wg sync.WaitGroup

	for i := 0; i < routeReadMaxInflight; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			RouteReadBounded(context.Background(), func() { <-release })
		}()
	}
	require.Eventually(t, func() bool { return routeReadInflight.Load() == routeReadMaxInflight },
		time.Second, 5*time.Millisecond)

	TripRouteBreakerForTest(-time.Second)
	require.True(t, RouteReadAllowed(), "the cooldown grants a probe")
	require.False(t, RouteReadBounded(context.Background(), func() {}))

	lease := time.Duration(routeReadNextProbe.Load() - time.Now().UnixNano())
	assert.LessOrEqual(t, lease, routeReadCooldown+time.Second, "an unused probe must not hold a minute")

	close(release)
	wg.Wait()
}
