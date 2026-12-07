// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package node

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
)

func TestNodeIsMarkedDown(t *testing.T) {
	cases := []struct {
		label string
		want  bool
	}{
		{"", false},
		{"down", true},
		{" DOWN ", true},
		{"maintenance", false},
	}
	for _, tc := range cases {
		n := &Node{NodeLabels: map[string]string{}}
		if tc.label != "" {
			n.NodeLabels[constants.NodeDispositionLabel] = tc.label
		}
		require.Equalf(t, tc.want, n.IsMarkedDown(), "label=%q", tc.label)
	}
	require.False(t, (*Node)(nil).IsMarkedDown())
}
