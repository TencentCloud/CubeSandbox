// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestWakeRequiresExplicitAccessProof(t *testing.T) {
	for _, tc := range []struct {
		route map[string]string
		token string
		want  bool
	}{
		{nil, "", false},
		{map[string]string{"AllowPublicTraffic": "false"}, "", false},
		{map[string]string{"TrafficAccessToken": "t"}, "t", false},
		{map[string]string{"AllowPublicTraffic": "false", "TrafficAccessToken": "t"}, "other", false},
		{map[string]string{"AllowPublicTraffic": "false", "TrafficAccessToken": "t"}, "t", true},
		{map[string]string{"AllowPublicTraffic": "true"}, "", true},
		{map[string]string{"HostID": "node-1"}, "", true},
	} {
		if canWakeWithToken(tc.route, tc.token) != tc.want {
			t.Fatal("unexpected access decision")
		}
	}
}

func TestRefreshProxyMapAfterResumeRewritesSandboxIP(t *testing.T) {
	origGet := getSandboxProxyMapFn
	origSet := rewriteSandboxProxyMapFn
	defer func() {
		getSandboxProxyMapFn = origGet
		rewriteSandboxProxyMapFn = origSet
	}()

	prev := &proxytypes.SandboxProxyMap{
		HostIP:             "10.0.0.1",
		SandboxID:          "sb-1",
		SandboxIP:          "192.168.1.10",
		SandboxPort:        "8080",
		CreatedAt:          "111",
		AllowPublicTraffic: false,
		TrafficAccessToken: "tok-keep",
		MaskRequestHost:    "localhost:${PORT}",
		ContainerToHostPorts: map[string]string{
			"49999": "20002",
		},
	}
	getSandboxProxyMapFn = func(_ context.Context, sandboxID string) (*proxytypes.SandboxProxyMap, bool) {
		if sandboxID != "sb-1" {
			return nil, false
		}
		return prev, true
	}

	var stored *proxytypes.SandboxProxyMap
	rewriteSandboxProxyMapFn = func(_ context.Context, proxy *proxytypes.SandboxProxyMap) error {
		stored = proxy
		return nil
	}

	cfg := config.GetConfig()
	if cfg == nil {
		t.Fatal("config not initialized")
	}
	prevEnable := false
	if cfg.CubeletConf != nil {
		prevEnable = cfg.CubeletConf.EnableExposedPort
		cfg.CubeletConf.EnableExposedPort = true
		defer func() { cfg.CubeletConf.EnableExposedPort = prevEnable }()
	}

	err := refreshProxyMapAfterResume(context.Background(), "sb-1", "node-1", "10.0.0.1", &cubebox.RunCubeSandboxResponse{
		SandboxIP: "192.168.1.62",
		PortMappings: []*cubebox.PortMapping{
			{ContainerPort: 49999, HostPort: 20010},
		},
	})
	if err != nil {
		t.Fatalf("refreshProxyMapAfterResume: %v", err)
	}
	if stored == nil {
		t.Fatal("expected proxy rewrite")
	}
	if stored.HostID != "node-1" {
		t.Fatalf("HostID=%q, want node-1", stored.HostID)
	}
	if stored.SandboxIP != "192.168.1.62" {
		t.Fatalf("SandboxIP=%q, want 192.168.1.62", stored.SandboxIP)
	}
	if stored.HostIP != "10.0.0.1" {
		t.Fatalf("HostIP=%q, want 10.0.0.1", stored.HostIP)
	}
	if stored.TrafficAccessToken != "tok-keep" || stored.MaskRequestHost != "localhost:${PORT}" || stored.AllowPublicTraffic {
		t.Fatalf("traffic policy not preserved: %+v", stored)
	}
	if stored.CreatedAt != "111" {
		t.Fatalf("CreatedAt=%q, want 111", stored.CreatedAt)
	}
	if stored.ContainerToHostPorts["49999"] != "20010" {
		t.Fatalf("ports=%v, want 49999->20010", stored.ContainerToHostPorts)
	}
}

