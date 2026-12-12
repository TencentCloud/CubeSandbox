// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"
)

func TestNormalizeWritableLayerCache(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", WritableLayerCacheBuffered, false},
		{"direct", WritableLayerCacheDirect, false},
		{"DIRECT", WritableLayerCacheDirect, false},
		{"buffered", WritableLayerCacheBuffered, false},
		{"  Buffered  ", WritableLayerCacheBuffered, false},
		{"writeback", "", true},
		{"direct-io", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeWritableLayerCache(tc.in)
		if tc.wantErr {
			require.Error(t, err, "input %q", tc.in)
			require.Contains(t, err.Error(), "invalid writable_layer_cache")
			continue
		}
		require.NoError(t, err, "input %q", tc.in)
		require.Equal(t, tc.want, got, "input %q", tc.in)
	}
}

func setWritableLayerCache(t *testing.T, raw string) {
	t.Helper()
	previous := localStorage
	localStorage = &local{config: &Config{
		Cow: CowInlineConfig{XFS: CowXFSUserConfig{WritableLayerCache: raw}},
	}}
	t.Cleanup(func() { localStorage = previous })
}

func TestXFSWritableLayerCacheDirectDefaultsToBuffered(t *testing.T) {
	previous := localStorage
	localStorage = &local{}
	t.Cleanup(func() { localStorage = previous })

	require.False(t, XFSWritableLayerCacheDirect(), "an unset policy must default to buffered")
}

func TestXFSWritableLayerCacheDirectHonoursBuffered(t *testing.T) {
	setWritableLayerCache(t, WritableLayerCacheBuffered)
	require.False(t, XFSWritableLayerCacheDirect())
}

func TestXFSWritableLayerCacheDirectHonoursExplicitDirect(t *testing.T) {
	setWritableLayerCache(t, WritableLayerCacheDirect)
	require.True(t, XFSWritableLayerCacheDirect())
}

// An unparsable value is rejected at startup, so the accessor must never see
// one; if it does, falling back to buffered keeps the safe default.
func TestXFSWritableLayerCacheDirectFallsBackToDefault(t *testing.T) {
	setWritableLayerCache(t, "bogus")
	require.False(t, XFSWritableLayerCacheDirect())
}

func TestValidateWritableLayerCacheRejectsUnknownValue(t *testing.T) {
	cfg := &Config{Cow: CowInlineConfig{XFS: CowXFSUserConfig{WritableLayerCache: "writeback"}}}

	err := cfg.validateWritableLayerCache()
	require.Error(t, err)
	require.Contains(t, err.Error(), "[cow.xfs]")
}

func TestValidateWritableLayerCacheAcceptsBothPolicies(t *testing.T) {
	for _, policy := range []string{"", WritableLayerCacheDirect, WritableLayerCacheBuffered} {
		cfg := &Config{Cow: CowInlineConfig{XFS: CowXFSUserConfig{WritableLayerCache: policy}}}
		require.NoError(t, cfg.validateWritableLayerCache(), "policy %q", policy)
	}
}

func TestCubestorCacheIndependentOfXFS(t *testing.T) {
	setWritableLayerCache(t, "direct")
	cfg := localStorage.config
	require.False(t, WritableLayerCacheDirectForBackend("cubestor"))
	require.NoError(t, toml.Unmarshal([]byte(`
[cow.xfs]
writable_layer_cache = "buffered"
[cow.cubestor]
writable_layer_cache = "direct"
`), cfg))
	require.NoError(t, cfg.validateWritableLayerCache())
	require.True(t, WritableLayerCacheDirectForBackend("cubestor"))
	require.False(t, WritableLayerCacheDirectForBackend("xfs"))
	require.False(t, WritableLayerCacheDirectForBackend("jfs"))
	cfg.Cow.Cubestor.WritableLayerCache = "invalid"
	require.ErrorContains(t, cfg.validateWritableLayerCache(), "[cow.cubestor]")
}
