// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rediskey

import "testing"

func TestSandboxRouteOwnerKeys(t *testing.T) {
	if got, want := SandboxRouteOwnerHostPort(RouteOwnerNodeIP, "10.0.0.1", "20003"),
		"cube:v1:master:sandbox:route-owner:hostport:ip:10.0.0.1:20003"; got != want {
		t.Fatalf("SandboxRouteOwnerHostPort = %q, want %q", got, want)
	}
	if got, want := SandboxRouteOwnerHostPort(RouteOwnerNodeID, "node-1", "20003"),
		"cube:v1:master:sandbox:route-owner:hostport:id:node-1:20003"; got != want {
		t.Fatalf("SandboxRouteOwnerHostPort = %q, want %q", got, want)
	}
	if got, want := SandboxRouteOwnerVMIP(RouteOwnerNodeIP, "10.0.0.1", "192.168.0.5"),
		"cube:v1:master:sandbox:route-owner:vmip:ip:10.0.0.1:192.168.0.5"; got != want {
		t.Fatalf("SandboxRouteOwnerVMIP = %q, want %q", got, want)
	}
	if got, want := SandboxRouteOwnerVMIP(RouteOwnerNodeID, "node-1", "192.168.0.5"),
		"cube:v1:master:sandbox:route-owner:vmip:id:node-1:192.168.0.5"; got != want {
		t.Fatalf("SandboxRouteOwnerVMIP = %q, want %q", got, want)
	}
}
