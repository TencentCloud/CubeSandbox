// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
)

func TestOwnerEpochFromAnnotations(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
	}{
		{"", 0},
		{"7", 7},
		{"  12  ", 12},
		{"abc", 0},
		{"-3", 0},
		{"9223372036854775808", 0},
	}
	for _, tc := range cases {
		ann := map[string]string{}
		if tc.raw != "" || tc.want != 0 {
			ann[constants.MasterAnnotationOwnerEpoch] = tc.raw
		}
		require.Equalf(t, tc.want, ownerEpochFromAnnotations(ann), "raw=%q", tc.raw)
	}
	require.Zero(t, ownerEpochFromAnnotations(nil))
}

func TestStatusItemReportsEpochOnlySandbox(t *testing.T) {
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{
		ID:         "sb-epoch",
		SandboxID:  "sb-epoch",
		OwnerEpoch: 5,
	}}
	item, ok := statusItem(cb, "10.0.0.1")
	require.True(t, ok, "an epoch-only row must still reach CubeMaster for the ownership echo")
	require.Equal(t, int64(5), item.OwnerEpoch)
	require.Equal(t, "10.0.0.1", item.HostID)

	empty := &cubeboxstore.CubeBox{}
	_, ok = statusItem(empty, "10.0.0.1")
	require.False(t, ok)
}
