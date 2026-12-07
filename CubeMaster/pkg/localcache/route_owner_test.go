// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"context"
	"errors"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/rediskey"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

const (
	testNodeIP = "10.0.0.1"
	testHostID = "node-1"
)

func ipPortKey(hostIP, hostPort string) string {
	return rediskey.SandboxRouteOwnerHostPort(rediskey.RouteOwnerNodeIP, hostIP, hostPort)
}

func idPortKey(hostID, hostPort string) string {
	return rediskey.SandboxRouteOwnerHostPort(rediskey.RouteOwnerNodeID, hostID, hostPort)
}

func ipVMIPKey(hostIP, sandboxIP string) string {
	return rediskey.SandboxRouteOwnerVMIP(rediskey.RouteOwnerNodeIP, hostIP, sandboxIP)
}

func idVMIPKey(hostID, sandboxIP string) string {
	return rediskey.SandboxRouteOwnerVMIP(rediskey.RouteOwnerNodeID, hostID, sandboxIP)
}

// portKeys and vmipKeys list both owner indexes of an address on the test node.
func portKeys(hostPort string) []string {
	return []string{idPortKey(testHostID, hostPort), ipPortKey(testNodeIP, hostPort)}
}

func vmipKeys(sandboxIP string) []string {
	return []string{idVMIPKey(testHostID, sandboxIP), ipVMIPKey(testNodeIP, sandboxIP)}
}

func setupRouteOwnerTest(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	mr := ensureTestMiniredis(t)
	t.Cleanup(ResetNodeCacheForTest())
	return mr
}

func restrictedRoute(sandboxID, sandboxIP string, ports map[string]string) *proxytypes.SandboxProxyMap {
	return &proxytypes.SandboxProxyMap{
		HostID:               testHostID,
		HostIP:               testNodeIP,
		SandboxID:            sandboxID,
		SandboxIP:            sandboxIP,
		CreatedAt:            "100",
		AllowPublicTraffic:   false,
		TrafficAccessToken:   "token-" + sandboxID,
		MaskRequestHost:      "localhost:8000",
		ContainerToHostPorts: ports,
	}
}

func mustClaim(t *testing.T, p *proxytypes.SandboxProxyMap) []RouteEviction {
	t.Helper()
	evictions, err := ClaimSandboxProxyMap(context.Background(), p)
	if err != nil {
		t.Fatalf("ClaimSandboxProxyMap(%s): %v", p.SandboxID, err)
	}
	return evictions
}

func routeFields(t *testing.T, mr *miniredis.Miniredis, key string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if !mr.Exists(key) {
		return out
	}
	fields, err := mr.HKeys(key)
	if err != nil {
		t.Fatalf("HKeys %s: %v", key, err)
	}
	for _, f := range fields {
		out[f] = mr.HGet(key, f)
	}
	return out
}

func assertDialFieldsStripped(t *testing.T, mr *miniredis.Miniredis, sandboxID string) {
	t.Helper()
	fields := routeFields(t, mr, rediskey.SandboxProxy(sandboxID))
	for f := range fields {
		if f == routeFieldSandboxIP || containerPortFieldRE.MatchString(f) {
			t.Fatalf("dial field %q of %s survived eviction: %#v", f, sandboxID, fields)
		}
	}
	for _, f := range []string{"HostIP", "AllowPublicTraffic", "TrafficAccessToken", "MaskRequestHost", "CreatedAt"} {
		if _, ok := fields[f]; !ok {
			t.Fatalf("identity field %q of %s was removed: %#v", f, sandboxID, fields)
		}
	}
	if fields["AllowPublicTraffic"] != "false" || fields["TrafficAccessToken"] != "token-"+sandboxID {
		t.Fatalf("access fields of %s changed: %#v", sandboxID, fields)
	}
}

