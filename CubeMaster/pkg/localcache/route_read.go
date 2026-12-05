// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

// RouteReadState classifies a shared-route read.
type RouteReadState uint8

const (
	RouteReadInconclusive RouteReadState = iota
	RouteReadFound
	RouteReadGone
)

// ReadProxyRoute classifies the shared route under the read breaker.
func ReadProxyRoute(ctx context.Context, sandboxID string) (*types.SandboxProxyMap, RouteReadState) {
	if !RouteReadAllowed() {
		return nil, RouteReadInconclusive
	}
	var (
		pm *types.SandboxProxyMap
		ok bool
	)
	if !RouteReadBounded(ctx, func() { pm, ok = GetSandboxProxyMap(ctx, sandboxID) }) {
		return nil, RouteReadInconclusive
	}
	if ok && pm != nil && (pm.HostID != "" || pm.HostIP != "") {
		return pm, RouteReadFound
	}
	if !RouteReadHealthy() {
		return nil, RouteReadInconclusive
	}
	var (
		absent  bool
		absentE error
	)
	if !RouteReadBounded(ctx, func() { absent, absentE = ProxyRouteAbsent(ctx, sandboxID) }) {
		return nil, RouteReadInconclusive
	}
	if absentE != nil {
		return nil, RouteReadInconclusive
	}
	if absent {
		return nil, RouteReadGone
	}
	return nil, RouteReadInconclusive
}
