// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package localcache

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
)

// OnNodeSchedulable fires on the transition only, not on every sync, and the
// node is already visible to schedulable lookups when it does.
func TestOnNodeSchedulableFiresOnTransition(t *testing.T) {
	t.Cleanup(ResetNodeCacheForTest())
	prev := OnNodeSchedulable
	t.Cleanup(func() { OnNodeSchedulable = prev })
	fired := 0
	OnNodeSchedulable = func(nodeID string) {
		assert.Equal(t, "node-1", nodeID)
		assert.Len(t, GetHealthyNodes(-1), 1)
		fired++
	}

	sync := func(healthy, cordoned bool) {
		n := &node.Node{InsID: "node-1", IP: "10.0.0.1", Healthy: healthy}
		n.SetSchedulingDisabled(cordoned)
		UpsertNode(n)
	}
	steps := []struct {
		name              string
		healthy, cordoned bool
		want              int
	}{
		{"joins unhealthy", false, false, 0},
		{"turns healthy", true, false, 1},
		{"stays healthy", true, false, 1},
		{"cordoned", true, true, 1},
		{"uncordoned", true, false, 2},
		{"turns unhealthy", false, false, 2},
		{"healthy but cordoned", true, true, 2},
	}
	for _, step := range steps {
		sync(step.healthy, step.cordoned)
		assert.Equal(t, step.want, fired, step.name)
	}

	l.delNodeCache(t.Context(), &node.Node{InsID: "node-1", IP: "10.0.0.1"})
	sync(true, false)
	assert.Equal(t, 3, fired, "a node that joins already healthy must fire")
}
