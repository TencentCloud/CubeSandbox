// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package nodemeta

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
)

func nodeWithRootfsFormats(versions ...string) *node.Node {
	n := &node.Node{InsID: "n"}
	if len(versions) == 0 {
		return n
	}
	var joined string
	for i, v := range versions {
		if i > 0 {
			joined += ","
		}
		joined += v
	}
	n.Versions = []node.ComponentVersion{{Component: ComponentCubeletRootfsFormats, Version: joined}}
	return n
}

func TestNodeSupportsRootfsFormatExt4AlwaysSupported(t *testing.T) {
	cases := []*node.Node{nil, {}, nodeWithRootfsFormats()}
	for _, n := range cases {
		if !NodeSupportsRootfsFormat(n, "") {
			t.Errorf("NodeSupportsRootfsFormat(%+v, \"\") = false, want true", n)
		}
		if !NodeSupportsRootfsFormat(n, "ext4") {
			t.Errorf("NodeSupportsRootfsFormat(%+v, ext4) = false, want true", n)
		}
		if !NodeSupportsRootfsFormat(n, " Ext4 ") {
			t.Errorf("NodeSupportsRootfsFormat(%+v, \" Ext4 \") = false, want true (case/space insensitive)", n)
		}
	}
}

func TestNodeSupportsRootfsFormatNilNodeRejectsNonExt4(t *testing.T) {
	if NodeSupportsRootfsFormat(nil, "erofs") {
		t.Fatal("a nil node must not support erofs")
	}
}

func TestNodeSupportsRootfsFormatRequiresReportedComponent(t *testing.T) {
	cases := []struct {
		name string
		n    *node.Node
		want bool
	}{
		{"no versions reported at all", &node.Node{}, false},
		{"reports only ext4", nodeWithRootfsFormats("ext4"), false},
		{"reports a different component", &node.Node{Versions: []node.ComponentVersion{{Component: "agent", Version: "erofs"}}}, false},
		{"reports ext4,erofs", nodeWithRootfsFormats("ext4", "erofs"), true},
		{"reports only erofs", nodeWithRootfsFormats("erofs"), true},
		{"case-insensitive and padded", &node.Node{Versions: []node.ComponentVersion{{Component: ComponentCubeletRootfsFormats, Version: " EROFS , ext4 "}}}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NodeSupportsRootfsFormat(c.n, "erofs"); got != c.want {
				t.Errorf("NodeSupportsRootfsFormat(%+v, erofs) = %v, want %v", c.n, got, c.want)
			}
		})
	}
}

func TestNodeSupportsRootfsFormatIsCaseInsensitiveOnRequestedFormat(t *testing.T) {
	n := nodeWithRootfsFormats("erofs")
	if !NodeSupportsRootfsFormat(n, "EROFS") {
		t.Fatal("requested format comparison must be case-insensitive")
	}
	if !NodeSupportsRootfsFormat(n, " erofs ") {
		t.Fatal("requested format must be trimmed")
	}
}
