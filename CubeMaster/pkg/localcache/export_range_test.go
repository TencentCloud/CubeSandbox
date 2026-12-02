// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"testing"

	"github.com/patrickmn/go-cache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
)

// An unset instance type means "every pool" (see handleListAction). Paging must
// follow the same rule as the healthy-node count: falling back to the default
// cluster would hide sandboxes that live in another pool.
func TestRangeDBHostWithoutInstanceTypePagesAllPools(t *testing.T) {
	origCache := l.cache
	origSorted := l.sortedNodesByClusters
	defer func() {
		l.cache = origCache
		l.sortedNodesByClusters = origSorted
	}()

	l.cache = cache.New(0, 0)
	mk := func(id, ip string, index int) *node.Node {
		n := &node.Node{InsID: id, IP: ip, Healthy: true, Index: index}
		l.cache.SetDefault(id, n)
		return n
	}
	standard := mk("std-1", "10.0.0.1", 1)
	kvm := mk("kvm-1", "10.0.0.2", 2)
	l.sortedNodesByClusters = map[string]node.NodeList{
		"cubebox":     {standard},
		"cubebox-kvm": {kvm},
	}

	page, endIdx := RangeDBHost(1, 10, "")
	if len(page) != 2 {
		t.Fatalf("empty instance type must page every pool, got %d node(s)", len(page))
	}
	if endIdx != 2 {
		t.Fatalf("end index = %d, want 2", endIdx)
	}

	// A named pool still pages only that pool.
	page, _ = RangeDBHost(1, 10, "cubebox-kvm")
	if len(page) != 1 || page[0].ID() != "kvm-1" {
		t.Fatalf("named pool must stay exact, got %v", page)
	}
}

// An unknown non-empty instance type must not widen scheduling or paging to
// every/default node: instance types are a hard partition, so a typo or a
// missing instance_type_conf entry has to fail closed.
func TestUnknownInstanceTypeDoesNotFallBackToAllNodes(t *testing.T) {
	origCache := l.cache
	origSorted := l.sortedNodesByClusters
	defer func() {
		l.cache = origCache
		l.sortedNodesByClusters = origSorted
	}()

	l.cache = cache.New(0, 0)
	standard := &node.Node{InsID: "std-1", IP: "10.0.0.1", Healthy: true, Index: 1}
	l.cache.SetDefault("std-1", standard)
	l.sortedNodesByClusters = map[string]node.NodeList{
		"cubebox": {standard},
	}

	if got := GetHealthyNodesByInstanceType(-1, "typo"); got.Len() != 0 {
		t.Fatalf("unknown type returned %d healthy nodes, want 0", got.Len())
	}
	if got := GetSchedulableNodesByInstanceType(-1, "typo"); got.Len() != 0 {
		t.Fatalf("unknown type returned %d schedulable nodes, want 0", got.Len())
	}
	if page, endIdx := RangeDBHost(1, 10, "typo"); page != nil || endIdx != 0 {
		t.Fatalf("unknown type paged %d node(s) with endIdx=%d, want nil/0", len(page), endIdx)
	}
	if got := GetHealthyNodesByInstanceType(-1, ""); got.Len() != 1 {
		t.Fatalf("empty type must still mean every pool, got %d", got.Len())
	}
}
