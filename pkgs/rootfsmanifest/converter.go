// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"slices"
	"strings"
)

// The EROFS converter is pinned: CubeTemplateCenter ships exactly this
// mkfs.erofs version and always runs it with exactly these parameters, so
// the same layer always converts to the same bytes. Changing any of them
// changes ConverterID, which renames every layer blob and every EROFS
// content fingerprint, so old and new conversions never mix.
const (
	ConverterTool    = "mkfs.erofs"
	ConverterVersion = "1.9.4"
)

// ProcessingVersion versions the Go-side processing CubeTemplateCenter
// applies around mkfs.erofs: the inject layer, the meta root rewrite, and
// whiteout and tar handling. Bump it whenever that processing can change the
// bytes a layer, the inject layer or the meta image converts to; it is part
// of ConverterID, so blobs from before and after the change never mix.
const ProcessingVersion = 1

var (
	// layerArgs converts one OCI layer tar (stdin) into an uncompressed,
	// 4 KiB-block blob with no inline data, a fixed build time and the
	// tar's per-file mtimes; aufs whiteouts become overlayfs whiteouts.
	layerArgs = []string{"--tar=f", "--aufs", "-b4096", "-Enoinline_data", "-T0", "--mkfs-time", "--quiet"}
	// metaArgs merges the blobs into the meta image (rebuild mode) and
	// strips the overlayfs whiteouts the merge has applied.
	metaArgs = []string{"-b4096", "-T0", "--mkfs-time", "--quiet", "--ovlfs-strip=1"}
)

// MetaRootMode is the permission of the meta image's root directory.
// mkfs.erofs rebuild mode always writes 0777; CubeTemplateCenter rewrites it to
// the 0755 of the directory the ext4 build exports into, so both formats
// show the same root.
const MetaRootMode fs.FileMode = 0o755

// LayerArgs returns the mkfs.erofs arguments for layer blobs and the inject
// layer, to be followed by -U <uuid> and the output path.
func LayerArgs() []string { return slices.Clone(layerArgs) }

// MetaArgs returns the mkfs.erofs arguments for the meta image, to be
// followed by -U <uuid>, the output path and the blob paths.
func MetaArgs() []string { return slices.Clone(metaArgs) }

// ConverterID derives the converter id from the pinned tool version,
// parameters, meta root mode and Go-side processing version:
// "erofs-utils-<version>-<first 12 hex of their sha256>".
func ConverterID() string {
	identity := fmt.Sprintf("%s %s|layer:%s|meta:%s|meta-root-mode:%#o|processing:%d", ConverterTool, ConverterVersion,
		strings.Join(layerArgs, " "), strings.Join(metaArgs, " "), uint32(MetaRootMode), ProcessingVersion)
	sum := sha256.Sum256([]byte(identity))
	return "erofs-utils-" + ConverterVersion + "-" + hex.EncodeToString(sum[:])[:12]
}
