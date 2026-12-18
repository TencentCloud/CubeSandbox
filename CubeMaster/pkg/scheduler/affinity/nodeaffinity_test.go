// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package affinity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"k8s.io/apimachinery/pkg/labels"
)

// Gt/Lt are strict comparisons (as in Kubernetes node affinity): a node
// whose label equals the threshold must not match either operator.
func TestNodeSelectorRequirementMatchGtLtStrict(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		label    string
		operator NodeSelectorOperator
		value    string
		want     bool
	}{
		{
			name:     "memory Gt equal does not match",
			key:      constants.AffinityKeyMemorySize,
			label:    "4096Mi",
			operator: NodeSelectorOpGt,
			value:    "4096Mi",
			want:     false,
		},
		{
			name:     "memory Lt equal does not match",
			key:      constants.AffinityKeyMemorySize,
			label:    "4096Mi",
			operator: NodeSelectorOpLt,
			value:    "4096Mi",
			want:     false,
		},
		{
			name:     "memory Gt greater matches",
			key:      constants.AffinityKeyMemorySize,
			label:    "8192Mi",
			operator: NodeSelectorOpGt,
			value:    "4096Mi",
			want:     true,
		},
		{
			name:     "memory Gt smaller does not match",
			key:      constants.AffinityKeyMemorySize,
			label:    "2048Mi",
			operator: NodeSelectorOpGt,
			value:    "4096Mi",
			want:     false,
		},
		{
			name:     "memory Lt smaller matches",
			key:      constants.AffinityKeyMemorySize,
			label:    "2048Mi",
			operator: NodeSelectorOpLt,
			value:    "4096Mi",
			want:     true,
		},
		{
			name:     "memory Lt greater does not match",
			key:      constants.AffinityKeyMemorySize,
			label:    "8192Mi",
			operator: NodeSelectorOpLt,
			value:    "4096Mi",
			want:     false,
		},
		{
			name:     "cpu Gt equal does not match",
			key:      constants.AffinityKeyCPUCores,
			label:    "4000m",
			operator: NodeSelectorOpGt,
			value:    "4000m",
			want:     false,
		},
		{
			name:     "cpu Lt equal does not match",
			key:      constants.AffinityKeyCPUCores,
			label:    "4000m",
			operator: NodeSelectorOpLt,
			value:    "4000m",
			want:     false,
		},
		{
			name:     "cpu Gt greater matches",
			key:      constants.AffinityKeyCPUCores,
			label:    "8000m",
			operator: NodeSelectorOpGt,
			value:    "4000m",
			want:     true,
		},
		{
			name:     "cpu Lt smaller matches",
			key:      constants.AffinityKeyCPUCores,
			label:    "2000m",
			operator: NodeSelectorOpLt,
			value:    "4000m",
			want:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := NodeSelectorRequirement{
				Key:      tt.key,
				Operator: tt.operator,
				Values:   map[string]any{tt.value: struct{}{}},
			}
			assert.Equal(t, tt.want, require.Match(labels.Set{tt.key: tt.label}))
		})
	}
}
