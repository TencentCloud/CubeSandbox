// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/gomodule/redigo/redis"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
)

type routeRefreshFixture struct {
	pauseRec   *pausesnap.Record
	pauseErr   error
	rawRoute   map[string]string
	rawErr     error
	pubNodeIP  string
	pubNodeErr error
	exposed    bool
	evictions  []localcache.RouteEviction
	claimErr   error
	lockErr    error
	onLock     func()

	lockCalls    int
	claimed      *proxytypes.SandboxProxyMap
	claimCalls   int
	invSandboxID string
	invNodeIP    string
	invEvictions []localcache.RouteEviction
	invCalls     int
}

func (f *routeRefreshFixture) install(t *testing.T) {
	t.Helper()
	origPause := getPauseBindingForRouteRefreshFn
	origRead := readPublishedRouteFn
	origPubIP := publishedNodeIPFn
	origResolve := resolveNodeIPFn
	origLock := withSandboxRouteLockFn
	origExposed := enableExposedPortFn
	origClaim := claimSandboxProxyMapFn
	origInv := invalidateRestartedProxyCacheFn
	t.Cleanup(func() {
		getPauseBindingForRouteRefreshFn = origPause
		readPublishedRouteFn = origRead
		publishedNodeIPFn = origPubIP
		resolveNodeIPFn = origResolve
		withSandboxRouteLockFn = origLock
		enableExposedPortFn = origExposed
		claimSandboxProxyMapFn = origClaim
		invalidateRestartedProxyCacheFn = origInv
	})

	getPauseBindingForRouteRefreshFn = func(context.Context, string) (*pausesnap.Record, error) {
		return f.pauseRec, f.pauseErr
	}
	readPublishedRouteFn = func(string) (map[string]string, error) {
		return f.rawRoute, f.rawErr
	}
	publishedNodeIPFn = func(string) (string, error) {
		return f.pubNodeIP, f.pubNodeErr
	}
	resolveNodeIPFn = func(_, fallback string) string {
		return fallback
	}
	withSandboxRouteLockFn = func(ctx context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
		f.lockCalls++
		if f.lockErr != nil {
			return f.lockErr
		}
		if f.onLock != nil {
			f.onLock()
		}
		return fn(ctx)
	}
	enableExposedPortFn = func() bool {
		return f.exposed
	}
	claimSandboxProxyMapFn = func(_ context.Context, proxy *proxytypes.SandboxProxyMap) ([]localcache.RouteEviction, error) {
		f.claimCalls++
		f.claimed = proxy
		return f.evictions, f.claimErr
	}
	invalidateRestartedProxyCacheFn = func(_ context.Context, sandboxID, nodeIP string, evictions []localcache.RouteEviction) {
		f.invCalls++
		f.invSandboxID = sandboxID
		f.invNodeIP = nodeIP
		f.invEvictions = evictions
	}
}

