// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/gomodule/redigo/redis"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapredis"
)

// Route ownership
//
// CubeProxy dials a sandbox at nodeIP:hostPort (cross-node) or at
// SandboxIP:containerPort (same node). Cubelet hands those addresses out
// again after a node reboot, after a node is replaced on the same IP, and to
// new sandboxes while an earlier one is paused. A route left behind for the
// earlier owner would then send its traffic to the new sandbox.
//
// Every route write therefore claims its addresses in owner indexes. Each
// address is indexed twice on its node: under the route's HostID and under
// its HostIP. CubeProxy dials node_endpoint[HostID] and falls back to HostIP
// when that node ID has no endpoint, so a stale route reaches an address
// through either: the same node back on a new IP, or another node taking over
// the old IP. A claim through either index evicts the old owner. The cost:
// when a live node moves to a new IP and another live node takes over the old
// one, a sandbox on the first node can be evicted by a claim on the second.
// It answers 502 until its route is rewritten (pause and resume it, or
// recreate it); it never reaches the wrong sandbox.
//
// When an address is already owned by another sandbox whose route still
// points at it, that sandbox loses all of its dial fields (every
// container-port mapping and SandboxIP). Its identity and access fields stay:
// Resume inherits AllowPublicTraffic / TrafficAccessToken from them and
// Delete locates the node through HostIP. CubeProxy answers 502 "The sandbox
// was not found" for a route without dial fields.
//
// Each step is a single-key Redis operation so it works on Redis Cluster.