func TestClaimSandboxProxyMapEvictsHostPortOwner(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000", "49983": "20001"}))

	staleBefore := testutil.ToFloat64(routeOwnerStaleClaimsTotal.WithLabelValues(routeOwnerKindHostPort, rediskey.RouteOwnerNodeIP))
	evictions := mustClaim(t, restrictedRoute("sb-b", "192.168.0.9", map[string]string{"9000": "20000"}))

	// Both indexes of 20000 name sb-a; the second must not evict again or
	// count sb-a, already stripped, as a stale owner.
	if got := testutil.ToFloat64(routeOwnerStaleClaimsTotal.WithLabelValues(routeOwnerKindHostPort, rediskey.RouteOwnerNodeIP)); got != staleBefore {
		t.Fatalf("stale claims grew by %v on the second index of an evicted owner", got-staleBefore)
	}
	if len(evictions) != 1 || evictions[0].SandboxID != "sb-a" || evictions[0].Claimant != "sb-b" ||
		evictions[0].Kind != routeOwnerKindHostPort || evictions[0].Address != "20000" || evictions[0].NodeIP != testNodeIP {
		t.Fatalf("evictions = %#v", evictions)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
	if got := mr.HGet(rediskey.SandboxProxy("sb-b"), "9000"); got != "20000" {
		t.Fatalf("sb-b route port 9000 = %q, want 20000", got)
	}
	for _, key := range portKeys("20000") {
		if got, _ := mr.Get(key); got != "sb-b|9000" {
			t.Fatalf("owner index %s = %q, want sb-b|9000", key, got)
		}
	}
	// The evicted route still resolves for Resume / Delete.
	got, ok := GetSandboxProxyMap(context.Background(), "sb-a")
	if !ok || got.HostIP != testNodeIP || got.AllowPublicTraffic || got.SandboxIP != "" || len(got.ContainerToHostPorts) != 0 {
		t.Fatalf("evicted route view = %#v ok=%v", got, ok)
	}
}

// An evicted route keeps no address, so a later pause or delete cannot find
// its other owner indexes. Eviction must release them, or the no-TTL keys
// leak.
func TestClaimSandboxProxyMapReleasesEvictedOwnerIndexes(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000", "49983": "20001"}))

	mustClaim(t, restrictedRoute("sb-b", "192.168.0.9", map[string]string{"9000": "20000"}))

	for _, key := range append(portKeys("20001"), vmipKeys("192.168.0.5")...) {
		if mr.Exists(key) {
			t.Fatalf("owner index %s of the evicted sandbox leaked", key)
		}
	}
	for _, key := range portKeys("20000") {
		if got, _ := mr.Get(key); got != "sb-b|9000" {
			t.Fatalf("claimed index %s = %q, want sb-b|9000", key, got)
		}
	}
	// Deleting the evicted sandbox later has nothing left to release.
	if err := DeleteSandboxProxyMap(context.Background(), "sb-a"); err != nil {
		t.Fatalf("DeleteSandboxProxyMap: %v", err)
	}
	for _, key := range portKeys("20000") {
		if got, _ := mr.Get(key); got != "sb-b|9000" {
			t.Fatalf("delete of the evicted sandbox touched %s: %q", key, got)
		}
	}
}

func TestClaimSandboxProxyMapEvictsVMIPOwner(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))

	evictions := mustClaim(t, restrictedRoute("sb-b", "192.168.0.5", map[string]string{"8080": "20010"}))

	if len(evictions) != 1 || evictions[0].SandboxID != "sb-a" || evictions[0].Kind != routeOwnerKindVMIP {
		t.Fatalf("evictions = %#v", evictions)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
}

