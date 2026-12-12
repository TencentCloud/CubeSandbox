// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package tcconfig

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Layered EROFS rootfs builds. None of these has a legacy spelling.
const (
	// EnvMkfsEROFS overrides the mkfs.erofs binary (default: mkfs.erofs on
	// PATH). It must be erofs-utils 1.9.4; any other version disables
	// layered EROFS builds.
	EnvMkfsEROFS = "CUBE_TEMPLATE_CENTER_MKFS_EROFS"

	// EnvEROFSLayerConcurrency bounds how many layers one EROFS build
	// downloads, converts, compresses and stores at once.
	EnvEROFSLayerConcurrency = "CUBE_TEMPLATE_CENTER_EROFS_LAYER_CONCURRENCY"

	// EnvEROFSBlobCacheDir is the local cache of uncompressed layer blobs,
	// kept across builds so a reused layer is not fetched again. Default:
	// <artifact work dir>/erofs-blob-cache.
	EnvEROFSBlobCacheDir = "CUBE_TEMPLATE_CENTER_EROFS_BLOB_CACHE_DIR"
	// EnvEROFSBlobCacheMaxDiskRatio is how full (0..1, a fraction of its
	// total size) the cache's disk may be, counting everything on it; above
	// that the cache gives space back. 0 disables the cache.
	EnvEROFSBlobCacheMaxDiskRatio = "CUBE_TEMPLATE_CENTER_EROFS_BLOB_CACHE_MAX_DISK_RATIO"

	// EnvEROFSBlobLease is how long a build asks CubeMaster to hold the
	// stored layer blobs it reuses (a Go duration; CubeMaster caps it at
	// 24h). The lease is renewed right before the build reports BUILT.
	EnvEROFSBlobLease = "CUBE_TEMPLATE_CENTER_EROFS_BLOB_LEASE"

	// EnvEROFSDeletingBlobPoll and EnvEROFSDeletingBlobWait control how a
	// build waits for a layer blob the blob GC is deleting: it leases the
	// blob again every poll interval, and fails (to be retried later) once
	// wait has passed. Go durations.
	EnvEROFSDeletingBlobPoll = "CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_POLL"
	EnvEROFSDeletingBlobWait = "CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_WAIT"

	// EnvArtifactDirectDownloadDisabled is shared with CubeMaster: when true,
	// nodes download every artifact through CubeMaster and never get a
	// presigned object store URL, so the rootfs object endpoint streams
	// instead of redirecting.
	EnvArtifactDirectDownloadDisabled = "CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED"
)

// Defaults of the layered EROFS settings.
const (
	DefaultEROFSBlobCacheMaxDiskRatio = 0.8
	DefaultEROFSBlobLease             = 6 * time.Hour
	DefaultEROFSDeletingBlobPoll      = 10 * time.Second
	DefaultEROFSDeletingBlobWait      = 10 * time.Minute
)

// MkfsEROFS returns the configured mkfs.erofs binary, or "" for the one on
// PATH.
func MkfsEROFS() string {
	v, _ := lookup(EnvMkfsEROFS, "")
	return v
}

// EROFSLayerConcurrency returns the per-build layer concurrency, or 0 (the
// builder's default) when unset or not a positive integer.
func EROFSLayerConcurrency() int {
	v, found := lookup(EnvEROFSLayerConcurrency, "")
	if !found {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// EROFSBlobCacheDir returns the configured layer blob cache directory, or ""
// for the default.
func EROFSBlobCacheDir() string {
	v, _ := lookup(EnvEROFSBlobCacheDir, "")
	return v
}

// EROFSBlobCacheMaxDiskRatio returns the disk ratio of the layer blob cache.
// A value that does not parse or is outside [0, 1] keeps the default; 0
// disables the cache.
func EROFSBlobCacheMaxDiskRatio() float64 {
	v, found := lookup(EnvEROFSBlobCacheMaxDiskRatio, "")
	if !found {
		return DefaultEROFSBlobCacheMaxDiskRatio
	}
	r, err := strconv.ParseFloat(v, 64)
	if err != nil || r < 0 || r > 1 {
		return DefaultEROFSBlobCacheMaxDiskRatio
	}
	return r
}

// EROFSBlobLease returns how long reused layer blobs are leased.
func EROFSBlobLease() time.Duration {
	return positiveDuration(EnvEROFSBlobLease, DefaultEROFSBlobLease)
}

// EROFSDeletingBlobPoll returns how often a layer blob being deleted is
// leased again.
func EROFSDeletingBlobPoll() time.Duration {
	return positiveDuration(EnvEROFSDeletingBlobPoll, DefaultEROFSDeletingBlobPoll)
}

// EROFSDeletingBlobWait returns how long a build waits for a layer blob
// being deleted before it fails.
func EROFSDeletingBlobWait() time.Duration {
	return positiveDuration(EnvEROFSDeletingBlobWait, DefaultEROFSDeletingBlobWait)
}

// ArtifactDirectDownloadDisabled reports whether direct object store
// downloads are switched off deployment-wide. It parses the value exactly as
// CubeMaster does.
func ArtifactDirectDownloadDisabled() bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(EnvArtifactDirectDownloadDisabled)))
	return err == nil && v
}

func positiveDuration(name string, def time.Duration) time.Duration {
	v, found := lookup(name, "")
	if !found {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		warn("invalid:"+name, "environment variable %s=%q is not a positive duration; using %s", name, v, def)
		return def
	}
	return d
}
