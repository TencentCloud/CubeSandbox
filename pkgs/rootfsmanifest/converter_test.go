// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"slices"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// The converter id is pinned: any change to the tool version, its
// parameters, the meta post-processing or the Go-side ProcessingVersion
// renames every layer blob and every EROFS content fingerprint, so it must
// only change together with a deliberate converter upgrade.
func TestConverterIDIsPinnedToToolVersionAndParameters(t *testing.T) {
	if got, want := rootfsmanifest.ConverterID(), "erofs-utils-1.9.4-b1a0f0c2fd2a"; got != want {
		t.Fatalf("ConverterID() = %q, want %q", got, want)
	}
	if rootfsmanifest.MetaRootMode != 0o755 {
		t.Fatalf("MetaRootMode = %#o, want the 0755 root of the ext4 export", rootfsmanifest.MetaRootMode)
	}
	if rootfsmanifest.ConverterVersion != "1.9.4" {
		t.Fatalf("ConverterVersion = %q", rootfsmanifest.ConverterVersion)
	}
	if rootfsmanifest.ProcessingVersion != 1 {
		t.Fatalf("ProcessingVersion = %d, want 1 (bump only together with a deliberate change, and re-pin ConverterID above)",
			rootfsmanifest.ProcessingVersion)
	}
}

func TestConverterArgsMatchThePOCParameters(t *testing.T) {
	wantLayer := []string{"--tar=f", "--aufs", "-b4096", "-Enoinline_data", "-T0", "--mkfs-time", "--quiet"}
	wantMeta := []string{"-b4096", "-T0", "--mkfs-time", "--quiet", "--ovlfs-strip=1"}
	if got := rootfsmanifest.LayerArgs(); !slices.Equal(got, wantLayer) {
		t.Fatalf("LayerArgs() = %v", got)
	}
	if got := rootfsmanifest.MetaArgs(); !slices.Equal(got, wantMeta) {
		t.Fatalf("MetaArgs() = %v", got)
	}
	// Callers append to the returned slices; that must not leak back.
	args := rootfsmanifest.LayerArgs()
	args[0] = "--changed"
	if rootfsmanifest.LayerArgs()[0] != "--tar=f" {
		t.Fatal("LayerArgs returned shared backing storage")
	}
}
