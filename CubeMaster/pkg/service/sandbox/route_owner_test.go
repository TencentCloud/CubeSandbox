// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"reflect"
	"testing"

	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

func stubRouteOwner(t *testing.T, evictions []localcache.RouteEviction, claimErr error, purgeErr error) *[]string {
	t.Helper()
	oldClaim, oldPurge := claimSandboxProxyMapFn, purgeProxyBackendCacheFn
	t.Cleanup(func() { claimSandboxProxyMapFn, purgeProxyBackendCacheFn = oldClaim, oldPurge })
	claimSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) ([]localcache.RouteEviction, error) {
		return evictions, claimErr
	}
	var purged []string
	purgeProxyBackendCacheFn = func(_ context.Context, sandboxID, nodeIP string) error {
		purged = append(purged, sandboxID+"@"+nodeIP)
		return purgeErr
	}
	return &purged
}

func TestPublishSandboxProxyMapPurgesEachDisplacedSandboxOnce(t *testing.T) {
	purged := stubRouteOwner(t, []localcache.RouteEviction{
		{SandboxID: "sb-a", NodeIP: "10.0.0.1", Kind: "hostport", Address: "20000"},
		{SandboxID: "sb-a", NodeIP: "10.0.0.1", Kind: "vmip", Address: "192.168.0.5"},
		{SandboxID: "sb-c", NodeIP: "10.0.0.1", Kind: "hostport", Address: "20001"},
	}, nil, nil)

	if err := publishSandboxProxyMap(context.Background(), &proxytypes.SandboxProxyMap{SandboxID: "sb-b"}); err != nil {
		t.Fatalf("publishSandboxProxyMap: %v", err)
	}
	if want := []string{"sb-a@10.0.0.1", "sb-c@10.0.0.1"}; !reflect.DeepEqual(*purged, want) {
		t.Fatalf("purged = %v, want %v", *purged, want)
	}
}

func TestPublishSandboxProxyMapPurgesEvenWhenWriteFails(t *testing.T) {
	writeErr := errors.New("redis down")
	purged := stubRouteOwner(t, []localcache.RouteEviction{{SandboxID: "sb-a", NodeIP: "10.0.0.1"}}, writeErr, nil)

	err := publishSandboxProxyMap(context.Background(), &proxytypes.SandboxProxyMap{SandboxID: "sb-b"})
	if !errors.Is(err, writeErr) {
		t.Fatalf("err = %v, want %v", err, writeErr)
	}
	if len(*purged) != 1 {
		t.Fatalf("displaced sandbox not purged after a partial write: %v", *purged)
	}
}

func TestPublishSandboxProxyMapIgnoresPurgeFailure(t *testing.T) {
	stubRouteOwner(t, []localcache.RouteEviction{{SandboxID: "sb-a", NodeIP: "10.0.0.1"}}, nil, errors.New("proxy unreachable"))

	if err := publishSandboxProxyMap(context.Background(), &proxytypes.SandboxProxyMap{SandboxID: "sb-b"}); err != nil {
		t.Fatalf("a purge failure must not fail the route write: %v", err)
	}
}
