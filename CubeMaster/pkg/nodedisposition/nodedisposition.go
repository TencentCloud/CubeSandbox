// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package nodedisposition is the single source of truth for the
// cube.ops/disposition node label CubeOps mirrors into the node metadata.
// Master uses it to decide whether a sandbox's node is unreachable enough
// that control-plane destroy must not call the node.
package nodedisposition

import (
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
)

// Label is the node label CubeOps mirrors from its disposition record.
const Label = "cube.ops/disposition"

const (
	Down = "down"
)

// State returns the normalized disposition label value.
func State(n *node.Node) string {
	if n == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(n.NodeLabels[Label]))
}

// IsLost reports whether the node disposition means its sandboxes are treated
// as unreachable: control-plane destroy records the residual instead of
// calling the node.
func IsLost(n *node.Node) bool {
	return State(n) == Down
}

// IsTerminal reports whether the disposition is one from which only an
// explicit operator action moves the node forward.
func IsTerminal(n *node.Node) bool {
	return State(n) == Down
}
