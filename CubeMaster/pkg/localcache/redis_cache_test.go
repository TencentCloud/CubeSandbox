// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package localcache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

var (
	testMiniredisOnce sync.Once
	testMiniredis     *miniredis.Miniredis
	testMiniredisErr  error
)

// ensureTestMiniredis starts a single process-wide miniredis instance because
// wrapredis.GetRedis() caches its connection pool by process singleton.
func ensureTestMiniredis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	testMiniredisOnce.Do(func() {
		testMiniredis, testMiniredisErr = miniredis.Run()
		if testMiniredisErr != nil {
			return
		}
		cfg := config.GetConfig()
		cfg.RedisConf = &config.RedisConf{
			Nodes:       testMiniredis.Addr(),
			MaxActive:   4,
			MaxIdle:     1,
			MaxRetry:    1,
			DbNo:        0,
			IdleTimeout: 30,
		}
	})
	if testMiniredisErr != nil {
		t.Fatalf("start miniredis: %v", testMiniredisErr)
	}
	testMiniredis.FlushAll()
	return testMiniredis
}

func TestSandboxProxyMapMetadataRoundTrip(t *testing.T) {
	mr := ensureTestMiniredis(t)

	cache := &local{}
	key := "test:sandbox:proxy:sandbox-1"
	want := &proxytypes.SandboxProxyMap{
		HostIP:             "10.0.0.1",
		SandboxIP:          "192.168.0.2",
		SandboxPort:        "9090",
		CreatedAt:          "123",
		AllowPublicTraffic: true,
		MaskRequestHost:    "localhost:${PORT}",
		ContainerToHostPorts: map[string]string{
			"3000": "23000",
		},
	}

	if err := cache.setByPassProsyToRedis(context.Background(), key, want); err != nil {
		t.Fatalf("setByPassProsyToRedis failed: %v", err)
	}
	if got := mr.HGet(key, "SandboxPort"); got != "" {
		t.Fatalf("writers must not introduce SandboxPort to older masters: %q", got)
	}
	// Keep a pre-existing value readable and intact across route rewrites.
	mr.HSet(key, "SandboxPort", want.SandboxPort)
	if err := cache.setByPassProsyToRedis(context.Background(), key, want); err != nil {
		t.Fatalf("rewrite route: %v", err)
	}
	got, err := cache.getByPassProsyFromRedis(context.Background(), key)
	if err != nil {
		t.Fatalf("getByPassProsyFromRedis failed: %v", err)
	}
	if got.MaskRequestHost != want.MaskRequestHost {
		t.Fatalf("MaskRequestHost=%q, want %q", got.MaskRequestHost, want.MaskRequestHost)
	}
	if got.SandboxPort != want.SandboxPort {
		t.Fatalf("SandboxPort=%q, want %q", got.SandboxPort, want.SandboxPort)
	}
	if len(got.ContainerToHostPorts) != 1 || got.ContainerToHostPorts["3000"] != "23000" {
		t.Fatalf("unexpected ContainerToHostPorts: %#v", got.ContainerToHostPorts)
	}
	if _, leaked := got.ContainerToHostPorts["MaskRequestHost"]; leaked {
		t.Fatal("MaskRequestHost leaked into ContainerToHostPorts")
	}
}