func TestRefreshRestartedProxyRouteRewritesAndPreservesAccess(t *testing.T) {
	ensureSandboxTestConfig(t)
	f := &routeRefreshFixture{
		pauseErr:  pausesnap.ErrNotFound,
		pubNodeIP: "10.42.1.21",
		exposed:   true,
		rawRoute: map[string]string{
			"HostID":             "vm-1-79",
			"HostIP":             "10.42.1.15",
			"SandboxIP":          "172.16.0.5",
			"49983":              "20004",
			"49999":              "20005",
			"AllowPublicTraffic": "false",
			"TrafficAccessToken": "tok-secret",
			"MaskRequestHost":    "{port}-masked.example",
			"CreatedAt":          "123456",
		},
		evictions: []localcache.RouteEviction{{SandboxID: "sb-old", NodeIP: "10.42.1.21"}},
	}
	f.install(t)
	t.Cleanup(func() { localcache.DeleteSandboxCache("sb-1") })

	err := RefreshRestartedProxyRoute(context.Background(), "sb-1", "vm-1-79", "172.16.0.2", map[string]string{
		"49983": "20002",
		"49999": "20003",
	})
	if err != nil {
		t.Fatalf("RefreshRestartedProxyRoute: %v", err)
	}
	if f.lockCalls != 1 {
		t.Fatalf("lockCalls = %d, want 1", f.lockCalls)
	}
	if f.claimCalls != 1 || f.claimed == nil {
		t.Fatalf("claimCalls = %d, want 1", f.claimCalls)
	}
	if f.claimed.HostID != "vm-1-79" || f.claimed.HostIP != "10.42.1.21" || f.claimed.SandboxIP != "172.16.0.2" {
		t.Fatalf("claimed identity = %+v", f.claimed)
	}
	wantPorts := map[string]string{"49983": "20002", "49999": "20003"}
	if !reflect.DeepEqual(f.claimed.ContainerToHostPorts, wantPorts) {
		t.Fatalf("ports = %+v, want %+v", f.claimed.ContainerToHostPorts, wantPorts)
	}
	if f.claimed.AllowPublicTraffic || f.claimed.TrafficAccessToken != "tok-secret" ||
		f.claimed.MaskRequestHost != "{port}-masked.example" || f.claimed.CreatedAt != "123456" {
		t.Fatalf("access/identity fields not preserved: %+v", f.claimed)
	}
	if f.invCalls != 1 || f.invSandboxID != "sb-1" || f.invNodeIP != "10.42.1.21" || len(f.invEvictions) != 1 {
		t.Fatalf("invalidate = calls:%d id:%q ip:%q ev:%+v", f.invCalls, f.invSandboxID, f.invNodeIP, f.invEvictions)
	}
}

func TestRefreshRestartedProxyRouteRestoresEvictedRoute(t *testing.T) {
	ensureSandboxTestConfig(t)
	f := &routeRefreshFixture{
		pauseErr:  pausesnap.ErrNotFound,
		pubNodeIP: "10.42.1.21",
		exposed:   true,
		// Dial fields were stripped by another sandbox claiming old ports; HostIP/access stay.
		rawRoute: map[string]string{
			"HostID":             "vm-1-79",
			"HostIP":             "10.42.1.15",
			"AllowPublicTraffic": "true",
			"CreatedAt":          "111",
		},
	}
	f.install(t)
	t.Cleanup(func() { localcache.DeleteSandboxCache("sb-evicted") })

	err := RefreshRestartedProxyRoute(context.Background(), "sb-evicted", "vm-1-79", "172.16.0.9", map[string]string{"49983": "20010"})
	if err != nil {
		t.Fatalf("RefreshRestartedProxyRoute: %v", err)
	}
	if f.claimCalls != 1 || f.claimed.SandboxIP != "172.16.0.9" || f.claimed.ContainerToHostPorts["49983"] != "20010" {
		t.Fatalf("evicted route was not restored: calls=%d claimed=%+v", f.claimCalls, f.claimed)
	}
}

func TestRefreshRestartedProxyRouteNoOpSkipsLock(t *testing.T) {
	ensureSandboxTestConfig(t)
	f := &routeRefreshFixture{
		pauseErr:  pausesnap.ErrNotFound,
		pubNodeIP: "10.42.1.21",
		exposed:   true,
		rawRoute: map[string]string{
			"HostID":    "vm-1-79",
			"HostIP":    "10.42.1.21",
			"SandboxIP": "172.16.0.2",
			"49983":     "20002",
			"49999":     "20003",
		},
	}
	f.install(t)

	err := RefreshRestartedProxyRoute(context.Background(), "sb-noop", "vm-1-79", "172.16.0.2", map[string]string{
		"49983": "20002",
		"49999": "20003",
	})
	if err != nil {
		t.Fatalf("RefreshRestartedProxyRoute: %v", err)
	}
	if f.lockCalls != 0 || f.claimCalls != 0 || f.invCalls != 0 {
		t.Fatalf("expected lock-free no-op, got lock=%d claim=%d inv=%d", f.lockCalls, f.claimCalls, f.invCalls)
	}
}

