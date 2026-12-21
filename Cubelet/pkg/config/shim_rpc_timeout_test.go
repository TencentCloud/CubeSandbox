// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateShimRPCTimeoutRange(t *testing.T) {
	for _, value := range []int{0, 1000, 30000, 600000} {
		require.NoError(t, validate(&Config{Common: &CommonConf{ShimRPCTimeoutMs: value}}),
			"value %d should be accepted", value)
	}
	for _, value := range []int{-1, 1, 999, 600001} {
		require.Error(t, validate(&Config{Common: &CommonConf{ShimRPCTimeoutMs: value}}),
			"value %d should be rejected", value)
	}
}