// TestRefreshProxyMapAfterResumeRetriesWrite: a transient write failure after
// Create succeeded must not leave the route on the origin node.
func TestRefreshProxyMapAfterResumeRetriesWrite(t *testing.T) {
	origGet := getSandboxProxyMapFn
	origSet := rewriteSandboxProxyMapFn
	t.Cleanup(func() {
		getSandboxProxyMapFn = origGet
		rewriteSandboxProxyMapFn = origSet
	})
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: "sb-1", AllowPublicTraffic: true}, true
	}

	tests := []struct {
		name      string
		failFirst int
		wantErr   bool
		wantCalls int
	}{
		{name: "recovers on the last attempt", failFirst: 2, wantCalls: 3},
		{name: "gives up after three attempts", failFirst: 3, wantErr: true, wantCalls: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			rewriteSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error {
				calls++
				if calls <= tt.failFirst {
					return errors.New("i/o timeout")
				}
				return nil
			}
			err := refreshProxyMapAfterResume(context.Background(), "sb-1", "node-1", "10.0.0.1",
				&cubebox.RunCubeSandboxResponse{SandboxIP: "192.168.1.62"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tt.wantErr)
			}
			if calls != tt.wantCalls {
				t.Fatalf("write attempts=%d, want %d", calls, tt.wantCalls)
			}
		})
	}
}

// TestRefreshProxyMapAfterResumeWritesBackLocalCache covers caching the new host.
func TestRefreshProxyMapAfterResumeWritesBackLocalCache(t *testing.T) {
	origGet := getSandboxProxyMapFn
	origSet := rewriteSandboxProxyMapFn
	t.Cleanup(func() {
		getSandboxProxyMapFn = origGet
		rewriteSandboxProxyMapFn = origSet
		localcache.DeleteSandboxCache("sb-1")
	})
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: "sb-1", AllowPublicTraffic: true}, true
	}
	rewriteSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error { return nil }

	localcache.SetSandboxCache("sb-1", &localcache.SandboxCache{
		SandboxID: "sb-1", HostID: "node-origin", HostIP: "10.0.0.1",
	})

	err := refreshProxyMapAfterResume(context.Background(), "sb-1", "node-2", "10.0.0.2",
		&cubebox.RunCubeSandboxResponse{SandboxIP: "192.168.1.62"})
	if err != nil {
		t.Fatalf("refreshProxyMapAfterResume: %v", err)
	}

	got := localcache.GetFreshSandboxCache("sb-1")
	if got == nil {
		t.Fatal("expected a fresh local cache entry after write")
	}
	if got.HostIP != "10.0.0.2" || got.HostID != "node-2" {
		t.Fatalf("got=%+v, want new host node-2/10.0.0.2", got)
	}
}

func TestRefreshProxyMapAfterResumeRequiresSandboxIP(t *testing.T) {
	origGet := getSandboxProxyMapFn
	origSet := rewriteSandboxProxyMapFn
	defer func() {
		getSandboxProxyMapFn = origGet
		rewriteSandboxProxyMapFn = origSet
	}()
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{HostIP: "10.0.0.1", SandboxID: "sb-1", AllowPublicTraffic: true}, true
	}
	rewriteSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error {
		t.Fatal("must not write without SandboxIP")
		return nil
	}
	err := refreshProxyMapAfterResume(context.Background(), "sb-1", "node-1", "10.0.0.1", &cubebox.RunCubeSandboxResponse{})
	if err == nil {
		t.Fatal("expected error for missing SandboxIP")
	}
}

// A missing or unreadable previous route must not be rewritten as public on
// explicit resume (GHSA-hpgp-wc8x-g8jq).
func TestRefreshProxyMapAfterResumeRejectsMissingRoute(t *testing.T) {
	origGet := getSandboxProxyMapFn
	origSet := rewriteSandboxProxyMapFn
	t.Cleanup(func() {
		getSandboxProxyMapFn = origGet
		rewriteSandboxProxyMapFn = origSet
	})
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return nil, false
	}
	rewriteSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error {
		t.Fatal("must not rewrite a route when the previous route is unavailable")
		return nil
	}
	if err := refreshProxyMapAfterResume(context.Background(), "sb-1", "node-2", "10.0.0.2",
		&cubebox.RunCubeSandboxResponse{SandboxIP: "192.168.1.62"}); err == nil {
		t.Fatal("expected an error when the previous proxy route is unavailable")
	}
}