func TestClaimSandboxProxyMapWithoutPortsEvictsVMIPOwner(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000", "49983": "20001"}))

	// sb-b exposes no port, so its route carries only SandboxIP. Reusing
	// sb-a's sandbox IP must still evict sb-a: same-node CubeProxy dials
	// SandboxIP:containerPort for any port and would otherwise reach sb-b.
	evictions := mustClaim(t, restrictedRoute("sb-b", "192.168.0.5", nil))

	if len(evictions) != 1 || evictions[0].SandboxID != "sb-a" || evictions[0].Claimant != "sb-b" ||
		evictions[0].Kind != routeOwnerKindVMIP || evictions[0].Address != "192.168.0.5" {
		t.Fatalf("evictions = %#v", evictions)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
	for _, key := range vmipKeys("192.168.0.5") {
		if got, _ := mr.Get(key); got != "sb-b" {
			t.Fatalf("vmip owner index %s = %q, want sb-b", key, got)
		}
	}
	// sb-b claimed no host port; eviction released sb-a's host-port indexes,
	// so the next sandbox taking one of them claims it without evicting.
	for _, key := range portKeys("20000") {
		if mr.Exists(key) {
			t.Fatalf("hostport owner index %s of the evicted sb-a was not released", key)
		}
	}
	if evictions := mustClaim(t, restrictedRoute("sb-c", "192.168.0.9", map[string]string{"9000": "20000"})); len(evictions) != 0 {
		t.Fatalf("claim of a stripped route's port evicted %#v", evictions)
	}
}

func TestClaimSandboxProxyMapIgnoresOtherNodes(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))

	other := restrictedRoute("sb-b", "192.168.0.5", map[string]string{"8080": "20000"})
	other.HostID = "node-2"
	other.HostIP = "10.0.0.2"
	if evictions := mustClaim(t, other); len(evictions) != 0 {
		t.Fatalf("claim on another node evicted %#v", evictions)
	}
	if got := mr.HGet(rediskey.SandboxProxy("sb-a"), "8080"); got != "20000" {
		t.Fatalf("sb-a lost its route on another node's claim: 8080=%q", got)
	}
}

// The node came back on a new IP under the same node ID. CubeProxy dials the
// stale route through node_endpoint[HostID], i.e. the new IP, so a sandbox
// taking the port there must evict it through the node ID index.
func TestClaimSandboxProxyMapEvictsAcrossNodeIPChange(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))
	before := testutil.ToFloat64(routeOwnerEvictionsTotal.WithLabelValues(routeOwnerKindHostPort, rediskey.RouteOwnerNodeID))

	moved := restrictedRoute("sb-b", "192.168.0.9", map[string]string{"9000": "20000"})
	moved.HostIP = "10.0.0.9"
	evictions := mustClaim(t, moved)

	if len(evictions) != 1 || evictions[0].SandboxID != "sb-a" || evictions[0].Kind != routeOwnerKindHostPort {
		t.Fatalf("evictions = %#v", evictions)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
	if got := testutil.ToFloat64(routeOwnerEvictionsTotal.WithLabelValues(routeOwnerKindHostPort, rediskey.RouteOwnerNodeID)); got != before+1 {
		t.Fatalf("node ID evictions = %v, want %v", got, before+1)
	}
}

// Another node took over the IP. CubeProxy dials the stale route at its
// HostIP once its node ID has no endpoint, so a sandbox taking the port on the
// new node must evict it through the HostIP index.
func TestClaimSandboxProxyMapEvictsWhenAnotherNodeTakesOverIP(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))
	before := testutil.ToFloat64(routeOwnerEvictionsTotal.WithLabelValues(routeOwnerKindHostPort, rediskey.RouteOwnerNodeIP))

	replacement := restrictedRoute("sb-b", "192.168.0.9", map[string]string{"9000": "20000"})
	replacement.HostID = "node-2"
	evictions := mustClaim(t, replacement)

	if len(evictions) != 1 || evictions[0].SandboxID != "sb-a" || evictions[0].Kind != routeOwnerKindHostPort {
		t.Fatalf("evictions = %#v", evictions)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
	if got := testutil.ToFloat64(routeOwnerEvictionsTotal.WithLabelValues(routeOwnerKindHostPort, rediskey.RouteOwnerNodeIP)); got != before+1 {
		t.Fatalf("HostIP evictions = %v, want %v", got, before+1)
	}
}

// Index keys come from the route, not from this replica's node cache, so
// replicas that disagree on a node's current IP still write the same keys.
// Pause still finds the route through the node's current IP.
func TestRouteOwnerIndexesIgnoreNodeCache(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	UpsertNode(&node.Node{InsID: testHostID, IP: "10.0.0.50", Healthy: true})

	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))

	for _, key := range portKeys("20000") {
		if got, _ := mr.Get(key); got != "sb-a|8080" {
			t.Fatalf("owner index %s = %q, want sb-a|8080", key, got)
		}
	}
	if mr.Exists(ipPortKey("10.0.0.50", "20000")) {
		t.Fatal("owner index keyed by the cached node IP")
	}
	if stripped, err := StripSandboxProxyDialFields(context.Background(), "sb-a", "", "10.0.0.50"); err != nil || !stripped {
		t.Fatalf("strip through the current node IP = %v, %v", stripped, err)
	}
}

