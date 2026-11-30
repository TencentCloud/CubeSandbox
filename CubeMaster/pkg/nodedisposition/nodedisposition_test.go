// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package nodedisposition

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
)

func TestStateAndPredicates(t *testing.T) {
	cases := []struct {
		label    string
		state    string
		lost     bool
		terminal bool
	}{
		{"", "", false, false},
		{"down", Down, true, true},
		{" DOWN ", Down, true, true},
		{"reconciling", "reconciling", false, false},
		{"cubelet_down", "cubelet_down", false, false},
	}
	for _, tc := range cases {
		n := &node.Node{NodeLabels: map[string]string{Label: tc.label}}
		if got := State(n); got != tc.state {
			t.Fatalf("State(%q)=%q want %q", tc.label, got, tc.state)
		}
		if got := IsLost(n); got != tc.lost {
			t.Fatalf("IsLost(%q)=%v want %v", tc.label, got, tc.lost)
		}
		if got := IsTerminal(n); got != tc.terminal {
			t.Fatalf("IsTerminal(%q)=%v want %v", tc.label, got, tc.terminal)
		}
	}
	if State(nil) != "" || IsLost(nil) || IsTerminal(nil) {
		t.Fatal("nil node must have no disposition")
	}
}
