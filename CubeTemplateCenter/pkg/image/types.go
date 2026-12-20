// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"context"
	"errors"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

type SourceSpec struct {
	ImageRef         string
	RegistryUsername string
	RegistryPassword string
	DownloadBaseURL  string
	// OnPullProgress, when non-nil, receives best-effort source-image pull
	// progress updates while the image is fetched (docker pull on the docker
	// path, skopeo copy on the dockerless path). A nil value disables progress
	// streaming and preserves the original buffered-exec behaviour.
	OnPullProgress ProgressFunc
}

type BuildOptions struct {
	ArtifactID string
	// PostRootfsExport is invoked after the image rootfs has been exported to
	// the working directory (or held files materialized in a scratch dir for
	// the layer-stream path) and before mkfs runs, so callers can mutate the
	// rootfs (e.g. bake the CubeEgress root CA into the trust store).
	// Because BuildExt4 may fall back from layer-stream or loop-mount to
	// rootfs-directory, the callback may be invoked more than once for a single
	// build and must remain idempotent / reusable across retries.
	// A non-nil error aborts the build (or triggers fallback unless wrapped
	// with ErrPostExportPermanent).
	PostRootfsExport func(ctx context.Context, rootfsDir string) error
	// SkipSHA256 leaves BuildResult.SHA256 empty. Set it when the caller
	// uploads the ext4 right away: the store hashes the bytes while uploading,
	// so hashing here would read the whole image a second time.
	SkipSHA256 bool
	// HeldPaths and HeldDirs declare every rootfs-relative file path and
	// directory that PostRootfsExport reads or mutates. The layer-stream build
	// holds these entries out of the tar stream so PostRootfsExport can run
	// against a scratch directory without unpacking the full rootfs; any path
	// not listed here appears absent inside scratch. When PostRootfsExport is
	// set and both slices are empty, BuildExt4 skips the layer-stream path.
	HeldPaths []string
	HeldDirs  []string
}

// ErrPostExportPermanent marks a PostRootfsExport failure that depends only
// on the image content (for example an unknown template user). Rebuilding
// through another export path cannot fix it, so BuildExt4 fails at once
// instead of falling back.
var ErrPostExportPermanent = errors.New("permanent post-export failure")

type BuildResult struct {
	Ext4Path  string
	SHA256    string
	SizeBytes int64
}

type dockerInspectImage struct {
	ID          string            `json:"Id"`
	RepoDigests []string          `json:"RepoDigests"`
	Config      DockerImageConfig `json:"Config"`
}

type skopeoInspectImage struct {
	Name       string               `json:"Name"`
	Digest     string               `json:"Digest"`
	LayersData []skopeoInspectLayer `json:"LayersData"`
}

// skopeoInspectLayer mirrors a single entry of the LayersData array returned by
// `skopeo inspect`. Size is the compressed (on-registry) size of the layer blob
// in bytes.
type skopeoInspectLayer struct {
	Size int64 `json:"Size"`
}

type skopeoInspectConfig struct {
	Config DockerImageConfig `json:"config"`
}

type DockerImageConfig struct {
	Entrypoint []string `json:"Entrypoint"`
	Cmd        []string `json:"Cmd"`
	Env        []string `json:"Env"`
	WorkingDir string   `json:"WorkingDir"`
	User       string   `json:"User"`
}

type PreparedSource struct {
	LocalRef       string
	Digest         string
	Config         DockerImageConfig
	ConfigJSON     string
	MasterNodeIP   string
	SkopeoAuthFile string
	// CompressedSizeBytes is the sum of compressed layer blob sizes reported by
	// skopeo inspect on the dockerless path, or by the image manifest on the
	// native path. It lets disk-space pre-checks estimate image size without
	// invoking the docker daemon. Zero means "unknown".
	CompressedSizeBytes int64
	// ExportMode is determined during the Prepare phase and controls which path is used during the Export phase.
	// An empty value is equivalent to ExportModeDocker (for backward compatibility).
	ExportMode ExportMode

	// RegistryAuth preserves the original Registry credentials for use by the native path.
	RegistryAuth *RegistryAuthConfig

	// nativeImage caches the prepared go-containerregistry image so export can
	// reuse the same remote resolution instead of resolving the reference twice.
	nativeImage v1.Image

	// prefetchedDir, populated by createExt4FromLayers and cleaned up by
	// BuildExt4, holds already-downloaded layer blobs under storeDir so a
	// pass-1 fallback to StreamRegistryToDir reuses them without re-downloading.
	prefetchedDir string

	Cleanup func(context.Context)
	// OnPullProgress is propagated from SourceSpec so that the export phase
	// (skopeo copy on the dockerless path) can stream pull progress even
	// though it runs after PrepareSource has returned.
	OnPullProgress ProgressFunc
}

// RegistryAuthConfig holds the authentication credentials used for pulling the image
// natively from the registry without relying on external CLI tools.
type RegistryAuthConfig struct {
	Username string
	Password string
}

// ExportMode defines the backend used for exporting the image rootfs.
type ExportMode string

const (
	ExportModeDocker     ExportMode = "" // Default backward-compatible fallback
	ExportModeDockerless ExportMode = "dockerless"
	ExportModeNative     ExportMode = "native"
)

func (m ExportMode) Name() string {
	if m == ExportModeDocker {
		return "docker"
	}
	return string(m)
}