func TestClaimSandboxProxyMapSkipsStaleOwnerIndex(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))
	// sb-a has since moved to another port, but its old index entry remains.
	mr.HSet(rediskey.SandboxProxy("sb-a"), "8080", "20005")

	if evictions := mustClaim(t, restrictedRoute("sb-b", "192.168.0.9", map[string]string{"9000": "20000"})); len(evictions) != 0 {
		t.Fatalf("stale index evicted %#v", evictions)
	}
	if got := mr.HGet(rediskey.SandboxProxy("sb-a"), "8080"); got != "20005" {
		t.Fatalf("sb-a route changed by a stale claim: 8080=%q", got)
	}
	if got := mr.HGet(rediskey.SandboxProxy("sb-a"), "SandboxIP"); got != "192.168.0.5" {
		t.Fatalf("sb-a SandboxIP changed by a stale claim: %q", got)
	}
}

func TestClaimSandboxProxyMapReleasesOwnPreviousAddresses(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))

	// Resume rewrites the route with a fresh port and sandbox IP.
	if evictions := mustClaim(t, restrictedRoute("sb-a", "192.168.0.6", map[string]string{"8080": "20010"})); len(evictions) != 0 {
		t.Fatalf("self rewrite evicted %#v", evictions)
	}
	for _, key := range append(portKeys("20000"), vmipKeys("192.168.0.5")...) {
		if mr.Exists(key) {
			t.Fatalf("previous owner index %s was not released", key)
		}
	}
	for _, key := range portKeys("20010") {
		if got, _ := mr.Get(key); got != "sb-a|8080" {
			t.Fatalf("new owner index %s = %q", key, got)
		}
	}
	for _, key := range vmipKeys("192.168.0.6") {
		if got, _ := mr.Get(key); got != "sb-a" {
			t.Fatalf("new vmip owner index %s = %q", key, got)
		}
	}
}

func TestStripRouteDialFieldsScriptRequiresUnchangedRoute(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	key := rediskey.SandboxProxy("sb-a")
	mr.HSet(key, "HostID", testHostID, "HostIP", testNodeIP, "SandboxIP", "192.168.0.5", "8080", "20005")

	// The caller verified 8080=20000, but the sandbox has since moved.
	if n, err := stripRouteDialFields(key, routeFieldHostIP, testNodeIP, "8080", "20000"); err != nil || n != 0 {
		t.Fatalf("strip with stale value: n=%d err=%v", n, err)
	}
	// Or moved to another node, by HostIP or by node ID.
	if n, err := stripRouteDialFields(key, routeFieldHostIP, "10.0.0.2", "8080", "20005"); err != nil || n != 0 {
		t.Fatalf("strip with stale host IP: n=%d err=%v", n, err)
	}
	if n, err := stripRouteDialFields(key, routeFieldHostID, "node-2", "8080", "20005"); err != nil || n != 0 {
		t.Fatalf("strip with stale node ID: n=%d err=%v", n, err)
	}
	if got := mr.HGet(key, "8080"); got != "20005" {
		t.Fatalf("route changed by a refused strip: 8080=%q", got)
	}
	if n, err := stripRouteDialFields(key, routeFieldHostID, testHostID, "8080", "20005"); err != nil || n != 2 {
		t.Fatalf("strip with current values: n=%d err=%v", n, err)
	}
}

func TestDeleteSandboxProxyMapReleasesOnlyOwnClaims(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000", "49983": "20001"}))
	// Another sandbox already took over 20001 without going through a claim
	// (e.g. written by an older CubeMaster replica).
	takeover := ipPortKey(testNodeIP, "20001")
	mr.Set(takeover, "sb-b|9000")

	if err := DeleteSandboxProxyMap(context.Background(), "sb-a"); err != nil {
		t.Fatalf("DeleteSandboxProxyMap: %v", err)
	}
	if mr.Exists(rediskey.SandboxProxy("sb-a")) {
		t.Fatal("route was not deleted")
	}
	for _, key := range append(append(portKeys("20000"), idPortKey(testHostID, "20001")), vmipKeys("192.168.0.5")...) {
		if mr.Exists(key) {
			t.Fatalf("owner index %s was not released", key)
		}
	}
	if got, _ := mr.Get(takeover); got != "sb-b|9000" {
		t.Fatalf("delete released another sandbox's claim: %q", got)
	}
}