func TestRefreshRestartedProxyRoutePauseGuardsAndConcurrency(t *testing.T) {
	ensureSandboxTestConfig(t)
	for _, status := range []string{pausesnap.StatusCreating, pausesnap.StatusReady, pausesnap.StatusResuming, pausesnap.StatusDeleteFailed} {
		t.Run("skip_"+status, func(t *testing.T) {
			f := &routeRefreshFixture{
				pauseRec: &pausesnap.Record{Status: status},
				rawRoute: map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "SandboxIP": "172.16.0.1"},
				exposed:  true,
			}
			f.install(t)
			if err := RefreshRestartedProxyRoute(context.Background(), "sb-p", "n1", "172.16.0.2", nil); err != nil {
				t.Fatalf("err = %v", err)
			}
			if f.claimCalls != 0 || f.lockCalls != 0 {
				t.Fatalf("active pause status %s must skip refresh", status)
			}
		})
	}

	// FAILED pause AFTER releasePausedSandboxRoute stripped SandboxIP must NOT restore dial fields.
	t.Run("skip_failed_when_dial_fields_stripped", func(t *testing.T) {
		f := &routeRefreshFixture{
			pauseRec:  &pausesnap.Record{Status: pausesnap.StatusFailed},
			pubNodeIP: "10.0.0.1",
			rawRoute:  map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "AllowPublicTraffic": "true"},
			exposed:   true,
		}
		f.install(t)
		if err := RefreshRestartedProxyRoute(context.Background(), "sb-pf-stripped", "n1", "172.16.0.2", map[string]string{"49983": "20000"}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if f.claimCalls != 0 || f.lockCalls != 0 {
			t.Fatalf("FAILED pause with stripped SandboxIP must not restore dial fields")
		}
	})

	// FAILED pause while SandboxIP is still present (sandbox still running) allows refresh.
	t.Run("allow_failed_when_running", func(t *testing.T) {
		f := &routeRefreshFixture{
			pauseRec:  &pausesnap.Record{Status: pausesnap.StatusFailed},
			pubNodeIP: "10.0.0.2",
			rawRoute:  map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "SandboxIP": "172.16.0.1"},
			exposed:   false,
		}
		f.install(t)
		t.Cleanup(func() { localcache.DeleteSandboxCache("sb-pf") })
		if err := RefreshRestartedProxyRoute(context.Background(), "sb-pf", "n1", "172.16.0.2", map[string]string{"80": "20001"}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if f.claimCalls != 1 || f.claimed.ContainerToHostPorts != nil || !f.claimed.AllowPublicTraffic {
			t.Fatalf("failed pause must allow refresh without ports when EnableExposedPort=false: calls=%d claimed=%+v", f.claimCalls, f.claimed)
		}
	})

	// Concurrent pause begins after lock-free check and before lock acquisition -> re-check inside lock skips write.
	t.Run("concurrent_pause_before_lock", func(t *testing.T) {
		f := &routeRefreshFixture{
			pauseErr:  pausesnap.ErrNotFound,
			pubNodeIP: "10.0.0.2",
			rawRoute:  map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "SandboxIP": "172.16.0.1"},
			exposed:   true,
		}
		f.onLock = func() {
			f.pauseErr = nil
			f.pauseRec = &pausesnap.Record{Status: pausesnap.StatusCreating}
		}
		f.install(t)
		if err := RefreshRestartedProxyRoute(context.Background(), "sb-race", "n1", "172.16.0.2", nil); err != nil {
			t.Fatalf("err = %v", err)
		}
		if f.lockCalls != 1 || f.claimCalls != 0 {
			t.Fatalf("re-check under lock must skip write after concurrent pause: lock=%d claim=%d", f.lockCalls, f.claimCalls)
		}
	})

	// Contended sandboxlock must return error so Cubelet retries the same StatusSeq.
	t.Run("lock_contention_returns_error", func(t *testing.T) {
		f := &routeRefreshFixture{
			pauseErr:  pausesnap.ErrNotFound,
			pubNodeIP: "10.0.0.2",
			rawRoute:  map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "SandboxIP": "172.16.0.1"},
			exposed:   true,
			lockErr:   sandboxlock.ErrLockNotAcquired,
		}
		f.install(t)
		if err := RefreshRestartedProxyRoute(context.Background(), "sb-busy", "n1", "172.16.0.2", nil); !errors.Is(err, sandboxlock.ErrLockNotAcquired) {
			t.Fatalf("err = %v, want ErrLockNotAcquired", err)
		}
		if f.claimCalls != 0 {
			t.Fatalf("must not write without lock")
		}
	})
}

