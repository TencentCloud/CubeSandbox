// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package rediskey centralizes Redis key construction so every key shares a
// unified namespace ("cube:{ver}:{scope}:{resource}[:{sub}]:{id}") instead of
// scattered string literals.
//
// Writes use the new namespaced keys only. Reads try the new key first and
// fall back to the legacy key so a simultaneous CubeMaster/CubeProxy upgrade
// can still see data written before the cutover.
//
// See docs/architecture/redis-key-spec.md for the full convention.
package rediskey

import "strings"

const (
	// Prefix is the fixed product namespace guarding against collisions with
	// third-party keys in the shared Redis instance.
	Prefix = "cube"
	// Version is the schema version; bump only on breaking value-structure
	// changes (adding fields / Hash members does not require a bump).
	Version = "v1"

	// ScopeMaster marks data read/written only by CubeMaster.
	ScopeMaster = "master"
	// ScopeProxy marks data private to CubeProxy.
	ScopeProxy = "proxy"
	// ScopeAPI marks data private to CubeAPI (reserved, not yet used).
	ScopeAPI = "api"
	// ScopeShared marks cross-service contracts (renaming needs coordination).
	ScopeShared = "shared"
)

func join(segs ...string) string { return strings.Join(segs, ":") }

// ---- standard key builders ----

// NodeEndpoint maps stable node identity to its current IP.
func NodeEndpoint() string { return join(Prefix, Version, ScopeShared, "node", "endpoint") }

// NodeMetric is the per-node resource metric Hash key.
func NodeMetric(nodeID string) string {
	return join(Prefix, Version, ScopeMaster, "node", "metric", nodeID)
}

// SandboxProxy is the sandbox proxy routing Hash key, shared with CubeProxy.
func SandboxProxy(sandboxID string) string {
	return join(Prefix, Version, ScopeShared, "sandbox", "proxy", sandboxID)
}

// SandboxName maps a caller-specified stable routing name to its sandbox_id
// (issue #2005). Written by CubeMaster on create, deleted on destroy only
// when the mapping still points at the deleting sandbox (compare-and-delete,
// so a kill+recreate race cannot wipe the new owner's mapping). Shared with
// CubeProxy, which resolves name routes through it.
func SandboxName(name string) string {
	return join(Prefix, Version, ScopeShared, "sandbox", "name", name)
}

// InstanceInfo is the instance metadata Hash key.
func InstanceInfo(insID string) string {
	return join(Prefix, Version, ScopeMaster, "instance", "info", insID)
}

// DescribeTask is the async describe-task result Hash key.
func DescribeTask(taskID string) string {
	return join(Prefix, Version, ScopeMaster, "task", "describe", taskID)
}

// InstanceMeta is the generic instance metadata key (string/list).
func InstanceMeta(objs ...string) string {
	return join(append([]string{Prefix, Version, ScopeMaster, "instance", "meta"}, objs...)...)
}

// SandboxLifecycleMeta is the global HSet of sandbox lifecycle snapshots.
func SandboxLifecycleMeta() string {
	return join(Prefix, Version, ScopeShared, "sandbox", "lifecycle", "meta")
}

// CubeProxyRegistry is the Hash of live CubeProxy replica endpoints
// (proxy_id → JSON {admin_url,...}). Written by CubeProxy; read by CubeMaster.
func CubeProxyRegistry() string {
	return join(Prefix, Version, ScopeShared, "cube_proxy", "registry")
}

// CubeProxyHeartbeat is the Sorted Set of CubeProxy replica heartbeats
// (score=unix_ms, member=proxy_id).
func CubeProxyHeartbeat() string {
	return join(Prefix, Version, ScopeShared, "cube_proxy", "heartbeat")
}

// Route owner indexes name a node by its node ID (the route's HostID) or by
// the HostIP written in the route. Every address is indexed under both.
const (
	RouteOwnerNodeID = "id"
	RouteOwnerNodeIP = "ip"
)

// SandboxRouteOwnerHostPort records which sandbox currently owns hostPort on a
// node. nodeKind is RouteOwnerNodeID or RouteOwnerNodeIP and node the node ID
// or HostIP. Value: "{sandboxID}|{containerPort}".
// Format: cube:v1:master:sandbox:route-owner:hostport:{id|ip}:{node}:{hostPort}
func SandboxRouteOwnerHostPort(nodeKind, node, hostPort string) string {
	return join(Prefix, Version, ScopeMaster, "sandbox", "route-owner", "hostport", nodeKind, node, hostPort)
}

// SandboxRouteOwnerVMIP records which sandbox currently owns sandboxIP on a
// node, named as in SandboxRouteOwnerHostPort. Value: "{sandboxID}".
// Format: cube:v1:master:sandbox:route-owner:vmip:{id|ip}:{node}:{sandboxIP}
func SandboxRouteOwnerVMIP(nodeKind, node, sandboxIP string) string {
	return join(Prefix, Version, ScopeMaster, "sandbox", "route-owner", "vmip", nodeKind, node, sandboxIP)
}

// LockSandbox is the Master op lock for pause / resume / delete on one sandbox.
// Format: cube:v1:master:lock:sandbox:{sandboxID}
func LockSandbox(sandboxID string) string {
	return join(Prefix, Version, ScopeMaster, "lock", "sandbox", sandboxID)
}

// SandboxRouteEvents is the Master-private stream of route invalidation hints.
func SandboxRouteEvents() string {
	return join(Prefix, Version, ScopeMaster, "sandbox", "route", "events")
}

// ---- legacy key builders (read fallback / delete cleanup only) ----

// LegacyNodeMetric is the bare node ID used before namespacing.
func LegacyNodeMetric(nodeID string) string { return nodeID }

// LegacySandboxProxy is the pre-standardization sandbox proxy key.
func LegacySandboxProxy(sandboxID string) string { return "bypass_host_proxy:" + sandboxID }

// LegacyInstanceInfo is the pre-standardization instance info key.
func LegacyInstanceInfo(insID string) string { return "cube_instance_info:" + insID }

// LegacyDescribeTask is the pre-standardization describe-task key.
func LegacyDescribeTask(taskID string) string { return "describetask:" + taskID }

// LegacyInstanceMeta is the pre-standardization metadata key.
func LegacyInstanceMeta(objs ...string) string {
	return join(append([]string{"instance", "metadata"}, objs...)...)
}

// ReadKeysWithFallback returns the key try-order for reads: new first, legacy
// second. Used while legacy keys may still exist in Redis after upgrade.
func ReadKeysWithFallback(newKey, legacyKey string) []string {
	return []string{newKey, legacyKey}
}

// DeleteKeys returns both the new and legacy keys so teardown removes residue
// from either naming generation.
func DeleteKeys(newKey, legacyKey string) []string {
	return []string{newKey, legacyKey}
}