func TestBuildRouteClaimsSkipsIncompleteRoutes(t *testing.T) {
	if claims := buildRouteClaims("sb-a", "", "", "192.168.0.5", map[string]string{"8080": "20000"}); claims != nil {
		t.Fatalf("claims without a node = %#v", claims)
	}
	ports := map[string]string{"8080": "", "MaskRequestHost": "x", "49983": "20001"}
	claims := buildRouteClaims("sb-a", testHostID, testNodeIP, "", ports)
	if len(claims) != 2 || claims[0].key != idPortKey(testHostID, "20001") || claims[1].key != ipPortKey(testNodeIP, "20001") {
		t.Fatalf("claims = %#v", claims)
	}
	for _, c := range claims {
		if c.field != "49983" || c.value != "sb-a|49983" {
			t.Fatalf("claim = %#v", c)
		}
	}
	// A route without HostID is indexed by HostIP only.
	if claims := buildRouteClaims("sb-a", "", testNodeIP, "", ports); len(claims) != 1 || claims[0].key != ipPortKey(testNodeIP, "20001") {
		t.Fatalf("claims without HostID = %#v", claims)
	}
}
func TestStripSandboxProxyDialFieldsReleasesClaims(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000", "49983": "20001"}))

	stripped, err := StripSandboxProxyDialFields(context.Background(), "sb-a", testHostID, testNodeIP)
	if err != nil || !stripped {
		t.Fatalf("StripSandboxProxyDialFields = %v, %v", stripped, err)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
	for _, key := range append(append(portKeys("20000"), portKeys("20001")...), vmipKeys("192.168.0.5")...) {
		if mr.Exists(key) {
			t.Fatalf("owner index %s survived the pause", key)
		}
	}
	// A second call has nothing left to strip.
	if stripped, err := StripSandboxProxyDialFields(context.Background(), "sb-a", testHostID, testNodeIP); err != nil || stripped {
		t.Fatalf("second strip = %v, %v", stripped, err)
	}
	// Another sandbox can now take the released port without evicting anyone.
	if evictions := mustClaim(t, restrictedRoute("sb-b", "192.168.0.9", map[string]string{"9000": "20000"})); len(evictions) != 0 {
		t.Fatalf("claim after pause evicted %#v", evictions)
	}
}

// Pause names the node by ID and its current IP. The route still carries the
// IP it was written with; the same node ID is enough to find it even when
// this replica's node cache does not know the node yet.
func TestStripSandboxProxyDialFieldsMatchesNodeID(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))

	if stripped, err := StripSandboxProxyDialFields(context.Background(), "sb-a", testHostID, "10.0.0.9"); err != nil || !stripped {
		t.Fatalf("strip through the node ID = %v, %v", stripped, err)
	}
	assertDialFieldsStripped(t, mr, "sb-a")
	for _, key := range portKeys("20000") {
		if mr.Exists(key) {
			t.Fatalf("owner index %s survived the pause", key)
		}
	}
}

func TestStripSandboxProxyDialFieldsLeavesOtherNodeRoute(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))

	if stripped, err := StripSandboxProxyDialFields(context.Background(), "sb-a", "node-2", "10.0.0.2"); err != nil || stripped {
		t.Fatalf("strip for another node = %v, %v", stripped, err)
	}
	if got := mr.HGet(rediskey.SandboxProxy("sb-a"), "8080"); got != "20000" {
		t.Fatalf("route on its current node was stripped: 8080=%q", got)
	}
	for _, key := range portKeys("20000") {
		if !mr.Exists(key) {
			t.Fatalf("owner index %s released for a route that kept its fields", key)
		}
	}
}

