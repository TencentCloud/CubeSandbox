// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

func TestRootfsGenerationFromAnnotations(t *testing.T) {
	cases := []struct {
		raw  string
		want uint32
	}{
		{"", 0},
		{"0", 0},
		{"3", 3},
		{" 9 ", 9},
		{"-1", 0},
		{"4294967296", 0}, // > MaxUint32: fall back rather than wrap
		{"nope", 0},
	}
	for _, tc := range cases {
		ann := map[string]string{}
		if tc.raw != "" {
			ann[constants.MasterAnnotationRootfsGeneration] = tc.raw
		}
		require.Equalf(t, tc.want, rootfsGenerationFromAnnotations(ann), "raw=%q", tc.raw)
	}
	require.Zero(t, rootfsGenerationFromAnnotations(nil))
}