// The route writer replaces the dial fields in one step: a port or SandboxIP
// the new route no longer carries is deleted, identity and access fields are
// kept, HostID is cleared when absent, and the safety TTL is refreshed.
func TestSetByPassProsyToRedisReplacesDialFields(t *testing.T) {
	mr := ensureTestMiniredis(t)
	cfg := config.GetConfig()
	oldTTL := cfg.RedisConf.SandboxProxyTTLSec
	cfg.RedisConf.SandboxProxyTTLSec = 3600
	t.Cleanup(func() { cfg.RedisConf.SandboxProxyTTLSec = oldTTL })

	cache := &local{}
	key := "test:sandbox:proxy:sandbox-replace"
	if err := cache.setByPassProsyToRedis(context.Background(), key, &proxytypes.SandboxProxyMap{
		HostID:               "node-1",
		HostIP:               "10.0.0.1",
		SandboxIP:            "192.168.0.2",
		CreatedAt:            "123",
		TrafficAccessToken:   "tok",
		ContainerToHostPorts: map[string]string{"8080": "20000", "49983": "20001"},
	}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := cache.setByPassProsyToRedis(context.Background(), key, &proxytypes.SandboxProxyMap{
		HostIP:               "10.0.0.2",
		CreatedAt:            "124",
		ContainerToHostPorts: map[string]string{"8080": "20005"},
	}); err != nil {
		t.Fatalf("second write: %v", err)
	}

	fields, err := mr.HKeys(key)
	if err != nil {
		t.Fatalf("HKEYS: %v", err)
	}
	got := map[string]string{}
	for _, f := range fields {
		got[f] = mr.HGet(key, f)
	}
	want := map[string]string{
		"HostIP":             "10.0.0.2",
		"CreatedAt":          "124",
		"AllowPublicTraffic": "false",
		"TrafficAccessToken": "tok", // access field: kept when the new route omits it
		"8080":               "20005",
	}
	if len(got) != len(want) {
		t.Fatalf("route = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("route[%s] = %q, want %q (route %#v)", k, got[k], v, got)
		}
	}
	if ttl := mr.TTL(key); ttl != time.Hour {
		t.Fatalf("TTL = %s, want 1h", ttl)
	}
}

func TestSandboxProxyMapHostIDRoundTripAndLiveResolution(t *testing.T) {
	setupIsolatedNodeCache(t)
	ensureTestMiniredis(t)

	UpsertNode(&node.Node{
		InsID:   "k8s-node-proxy-1",
		IP:      "10.3.0.10",
		Healthy: true,
	})

	want := &proxytypes.SandboxProxyMap{
		HostID:             "k8s-node-proxy-1",
		HostIP:             "10.3.0.10",
		SandboxID:          "sandbox-hostid-1",
		SandboxIP:          "192.168.0.2",
		CreatedAt:          "123",
		AllowPublicTraffic: true,
		ContainerToHostPorts: map[string]string{
			"8080": "28080",
		},
	}

	if _, err := ClaimSandboxProxyMap(context.Background(), want); err != nil {
		t.Fatalf("ClaimSandboxProxyMap failed: %v", err)
	}

	// Simulate BigPod recreate with a new Pod IP under the same NodeID.
	UpsertNode(&node.Node{
		InsID:   "k8s-node-proxy-1",
		IP:      "10.3.0.99",
		Healthy: true,
	})

	got, ok := GetSandboxProxyMap(context.Background(), "sandbox-hostid-1")
	if !ok || got == nil {
		t.Fatal("expected GetSandboxProxyMap hit")
	}
	if got.HostID != "k8s-node-proxy-1" {
		t.Fatalf("HostID=%q, want k8s-node-proxy-1", got.HostID)
	}
	if got.HostIP != "10.3.0.99" {
		t.Fatalf("HostIP=%q, want 10.3.0.99 (resolved live IP)", got.HostIP)
	}
	if _, leaked := got.ContainerToHostPorts["HostID"]; leaked {
		t.Fatal("HostID leaked into ContainerToHostPorts")
	}
	if len(got.ContainerToHostPorts) != 1 || got.ContainerToHostPorts["8080"] != "28080" {
		t.Fatalf("unexpected ContainerToHostPorts: %#v", got.ContainerToHostPorts)
	}

	// Rewriting the same sandbox without HostID must clear the old HostID so a
	// cross-node move cannot keep resolving back to the previous node.
	rewritten := &proxytypes.SandboxProxyMap{
		HostIP:             "10.4.0.77",
		SandboxID:          "sandbox-hostid-1",
		SandboxIP:          "192.168.0.3",
		CreatedAt:          "123",
		AllowPublicTraffic: true,
		ContainerToHostPorts: map[string]string{
			"8080": "28081",
		},
	}
	if _, err := ClaimSandboxProxyMap(context.Background(), rewritten); err != nil {
		t.Fatalf("rewrite ClaimSandboxProxyMap failed: %v", err)
	}
	got2, ok := GetSandboxProxyMap(context.Background(), "sandbox-hostid-1")
	if !ok || got2 == nil {
		t.Fatal("expected GetSandboxProxyMap hit after rewrite")
	}
	if got2.HostID != "" {
		t.Fatalf("stale HostID survived rewrite: %q", got2.HostID)
	}
	if got2.HostIP != "10.4.0.77" {
		t.Fatalf("HostIP=%q after rewrite, want 10.4.0.77", got2.HostIP)
	}
}

// TestSandboxNamePointerLifecycle covers the stable-routing-name pointer
// (issue #2005): written with the route hash, first owner wins, a rebuild
// replay of the same sandbox re-runs cleanly, and teardown deletes the
// pointer only while it still names the deleting sandbox.
func TestSandboxNamePointerLifecycle(t *testing.T) {
	mr := ensureTestMiniredis(t)
	cache := &local{}

	nameKey := rediskey.SandboxName("code-interpreter")

	// First create wins the pointer and the route hash carries Name.
	firstKey := rediskey.SandboxProxy("sb-first")
	if err := cache.setByPassProsyToRedis(context.Background(), firstKey,
		&proxytypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: "sb-first", Name: "code-interpreter"}); err != nil {
		t.Fatalf("setByPassProsyToRedis failed: %v", err)
	}
	got, _ := mr.Get(nameKey)
	if got != "sb-first" {
		t.Fatalf("name pointer = %q, want sb-first", got)
	}
	route, ok := GetSandboxProxyMap(context.Background(), "sb-first")
	if !ok || route == nil || route.Name != "code-interpreter" {
		t.Fatalf("GetSandboxProxyMap().Name = %+v, want code-interpreter", route)
	}

	// A rebuild replay of the same sandbox tolerates its own pointer (NX lost,
	// owner matches).
	if err := cache.setByPassProsyToRedis(context.Background(), firstKey,
		&proxytypes.SandboxProxyMap{HostIP: "10.0.0.2", SandboxID: "sb-first", Name: "code-interpreter"}); err != nil {
		t.Fatalf("rebuild replay must tolerate its own pointer: %v", err)
	}

	// A different sandbox losing the race surfaces a conflict, and the
	// pointer still names the first owner.
	err := cache.setByPassProsyToRedis(context.Background(), rediskey.SandboxProxy("sb-second"),
		&proxytypes.SandboxProxyMap{HostIP: "10.0.0.3", SandboxID: "sb-second", Name: "code-interpreter"})
	if !errors.Is(err, ErrSandboxNameInUse) {
		t.Fatalf("a second sandbox claiming a held name must fail with ErrSandboxNameInUse, got %v", err)
	}
	got, _ = mr.Get(nameKey)
	if got != "sb-first" {
		t.Fatalf("name pointer = %q after conflict, want sb-first", got)
	}

	// Teardown with a mismatched id must NOT delete the new owner's pointer.
	if err := DelSandboxNameIfOwner(context.Background(), "code-interpreter", "sb-old"); err != nil {
		t.Fatalf("DelSandboxNameIfOwner failed: %v", err)
	}
	got, _ = mr.Get(nameKey)
	if got != "sb-first" {
		t.Fatalf("kill+recreate race guard failed: pointer = %q, want sb-first kept", got)
	}

	// Teardown from the owner deletes the pointer.
	if err := DelSandboxNameIfOwner(context.Background(), "code-interpreter", "sb-first"); err != nil {
		t.Fatalf("DelSandboxNameIfOwner failed: %v", err)
	}
	got, _ = mr.Get(nameKey)
	if got != "" {
		t.Fatalf("pointer = %q, want deleted by its owner", got)
	}
	_ = mr
}

// TestDeleteSandboxProxyMapReleasesNamePointer covers the destroy path: the
// route hash carries Name, so teardown deletes the name pointer and a same-name
// recreate succeeds.
func TestDeleteSandboxProxyMapReleasesNamePointer(t *testing.T) {
	mr := ensureTestMiniredis(t)
	cache := &local{}
	ctx := context.Background()
	nameKey := rediskey.SandboxName("reuse-me")

	if err := cache.setByPassProsyToRedis(ctx, rediskey.SandboxProxy("sb-old"), &proxytypes.SandboxProxyMap{
		HostIP: "10.0.0.1", SandboxID: "sb-old", Name: "reuse-me",
	}); err != nil {
		t.Fatalf("seed route: %v", err)
	}
	if err := DeleteSandboxProxyMap(ctx, "sb-old"); err != nil {
		t.Fatalf("DeleteSandboxProxyMap: %v", err)
	}
	if got, _ := mr.Get(nameKey); got != "" {
		t.Fatalf("name pointer after destroy = %q, want empty", got)
	}
	if err := cache.setByPassProsyToRedis(ctx, rediskey.SandboxProxy("sb-new"), &proxytypes.SandboxProxyMap{
		HostIP: "10.0.0.2", SandboxID: "sb-new", Name: "reuse-me",
	}); err != nil {
		t.Fatalf("same-name recreate should succeed, got: %v", err)
	}
}

// TestStaleSandboxNamePointerIsReclaimed covers the recovery path for a pointer
// left behind by an older build: when the old owner has no route hash, a new
// create may reclaim the name with compare-and-swap.
func TestStaleSandboxNamePointerIsReclaimed(t *testing.T) {
	mr := ensureTestMiniredis(t)
	cache := &local{}
	ctx := context.Background()

	nameKey := rediskey.SandboxName("reclaim-name")
	if err := mr.Set(nameKey, "dead0000dead0000dead0000dead0000"); err != nil {
		t.Fatalf("seed stale pointer: %v", err)
	}
	if err := cache.setByPassProsyToRedis(ctx, rediskey.SandboxProxy("sb-new"), &proxytypes.SandboxProxyMap{
		HostIP: "10.0.0.9", SandboxID: "sb-new", Name: "reclaim-name",
	}); err != nil {
		t.Fatalf("stale pointer should be reclaimed, got: %v", err)
	}
	if got, _ := mr.Get(nameKey); got != "sb-new" {
		t.Fatalf("name pointer = %q, want sb-new", got)
	}
}

// TestSandboxNamePointerSurvivesTTLlessRestart pins the no-TTL decision: the
// pointer key must not carry an expiry (a live sandbox's name routing would
// otherwise be cut off with no wake path to recover it).
func TestSandboxNamePointerSurvivesTTLlessRestart(t *testing.T) {
	mr := ensureTestMiniredis(t)
	cache := &local{}

	if err := cache.setByPassProsyToRedis(context.Background(), "test:proxy:named",
		&proxytypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: "sb-named", Name: "persistent-name"}); err != nil {
		t.Fatalf("setByPassProsyToRedis failed: %v", err)
	}
	if mr.TTL(rediskey.SandboxName("persistent-name")) != 0 {
		t.Fatal("the name pointer must not carry a TTL; stale pointers are safe (they name a dead sandbox and resolve to 502)")
	}
}
