// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"net"
	"strconv"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

// RouteReadState is the outcome of a shared route read.
type RouteReadState uint8

const (
	RouteReadInconclusive RouteReadState = iota
	RouteReadFound
	RouteReadGone
)

// ReadProxyRoute reads the shared route under the read breaker.
func ReadProxyRoute(ctx context.Context, sandboxID string) (*types.SandboxProxyMap, RouteReadState) {
	return ReadProxyRouteWith(ctx, sandboxID, true, GetSandboxProxyMap)
}

// ReadProxyRouteWith adds a getter seam and lets a caller skip the absent-key
// confirmation when it has nothing to tombstone.
func ReadProxyRouteWith(ctx context.Context, sandboxID string, confirmGone bool,
	getProxy func(context.Context, string) (*types.SandboxProxyMap, bool)) (*types.SandboxProxyMap, RouteReadState) {
	if !RouteReadAllowed() {
		return nil, RouteReadInconclusive
	}
	var (
		pm *types.SandboxProxyMap
		ok bool
	)
	if !RouteReadBounded(ctx, func() { pm, ok = getProxy(ctx, sandboxID) }) {
		return nil, RouteReadInconclusive
	}
	if ok && pm != nil && pm.HostIP != "" {
		return pm, RouteReadFound
	}
	if !confirmGone || !RouteReadHealthy() {
		return nil, RouteReadInconclusive
	}
	var gone bool
	if !RouteReadBounded(ctx, func() { gone = ProxyRouteGone(ctx, sandboxID) }) {
		return nil, RouteReadInconclusive
	}
	if gone {
		return nil, RouteReadGone
	}
	return nil, RouteReadInconclusive
}

// RouteTargetsNode reports whether route dials nodeID/nodeIP.
// Legacy routes without HostID match by IP.
func RouteTargetsNode(route *types.SandboxProxyMap, nodeID, nodeIP string) bool {
	if route == nil || route.HostIP != nodeIP {
		return false
	}
	if route.HostID != "" && route.HostID != nodeID {
		return false
	}
	if net.ParseIP(route.SandboxIP) != nil {
		return true
	}
	for containerPort, hostPort := range route.ContainerToHostPorts {
		container, containerErr := strconv.ParseUint(containerPort, 10, 16)
		host, hostErr := strconv.ParseUint(hostPort, 10, 16)
		if containerErr == nil && hostErr == nil && container != 0 && host != 0 {
			return true
		}
	}
	return false
}
