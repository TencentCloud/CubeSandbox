// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package virtiofs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeviceTag(t *testing.T) {
	t.Parallel()
	// The short, UUID and 37-byte vectors are also checked by the shim and agent.
	for _, tc := range []struct {
		name string
		id   string
		want string
	}{
		{name: "short", id: "hostdir-0", want: "hostdir-0"},
		{name: "36 bytes", id: "123e4567-e89b-12d3-a456-426614174000", want: "123e4567-e89b-12d3-a456-426614174000"},
		{name: "37 bytes", id: strings.Repeat("a", 37), want: "v21ec055b38ce759cd4d0f477e9bdec2c"},
		{name: "128 bytes", id: strings.Repeat("v", 128), want: "vd9f835eb7a2b575ea634424857664ea1"},
		{name: "36 UTF8 bytes", id: strings.Repeat("\u754c", 12), want: strings.Repeat("\u754c", 12)},
		{name: "39 UTF8 bytes", id: strings.Repeat("\u754c", 13), want: "ve863fd5e3d0a0761ffa4756d1035feab"},
		{name: "long input is hashed before tag validation", id: strings.Repeat("a", 36) + " ", want: "v8b60e92e77c9a7655d835273369292dc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DeviceTag(tc.id)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			again, err := DeviceTag(got)
			require.NoError(t, err)
			require.Equal(t, got, again)
		})
	}
	for _, invalid := range []string{"", ".", "..", "a/b", "vol 1", " vol", "vol\t1", "vol\u00a01", "vol\x001"} {
		_, err := DeviceTag(invalid)
		require.Error(t, err, "%q", invalid)
	}
}
