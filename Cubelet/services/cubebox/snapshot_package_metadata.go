// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

// snapshotPackageMetadataFile is the package descriptor the shim writes next to
// the captured VM config. Cold boot reads it for the guest runtime identity and
// for the writable layer.
const snapshotPackageMetadataFile = "metadata.json"

// snapshotPackageWritableLayerKey is the descriptor field Cubelet adds after a
// capture: the overlay upper directory the captured rootfs was mounted on.
const snapshotPackageWritableLayerKey = "rootfs_writable_layer"

// snapshotPackageRootfsCaptureKey records how that rootfs was committed. A
// rootfs-only cross-node restore trusts this image, so the artifact itself has
// to say whether the guest was quiesced when it was taken.
const snapshotPackageRootfsCaptureKey = "rootfs_capture"

// recordSnapshotPackage records what a cold boot needs: the overlay upper
// directory and how the rootfs was committed. An empty layer means the shim's
// descriptor is already correct; the capture is always written.
func recordSnapshotPackage(specDir, layer string, capture snapshotmode.Capture) error {
	layer = strings.TrimSpace(layer)
	return mutateSnapshotPackageMetadata(specDir, "snapshot metadata",
		func(fields map[string]json.RawMessage) error {
			if layer != "" {
				encoded, err := json.Marshal(layer)
				if err != nil {
					return fmt.Errorf("encode writable layer: %w", err)
				}
				fields[snapshotPackageWritableLayerKey] = encoded
			}
			encoded, err := json.Marshal(capture.String())
			if err != nil {
				return fmt.Errorf("encode rootfs capture: %w", err)
			}
			fields[snapshotPackageRootfsCaptureKey] = encoded
			return nil
		})
}

// recordWritableLayer records only the overlay upper directory. Pause packages
// are resumed from their memory image and are never a cross-node snapshot
// source, so they carry no capture marker and a package without a descriptor
// stays a no-op.
func recordWritableLayer(specDir, layer string) error {
	layer = strings.TrimSpace(layer)
	if layer == "" {
		return nil
	}
	return mutateSnapshotPackageMetadata(specDir, "snapshot metadata",
		func(fields map[string]json.RawMessage) error {
			encoded, err := json.Marshal(layer)
			if err != nil {
				return fmt.Errorf("encode writable layer: %w", err)
			}
			fields[snapshotPackageWritableLayerKey] = encoded
			return nil
		})
}

// mutateSnapshotPackageMetadata rewrites the package descriptor in place as a
// field map: fields this side does not understand are preserved byte for byte.
// Publishing goes through a temporary file and a rename so a torn write cannot
// leave a package that cannot boot.
func mutateSnapshotPackageMetadata(
	specDir, label string, mutate func(fields map[string]json.RawMessage) error,
) error {
	path := filepath.Join(specDir, snapshotPackageMetadataFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", label, err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("parse %s: %w", label, err)
	}
	if fields == nil {
		return fmt.Errorf("parse %s: expected JSON object", label)
	}
	if err := mutate(fields); err != nil {
		return err
	}
	updated, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", label, err)
	}
	// Both failure branches remove the staging file: os.WriteFile can leave a
	// partial file behind (ENOSPC/EDQUOT), and the JFS uploader walks every
	// regular file in the metadata directory, so a stray one would be packaged.
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, updated, 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", label, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("publish %s: %w", label, err)
	}
	return nil
}
