// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package nodemeta

import (
	"encoding/json"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

func TestRestoreMatchFactsJSON_OnlyCPUIDAndKernel(t *testing.T) {
	raw := RestoreMatchFactsJSON(sampleHostFacts())
	if raw == "" {
		t.Fatal("expected slim json")
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want only cpuid_hash and host_kernel_release, got %v", got)
	}
	if got["cpuid_hash"] != "sha256:cpu" {
		t.Errorf("cpuid_hash=%v", got["cpuid_hash"])
	}
	if got["host_kernel_release"] != "5.15.0" {
		t.Errorf("host_kernel_release=%v", got["host_kernel_release"])
	}
}

func TestRestoreMatchFactsJSON_Empty(t *testing.T) {
	if got := RestoreMatchFactsJSON(nil); got != "" {
		t.Errorf("nil: got %q", got)
	}
	if got := RestoreMatchFactsJSON(&HostFacts{CPUVendor: "GenuineIntel"}); got != "" {
		t.Errorf("vendor-only must not freeze, got %q", got)
	}
}

// NodeMachineType is the cross-package protocol: restoreplace reads the same
// label key, so a silent trim/empty-map regression here would drop resume back
// to the strict HostFacts path without any error.
func TestNodeIdentityMatches(t *testing.T) {
	labels := map[string]string{constants.LabelMachineType: "intel-k66"}
	same := &node.Node{InsID: "node-1", NodeLabels: labels}
	if !nodeIdentityMatches("node-1", same) {
		t.Fatal("same id should match")
	}
	other := &node.Node{InsID: "node-2", NodeLabels: labels}
	if nodeIdentityMatches("node-1", other) {
		t.Fatal("different id should not match")
	}
	if !nodeIdentityMatches("", other) {
		t.Fatal("empty requested id should match")
	}
	unknown := &node.Node{NodeLabels: labels}
	if !nodeIdentityMatches("node-1", unknown) {
		t.Fatal("empty cached id should match")
	}
	if nodeIdentityMatches("node-1", nil) {
		t.Fatal("nil node should not match")
	}
}

func TestResolveSourceMachineType(t *testing.T) {
	t.Run("online node label wins", func(t *testing.T) {
		restore := localcache.ResetNodeCacheForTest()
		defer restore()
		localcache.SetNodeForTest(&node.Node{
			InsID:      "node-a",
			IP:         "10.0.0.1",
			NodeLabels: map[string]string{constants.LabelMachineType: "intel-k66"},
		})
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", "mt-1"); got != "intel-k66" {
			t.Fatalf("live label = %q, want intel-k66", got)
		}
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", ""); got != "intel-k66" {
			t.Fatalf("live label over empty frozen = %q, want intel-k66", got)
		}
		if got := ResolveSourceMachineType("", "10.0.0.1", "mt-1"); got != "intel-k66" {
			t.Fatalf("ip-only live lookup = %q, want intel-k66", got)
		}
	})

	t.Run("unhealthy online node still uses live label", func(t *testing.T) {
		restore := localcache.ResetNodeCacheForTest()
		defer restore()
		localcache.SetNodeForTest(&node.Node{
			InsID:      "node-a",
			IP:         "10.0.0.1",
			Healthy:    false,
			NodeLabels: map[string]string{constants.LabelMachineType: "intel-k66"},
		})
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", "mt-1"); got != "intel-k66" {
			t.Fatalf("unhealthy live label = %q, want intel-k66", got)
		}
	})

	t.Run("online unbind clears frozen", func(t *testing.T) {
		restore := localcache.ResetNodeCacheForTest()
		defer restore()
		localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1"})
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", "intel-k66"); got != "" {
			t.Fatalf("unbound online node = %q, want empty", got)
		}
	})

	t.Run("offline falls back to frozen", func(t *testing.T) {
		restore := localcache.ResetNodeCacheForTest()
		defer restore()
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", "  intel-k66  "); got != "intel-k66" {
			t.Fatalf("frozen fallback = %q, want intel-k66", got)
		}
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", "   "); got != "" {
			t.Fatalf("empty frozen = %q, want empty", got)
		}
	})

	t.Run("reused ip by another node does not leak label", func(t *testing.T) {
		restore := localcache.ResetNodeCacheForTest()
		defer restore()
		localcache.SetNodeForTest(&node.Node{
			InsID:      "node-new",
			IP:         "10.0.0.1",
			NodeLabels: map[string]string{constants.LabelMachineType: "other-mt"},
		})
		if got := ResolveSourceMachineType("node-a", "10.0.0.1", "intel-k66"); got != "intel-k66" {
			t.Fatalf("reused ip = %q, want frozen intel-k66", got)
		}
	})
}

func TestMachineTypeOf(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{"nil", nil, ""},
		{"empty", map[string]string{}, ""},
		{"absent", map[string]string{"team": "infra"}, ""},
		{"value", map[string]string{constants.LabelMachineType: "intel-k66"}, "intel-k66"},
		{"trimmed", map[string]string{constants.LabelMachineType: "  intel-k66  "}, "intel-k66"},
		{"blank", map[string]string{constants.LabelMachineType: "   "}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := machineTypeOf(tc.labels); got != tc.want {
				t.Fatalf("machineTypeOf = %q, want %q", got, tc.want)
			}
		})
	}
}
