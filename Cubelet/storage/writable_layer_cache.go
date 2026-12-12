// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// Host I/O policies for a private writable layer.
const (
	// WritableLayerCacheDirect opens the writable layer with O_DIRECT, so
	// guest data reaches the device instead of a second copy in the host
	// page cache.
	WritableLayerCacheDirect = "direct"
	// WritableLayerCacheBuffered keeps the host page cache in front of the
	// device.
	WritableLayerCacheBuffered = "buffered"
)

// DefaultWritableLayerCache is the policy applied when the operator sets none.
// Buffered preserves historical behaviour. Direct I/O can reduce checkpoint
// writeback and cache pressure that forces allocating tasks into direct reclaim.
// Cubestor's local image cache is configured independently by cubestord.
const DefaultWritableLayerCache = WritableLayerCacheBuffered

// NormalizeWritableLayerCache validates a backend `writable_layer_cache`
// value. An empty value selects DefaultWritableLayerCache.
func NormalizeWritableLayerCache(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return DefaultWritableLayerCache, nil
	case WritableLayerCacheDirect:
		return WritableLayerCacheDirect, nil
	case WritableLayerCacheBuffered:
		return WritableLayerCacheBuffered, nil
	default:
		return "", fmt.Errorf(
			"invalid writable_layer_cache %q: expected %q or %q",
			raw, WritableLayerCacheDirect, WritableLayerCacheBuffered,
		)
	}
}

// XFSWritableLayerCacheDirect reports the node's XFS private file policy.
func XFSWritableLayerCacheDirect() bool {
	return WritableLayerCacheDirectForBackend(cow.BackendXFS)
}

// WritableLayerCacheDirectForBackend selects the VMM policy for the resolved backend.
func WritableLayerCacheDirectForBackend(backend string) bool {
	if localStorage == nil || localStorage.config == nil {
		return false
	}
	var raw string
	switch backend {
	case cow.BackendXFS:
		raw = localStorage.config.Cow.XFS.WritableLayerCache
	case cow.BackendCubestor:
		raw = localStorage.config.Cow.Cubestor.WritableLayerCache
	default:
		return false
	}
	policy, err := NormalizeWritableLayerCache(raw)
	return err == nil && policy == WritableLayerCacheDirect
}

// validateWritableLayerCache rejects an unparsable policy at startup instead of
// silently falling back to the default on the first sandbox.
func (c *Config) validateWritableLayerCache() error {
	if c == nil {
		return nil
	}
	if _, err := NormalizeWritableLayerCache(c.Cow.XFS.WritableLayerCache); err != nil {
		return fmt.Errorf("[cow.xfs] %w", err)
	}
	if _, err := NormalizeWritableLayerCache(c.Cow.Cubestor.WritableLayerCache); err != nil {
		return fmt.Errorf("[cow.cubestor] %w", err)
	}
	return nil
}