func TestRefreshRestartedProxyRouteOwnershipAndNodeEndpointErrors(t *testing.T) {
	ensureSandboxTestConfig(t)
	cases := []struct {
		name      string
		raw       map[string]string
		pubNodeIP string
	}{
		{name: "missing route", raw: nil, pubNodeIP: "10.0.0.1"},
		{name: "empty HostIP", raw: map[string]string{"HostID": "n1"}, pubNodeIP: "10.0.0.1"},
		{name: "moved to other host", raw: map[string]string{"HostID": "n2", "HostIP": "10.0.0.2", "SandboxIP": "172.16.0.1"}, pubNodeIP: "10.0.0.1"},
		{name: "legacy empty HostID different HostIP", raw: map[string]string{"HostIP": "10.0.0.9", "SandboxIP": "172.16.0.1"}, pubNodeIP: "10.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &routeRefreshFixture{
				pauseErr:  pausesnap.ErrNotFound,
				rawRoute:  tc.raw,
				pubNodeIP: tc.pubNodeIP,
				exposed:   true,
			}
			f.install(t)
			if err := RefreshRestartedProxyRoute(context.Background(), "sb-g", "n1", "172.16.0.2", nil); err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if f.claimCalls != 0 {
				t.Fatalf("%s must not rewrite route", tc.name)
			}
		})
	}

	// Redis read failure must propagate so Cubelet retries.
	f := &routeRefreshFixture{pauseErr: pausesnap.ErrNotFound, rawErr: errors.New("redis down")}
	f.install(t)
	if err := RefreshRestartedProxyRoute(context.Background(), "sb-err", "n1", "172.16.0.2", nil); err == nil {
		t.Fatal("expected redis read error to propagate")
	}

	// PublishedNodeIP real Redis transport error must propagate (never write stale HostIP).
	f2 := &routeRefreshFixture{
		pauseErr:   pausesnap.ErrNotFound,
		rawRoute:   map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "SandboxIP": "172.16.0.1"},
		pubNodeErr: errors.New("redis timeout"),
		exposed:    true,
	}
	f2.install(t)
	if err := RefreshRestartedProxyRoute(context.Background(), "sb-ep-err", "n1", "172.16.0.2", nil); err == nil {
		t.Fatal("expected PublishedNodeIP transport error to propagate")
	}

	// PublishedNodeIP redis.ErrNil falls back to ResolveNodeIP / stored HostIP cleanly.
	f3 := &routeRefreshFixture{
		pauseErr:   pausesnap.ErrNotFound,
		rawRoute:   map[string]string{"HostID": "n1", "HostIP": "10.0.0.1", "SandboxIP": "172.16.0.1"},
		pubNodeErr: redis.ErrNil,
		exposed:    true,
	}
	f3.install(t)
	t.Cleanup(func() { localcache.DeleteSandboxCache("sb-ep-nil") })
	if err := RefreshRestartedProxyRoute(context.Background(), "sb-ep-nil", "n1", "172.16.0.2", nil); err != nil {
		t.Fatalf("redis.ErrNil must fall back cleanly: %v", err)
	}
	if f3.claimCalls != 1 || f3.claimed.HostIP != "10.0.0.1" || f3.claimed.SandboxIP != "172.16.0.2" {
		t.Fatalf("unexpected fallback claim: calls=%d claimed=%+v", f3.claimCalls, f3.claimed)
	}
}
