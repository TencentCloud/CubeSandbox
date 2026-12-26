// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
)

func TestWritableLayerCache(t *testing.T) {
	previous := localStorage
	t.Cleanup(func() { localStorage = previous })
	localStorage = nil
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("xfs"))
	localStorage = &local{}
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("xfs"))
	cfg := &Config{}
	localStorage.config = cfg
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("xfs"))
	require.NoError(t, toml.Unmarshal([]byte(`[vmm_writable_layer_cache]
 xfs=" WriteBehind "
 cubestor="direct"
`), cfg))
	require.NoError(t, cfg.validateWritableLayerCache())
	cfg.StorageBackend = "ext4"
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("xfs"))
	cfg.StorageBackend = "cubecow"
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("typo"))
	require.Equal(t, disk.CacheWriteBehind, WritableLayerCacheFor(""))
	require.Equal(t, disk.CacheWriteBehind, WritableLayerCacheFor("xfs"))
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("jfs"))
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("cubestor"))
	cfg.Cow.Cubestor.Enable = true
	require.Equal(t, disk.CacheDirect, WritableLayerCacheFor("cubestor"))
	cfg.VMMWritableLayerCache["xfs"] = "buffered"
	require.NoError(t, cfg.validateWritableLayerCache())
	require.Equal(t, disk.CacheBuffered, WritableLayerCacheFor("xfs"))
}

func TestWritableLayerCacheRejectsInvalidOptions(t *testing.T) {
	for _, entry := range []string{`xfs=" "`, `xfs="direct"`, `xfs="batched"`, `xfs="bad"`, `jfs="writebehind"`, `cubestor="writebehind"`, `unknown="buffered"`} {
		var cfg Config
		require.NoError(t, toml.Unmarshal([]byte("[vmm_writable_layer_cache]\n"+entry), &cfg))
		require.ErrorContains(t, cfg.validateWritableLayerCache(), "vmm_writable_layer_cache")
	}
}