const (
	routeOwnerKindHostPort = "hostport"
	routeOwnerKindVMIP     = "vmip"

	routeFieldHostIP    = "HostIP"
	routeFieldHostID    = "HostID"
	routeFieldSandboxIP = "SandboxIP"

	// stripRouteDialFieldsScript removes every dial field (numeric
	// container-port fields and SandboxIP) from one route Hash, but only while
	// the node field and the checked field still hold the values the caller
	// verified. A sandbox that has meanwhile rewritten its route keeps it.
	//
	// KEYS[1] route key; ARGV[1] node field (HostID or HostIP); ARGV[2] its
	// expected value; ARGV[3] checked field; ARGV[4] its expected value.
	// Returns the number of fields removed.
	stripRouteDialFieldsScript = `
if redis.call('HGET', KEYS[1], ARGV[1]) ~= ARGV[2] then return 0 end
if redis.call('HGET', KEYS[1], ARGV[3]) ~= ARGV[4] then return 0 end
local del = {}
for _, k in ipairs(redis.call('HKEYS', KEYS[1])) do
  if k == 'SandboxIP' or string.match(k, '^%d+$') then del[#del + 1] = k end
end
if #del > 0 then redis.call('HDEL', KEYS[1], unpack(del)) end
return #del
`

	// compareAndDeleteScript deletes KEYS[1] only while it still holds
	// ARGV[1], so releasing an owner index never drops a newer owner's claim.
	compareAndDeleteScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
`
)

var containerPortFieldRE = regexp.MustCompile(`^[0-9]+$`)

// writeSandboxRouteFn atomically replaces a route's fields. Indirection keeps
// the release-after-write ordering testable without a failing Redis.
var writeSandboxRouteFn = func(ctx context.Context, key string, proxyInfo *types.SandboxProxyMap) error {
	return l.setByPassProsyToRedis(ctx, key, proxyInfo)
}

var (
	routeOwnerEvictionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cube_route_owner_evictions_total",
		Help: "Sandbox routes whose dial fields were removed because another sandbox claimed one of their addresses, by address kind and by the node index (id: HostID, ip: HostIP) that matched.",
	}, []string{"kind", "node"})
	routeOwnerStaleClaimsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cube_route_owner_stale_claims_total",
		Help: "Owner index entries whose recorded owner no longer routes to the address, by address kind and node index (id: HostID, ip: HostIP).",
	}, []string{"kind", "node"})
)

// RouteEviction describes a sandbox whose dial fields were removed because
// Claimant now owns one of its data-plane addresses.
type RouteEviction struct {
	SandboxID string
	Claimant  string
	// NodeIP is the evicted sandbox's node IP, used to reach CubeProxy when
	// no replica is registered.
	NodeIP string
	// Kind is "hostport" or "vmip"; Address is the host port or sandbox IP.
	Kind    string
	Address string
}

type routeClaim struct {
	key   string
	value string
	kind  string
	// nodeKind is rediskey.RouteOwnerNodeID or rediskey.RouteOwnerNodeIP;
	// node is the HostID or HostIP it names.
	nodeKind string
	node     string
	// field is the route Hash field that holds address for the owner.
	field   string
	address string
}

// routeNodeField is the route Hash field an owner index's node refers to.
func routeNodeField(nodeKind string) string {
	if nodeKind == rediskey.RouteOwnerNodeID {
		return routeFieldHostID
	}
	return routeFieldHostIP
}

// buildRouteClaims lists the owner indexes a route on the node hostID /
// hostIP occupies: every address once per non-empty node identity.
func buildRouteClaims(sandboxID, hostID, hostIP, sandboxIP string, ports map[string]string) []routeClaim {
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	hostIP = strings.TrimSpace(hostIP)
	if sandboxID == "" || (hostID == "" && hostIP == "") {
		return nil
	}
	type nodeRef struct{ kind, node string }
	var nodes []nodeRef
	if hostID != "" {
		nodes = append(nodes, nodeRef{rediskey.RouteOwnerNodeID, hostID})
	}
	if hostIP != "" {
		nodes = append(nodes, nodeRef{rediskey.RouteOwnerNodeIP, hostIP})
	}
	claims := make([]routeClaim, 0, (len(ports)+1)*len(nodes))
	add := func(kind, field, address, value string) {
		for _, n := range nodes {
			key := rediskey.SandboxRouteOwnerHostPort(n.kind, n.node, address)
			if kind == routeOwnerKindVMIP {
				key = rediskey.SandboxRouteOwnerVMIP(n.kind, n.node, address)
			}
			claims = append(claims, routeClaim{
				key:      key,
				value:    value,
				kind:     kind,
				nodeKind: n.kind,
				node:     n.node,
				field:    field,
				address:  address,
			})
		}
	}
	for containerPort, hostPort := range ports {
		containerPort = strings.TrimSpace(containerPort)
		hostPort = strings.TrimSpace(hostPort)
		if !containerPortFieldRE.MatchString(containerPort) || hostPort == "" {
			continue
		}
		add(routeOwnerKindHostPort, containerPort, hostPort, sandboxID+"|"+containerPort)
	}
	if ip := strings.TrimSpace(sandboxIP); ip != "" {
		add(routeOwnerKindVMIP, routeFieldSandboxIP, ip, sandboxID)
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].key < claims[j].key })
	return claims
}

// routeClaimsFromHash lists the claims of a raw route Hash.
func routeClaimsFromHash(sandboxID string, fields map[string]string) []routeClaim {
	if len(fields) == 0 {
		return nil
	}
	ports := make(map[string]string)
	for k, v := range fields {
		if containerPortFieldRE.MatchString(k) {
			ports[k] = v
		}
	}
	return buildRouteClaims(sandboxID, fields[routeFieldHostID], fields[routeFieldHostIP], fields[routeFieldSandboxIP], ports)
}

// parseRouteOwner returns the owning sandbox and the route field holding the
// address from an owner index value.
func parseRouteOwner(kind, value string) (owner, field string) {
	if kind == routeOwnerKindVMIP {
		return strings.TrimSpace(value), routeFieldSandboxIP
	}
	owner, field, _ = strings.Cut(value, "|")
	return strings.TrimSpace(owner), strings.TrimSpace(field)
}

func readRouteHash(key string) (map[string]string, error) {
	fields, err := redis.StringMap(wrapredis.GetRedis().Do("HGETALL", key))
	if err != nil && !errors.Is(err, redis.ErrNil) {
		return nil, err
	}
	return fields, nil
}

// ReadPublishedRoute bypasses the process cache; lifecycle decisions must
// observe revoked routes even when this replica missed an invalidation.
func ReadPublishedRoute(sandboxID string) (map[string]string, error) {
	if r := wrapredis.GetRedis(); r == nil || r.RedisConnPool == nil {
		return nil, errors.New("route store unavailable")
	}
	return readRouteHash(rediskey.SandboxProxy(sandboxID))
}

// PublishedNodeIP resolves only the current NodeID endpoint; no historical IP fallback.
func PublishedNodeIP(nodeID string) (string, error) {
	r := wrapredis.GetRedis()
	if r == nil || r.RedisConnPool == nil || nodeID == "" {
		return "", errors.New("node endpoint unavailable")
	}
	return redis.String(r.Do("HGET", rediskey.NodeEndpoint(), nodeID))
}

func sandboxRouteKeys(sandboxID string) []string {
	return []string{rediskey.SandboxProxy(sandboxID)}
}

// currentRouteClaims lists the claims of sandboxID's stored route. Read errors are logged; the caller only uses the result to
// release claims, which a later write or delete retries.
func currentRouteClaims(ctx context.Context, sandboxID string) []routeClaim {
	var claims []routeClaim
	for _, key := range sandboxRouteKeys(sandboxID) {
		fields, err := readRouteHash(key)
		if err != nil {
			log.G(ctx).Warnf("route owner: read %s: %v", key, err)
			continue
		}
		claims = append(claims, routeClaimsFromHash(sandboxID, fields)...)
	}
	return claims
}

// releaseRouteClaims drops index entries that still name their owner.
func releaseRouteClaims(ctx context.Context, claims []routeClaim) {
	for _, c := range claims {
		if _, err := wrapredis.GetRedis().Do("EVAL", compareAndDeleteScript, 1, c.key, c.value); err != nil {
			log.G(ctx).Warnf("route owner: release %s: %v", c.key, err)
		}
	}
}

// stripRouteDialFields removes the dial fields of the route stored at key
// while nodeField still equals node and field still equals value.
func stripRouteDialFields(key, nodeField, node, field, value string) (int, error) {
	return redis.Int(wrapredis.GetRedis().Do("EVAL", stripRouteDialFieldsScript, 1, key, nodeField, node, field, value))
}

// evictRouteOwner removes the dial fields of owner when its route still sends
// claim.address on claim's node to it. A stale index entry (the owner has
// moved on) is reported but leaves the owner alone.
func evictRouteOwner(ctx context.Context, owner, field, claimant string, claim routeClaim) (*RouteEviction, error) {
	nodeField := routeNodeField(claim.nodeKind)
	evicted := false
	nodeIP := ""
	for _, key := range sandboxRouteKeys(owner) {
		fields, err := readRouteHash(key)
		if err != nil {
			return nil, fmt.Errorf("read route %s: %w", key, err)
		}
		if fields[nodeField] != claim.node || fields[field] != claim.address {
			continue
		}
		n, err := stripRouteDialFields(key, nodeField, claim.node, field, claim.address)
		if err != nil {
			return nil, fmt.Errorf("strip route %s: %w", key, err)
		}
		if n > 0 {
			evicted = true
			nodeIP = ResolveNodeIP(fields[routeFieldHostID], fields[routeFieldHostIP])
			// The stripped route no longer names any address, so a later
			// pause or delete cannot derive these indexes from it. Release
			// them now; the claimant overwrites the one it takes.
			releaseRouteClaims(ctx, routeClaimsFromHash(owner, fields))
		}
	}
	if !evicted {
		routeOwnerStaleClaimsTotal.WithLabelValues(claim.kind, claim.nodeKind).Inc()
		log.G(ctx).Debugf("route owner: %s %s on %s %s was indexed to %s, which no longer routes there",
			claim.kind, claim.address, claim.nodeKind, claim.node, owner)
		return nil, nil
	}
	routeOwnerEvictionsTotal.WithLabelValues(claim.kind, claim.nodeKind).Inc()
	log.G(ctx).Warnf("route owner: evicted dial fields of sandbox %s: %s %s on %s %s now belongs to %s",
		owner, claim.kind, claim.address, claim.nodeKind, claim.node, claimant)
	return &RouteEviction{
		SandboxID: owner,
		Claimant:  claimant,
		NodeIP:    nodeIP,
		Kind:      claim.kind,
		Address:   claim.address,
	}, nil
}

// routeOnNode reports whether a stored route points at the node hostID /
// hostIP: the same node ID, the same HostIP, or a HostID that currently
// resolves to hostIP.
func routeOnNode(fields map[string]string, hostID, hostIP string) bool {
	if hostID != "" && fields[routeFieldHostID] == hostID {
		return true
	}
	return hostIP != "" && (fields[routeFieldHostIP] == hostIP ||
		ResolveNodeIP(fields[routeFieldHostID], fields[routeFieldHostIP]) == hostIP)
}

// StripSandboxProxyDialFields removes every dial field of sandboxID's route
// while the route still points at the node hostID / hostIP, and releases the
// owner index entries those fields held. Identity and access fields stay for
// Resume. It reports whether any field was removed.
//
// Pause calls it once Cubelet has released the sandbox's host ports and
// sandbox IP: from then on the dial fields name addresses Cubelet may hand to
// another sandbox.
func StripSandboxProxyDialFields(ctx context.Context, sandboxID, hostID, hostIP string) (bool, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	hostIP = strings.TrimSpace(hostIP)
	if sandboxID == "" || (hostID == "" && hostIP == "") {
		return false, nil
	}
	stripped := false
	for _, key := range sandboxRouteKeys(sandboxID) {
		fields, err := readRouteHash(key)
		if err != nil {
			return stripped, fmt.Errorf("read route %s: %w", key, err)
		}
		routeHostIP := fields[routeFieldHostIP]
		if routeHostIP == "" || !routeOnNode(fields, hostID, hostIP) {
			continue
		}
		claims := routeClaimsFromHash(sandboxID, fields)
		n, err := stripRouteDialFields(key, routeFieldHostIP, routeHostIP, routeFieldHostIP, routeHostIP)
		if err != nil {
			return stripped, fmt.Errorf("strip route %s: %w", key, err)
		}
		if n > 0 {
			stripped = true
		}
		releaseRouteClaims(ctx, claims)
	}
	return stripped, nil
}

// ClaimSandboxProxyMap writes proxyInfo as the only route to its data-plane
// addresses. A sandbox still routed to one of them loses its dial fields and
// is returned so the caller can purge CubeProxy caches. Addresses the
// sandbox held before this write and no longer uses are released.
//
// The returned evictions are valid even when err is non-nil.
func ClaimSandboxProxyMap(ctx context.Context, proxyInfo *types.SandboxProxyMap) ([]RouteEviction, error) {
	if proxyInfo == nil || strings.TrimSpace(proxyInfo.SandboxID) == "" {
		return nil, errors.New("sandbox proxy map requires a sandbox id")
	}
	sandboxID := proxyInfo.SandboxID
	claims := buildRouteClaims(sandboxID, proxyInfo.HostID, proxyInfo.HostIP, proxyInfo.SandboxIP, proxyInfo.ContainerToHostPorts)
	// The stored route's claims are the indexes to release after the write.
	routeKey := rediskey.SandboxProxy(sandboxID)
	oldFields, err := readRouteHash(routeKey)
	if err != nil {
		return nil, fmt.Errorf("read route %s: %w", routeKey, err)
	}
	previous := routeClaimsFromHash(sandboxID, oldFields)

	var evictions []RouteEviction
	// An evicted sandbox has no dial field left, so the other index of the
	// same address (or any further address) has nothing more to evict.
	evicted := make(map[string]bool)
	for _, claim := range claims {
		current, err := redis.String(wrapredis.GetRedis().Do("GET", claim.key))
		if err != nil && !errors.Is(err, redis.ErrNil) {
			return evictions, fmt.Errorf("read route owner %s: %w", claim.key, err)
		}
		if current != "" && current != claim.value {
			owner, field := parseRouteOwner(claim.kind, current)
			if owner != "" && owner != sandboxID && field != "" && !evicted[owner] {
				ev, err := evictRouteOwner(ctx, owner, field, sandboxID, claim)
				if err != nil {
					// Leave the index naming the old owner so a retry
					// verifies and evicts again.
					return evictions, fmt.Errorf("evict route owner %s of %s: %w", owner, claim.key, err)
				}
				if ev != nil {
					evicted[owner] = true
					evictions = append(evictions, *ev)
				}
			}
		}
		if _, err := wrapredis.GetRedis().Do("SET", claim.key, claim.value); err != nil {
			return evictions, fmt.Errorf("claim route owner %s: %w", claim.key, err)
		}
	}

	// The write removes every dial field the new route does not carry, so the
	// old address of a dropped or changed field is no longer served once it
	// succeeds. Release previous claims only then: if it fails, they still
	// guard addresses the stored route may serve.
	if err := writeSandboxRouteFn(ctx, routeKey, proxyInfo); err != nil {
		return evictions, err
	}
	keep := make(map[string]string, len(claims))
	for _, c := range claims {
		keep[c.key] = c.value
	}
	var released []routeClaim
	for _, c := range previous {
		if keep[c.key] != c.value {
			released = append(released, c)
		}
	}
	releaseRouteClaims(ctx, released)
	return evictions, nil
}