// A rewrite that drops a port must remove its dial field and release its owner
// index, on the same node and when the route moves to another node. A field
// left in the Hash after its index is released is an address CubeProxy keeps
// dialing (cross-node: newNodeIP:oldHostPort) that no index guards.
func TestClaimSandboxProxyMapDropsRemovedDialFields(t *testing.T) {
	for _, tc := range []struct {
		name, hostID, hostIP, sandboxIP, hostPort string
	}{
		{"same node", testHostID, testNodeIP, "192.168.0.5", "20000"},
		{"other node", "node-2", "10.0.0.2", "192.168.0.9", "20005"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mr := setupRouteOwnerTest(t)
			mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{
				"8080": "20000", "49983": "20001",
			}))

			rewrite := restrictedRoute("sb-a", tc.sandboxIP, map[string]string{"8080": tc.hostPort})
			rewrite.HostID = tc.hostID
			rewrite.HostIP = tc.hostIP
			mustClaim(t, rewrite)

			fields := routeFields(t, mr, rediskey.SandboxProxy("sb-a"))
			if _, ok := fields["49983"]; ok {
				t.Fatalf("dropped port field 49983 survived the rewrite: %#v", fields)
			}
			if fields["HostIP"] != tc.hostIP || fields["8080"] != tc.hostPort || fields["SandboxIP"] != tc.sandboxIP {
				t.Fatalf("route not rewritten: %#v", fields)
			}
			for _, key := range portKeys("20001") {
				if mr.Exists(key) {
					t.Fatalf("owner index %s of the dropped port 20001 was not released", key)
				}
			}
			for _, key := range []string{
				idPortKey(tc.hostID, tc.hostPort), ipPortKey(tc.hostIP, tc.hostPort),
				idVMIPKey(tc.hostID, tc.sandboxIP), ipVMIPKey(tc.hostIP, tc.sandboxIP),
			} {
				if !mr.Exists(key) {
					t.Fatalf("owner index %s of the rewritten route is missing", key)
				}
			}
			if tc.hostIP != testNodeIP {
				for _, key := range append(portKeys("20000"), vmipKeys("192.168.0.5")...) {
					if mr.Exists(key) {
						t.Fatalf("old-node owner index %s was not released", key)
					}
				}
			}
		})
	}
}

// If the route write fails, no previous claim may be released: a field the
// write was meant to overwrite is still served from its old address.
func TestClaimSandboxProxyMapKeepsPreviousClaimsWhenWriteFails(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{
		"8080": "20000", "49983": "20001",
	}))

	routeKey := rediskey.SandboxProxy("sb-a")
	failing := restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20010"})
	orig := writeSandboxRouteFn
	writeSandboxRouteFn = func(context.Context, string, *proxytypes.SandboxProxyMap) error {
		return errors.New("redis down")
	}
	t.Cleanup(func() { writeSandboxRouteFn = orig })

	if _, err := ClaimSandboxProxyMap(context.Background(), failing); err == nil {
		t.Fatal("a failed route write must be reported")
	}
	for _, key := range portKeys("20000") {
		if !mr.Exists(key) {
			t.Fatalf("claim %s of the still-served 8080=20000 was released after a failed write", key)
		}
	}
	if got := mr.HGet(routeKey, "8080"); got != "20000" {
		t.Fatalf("route changed by a failed write: 8080=%q", got)
	}
}

// If the route key cannot be deleted, its owner indexes must stay: a live
// route without an index is a route a later sandbox can claim without evicting.
func TestDeleteSandboxProxyMapKeepsClaimsWhenRouteDeleteFails(t *testing.T) {
	mr := setupRouteOwnerTest(t)
	mustClaim(t, restrictedRoute("sb-a", "192.168.0.5", map[string]string{"8080": "20000"}))
	ownerKey := ipPortKey(testNodeIP, "20000")

	old := deleteSandboxRouteKeyFn
	defer func() { deleteSandboxRouteKeyFn = old }()
	deleteSandboxRouteKeyFn = func(_ context.Context, key string) error {
		if key == rediskey.SandboxProxy("sb-a") {
			return errors.New("redis down")
		}
		return nil
	}

	if err := DeleteSandboxProxyMap(context.Background(), "sb-a"); err == nil {
		t.Fatal("expected the route delete error")
	}
	if !mr.Exists(ownerKey) {
		t.Fatal("owner index released while the route still exists")
	}
}
