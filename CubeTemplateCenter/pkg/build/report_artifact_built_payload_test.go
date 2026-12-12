// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"sort"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// v0.9.0BuiltPayloadKeys is the exact BUILT payload key set reportArtifactBuilt
// produced before layered EROFS existed (no rootfs_format field at all).
// Item 3 of the fixup ticket requires that a plain ext4 build (formatNote
// == "") still produces exactly this set: adding the EROFS path must never
// change what an ext4-only deployment's CubeMaster callback receives.
var v090BuiltPayloadKeys = []string{
	"status", "phase", "progress", "artifact_id", "artifact_status",
	"template_spec_fingerprint", "source_image_digest", "image_config_json",
	"master_node_ip", "cube_egress_ca_baked", "cube_egress_ca_fingerprint",
	"cube_egress_ca_targets_written", "ext4_path", "ext4_sha256", "ext4_size_bytes",
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestReportArtifactBuiltPayloadKeysMatchV090WhenNoFormatNote(t *testing.T) {
	reporter, cr := newCapturingReporter(t, nil)
	source := &image.PreparedSource{Digest: "sha256:" + hexFill('a'), ConfigJSON: "{}", MasterNodeIP: "http://master.example"}
	result := &image.BuildResult{Ext4Path: "/data/rfs-1.ext4", SHA256: "sha256:" + hexFill('b'), SizeBytes: 1024}

	err := reportArtifactBuilt(context.Background(), "job-keys-1", result, "rfs-keys-1", "fp-keys-1", "",
		source, reporter, cube_egress_ca.Result{}, "", false, nil, "", nil, cubelog.WithContext(context.Background()))
	if err != nil {
		t.Fatalf("reportArtifactBuilt: %v", err)
	}
	built := cr.byStatus("BUILT")
	if built == nil {
		t.Fatalf("no BUILT report captured; reports=%+v", cr.snapshot())
	}

	want := append([]string(nil), v090BuiltPayloadKeys...)
	sort.Strings(want)
	got := sortedKeys(built)
	if !equalStringSlices(got, want) {
		t.Fatalf("BUILT payload keys = %v, want exactly the v0.9.0 set %v", got, want)
	}
	if _, ok := built["rootfs_format"]; ok {
		t.Fatal("rootfs_format must not appear when formatNote is empty")
	}
	if _, ok := built["rootfs_format_note"]; ok {
		t.Fatal("rootfs_format_note must not appear when formatNote is empty")
	}
}

func TestReportArtifactBuiltPayloadAddsRootfsFormatAndNoteWhenSet(t *testing.T) {
	reporter, cr := newCapturingReporter(t, nil)
	source := &image.PreparedSource{Digest: "sha256:" + hexFill('a'), ConfigJSON: "{}", MasterNodeIP: "http://master.example"}
	result := &image.BuildResult{Ext4Path: "/data/rfs-2.ext4", SHA256: "sha256:" + hexFill('b'), SizeBytes: 1024}
	const note = "rootfs format erofs was requested, but this image source cannot be read layer by layer"

	err := reportArtifactBuilt(context.Background(), "job-keys-2", result, "rfs-keys-2", "fp-keys-2", note,
		source, reporter, cube_egress_ca.Result{}, "", false, nil, "", nil, cubelog.WithContext(context.Background()))
	if err != nil {
		t.Fatalf("reportArtifactBuilt: %v", err)
	}
	built := cr.byStatus("BUILT")
	if built == nil {
		t.Fatalf("no BUILT report captured; reports=%+v", cr.snapshot())
	}

	want := append(append([]string(nil), v090BuiltPayloadKeys...), "rootfs_format", "rootfs_format_note")
	sort.Strings(want)
	got := sortedKeys(built)
	if !equalStringSlices(got, want) {
		t.Fatalf("BUILT payload keys = %v, want the v0.9.0 set plus rootfs_format/rootfs_format_note: %v", got, want)
	}
	if got := built["rootfs_format"]; got != "ext4" {
		t.Fatalf("rootfs_format = %v, want ext4 (the format actually built)", got)
	}
	if got := built["rootfs_format_note"]; got != note {
		t.Fatalf("rootfs_format_note = %v, want %q", got, note)
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
