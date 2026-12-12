// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// TestReportExistingEROFSArtifactPayload verifies that reusing a READY EROFS
// artifact reports BUILT with the EXISTING manifest (never rebuilt), the
// right digest, every layer's diff id as reused, and the row's own storage
// backend.
func TestReportExistingEROFSArtifactPayload(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	encoded, err := m.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	wantDigest, err := m.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}

	existing := &models.RootfsArtifact{
		ArtifactID:      "rfs-fixture-001",
		StorageBackend:  "fs",
		RootfsManifest:  string(encoded),
		ImageConfigJSON: `{"config":"from-existing"}`,
	}
	source := &image.PreparedSource{ConfigJSON: `{"config":"from-request"}`}

	reporter, cr := newCapturingReporter(t, nil)
	logger := cubelog.WithContext(context.Background())

	if err := reportExistingEROFSArtifact(context.Background(), "job-reuse-1", existing, "fp-reuse-1", source, reporter, nil, "", logger); err != nil {
		t.Fatalf("reportExistingEROFSArtifact: %v", err)
	}

	built := cr.byStatus(templatecenter.JobStatusBuilt)
	if built == nil {
		t.Fatalf("no BUILT report sent, got: %+v", cr.snapshot())
	}
	if format, _ := built["rootfs_format"].(string); format != templatecenter.RootfsFormatEROFS {
		t.Fatalf("rootfs_format = %v, want %q", built["rootfs_format"], templatecenter.RootfsFormatEROFS)
	}
	if manifest, _ := built["rootfs_manifest"].(string); manifest != string(encoded) {
		t.Fatalf("rootfs_manifest does not match the EXISTING artifact's manifest; it must not be rebuilt")
	}
	if digest, _ := built["rootfs_manifest_digest"].(string); digest != wantDigest {
		t.Fatalf("rootfs_manifest_digest = %v, want %q", built["rootfs_manifest_digest"], wantDigest)
	}
	if backend, _ := built["storage_backend"].(string); backend != "fs" {
		t.Fatalf("storage_backend = %v, want %q", built["storage_backend"], "fs")
	}
	reused, ok := built["reused_diff_ids"].([]any)
	if !ok || len(reused) != len(m.Layers) {
		t.Fatalf("reused_diff_ids = %v, want one entry per manifest layer (%d)", built["reused_diff_ids"], len(m.Layers))
	}
	for i, l := range m.Layers {
		if reused[i] != l.DiffID {
			t.Fatalf("reused_diff_ids[%d] = %v, want %q", i, reused[i], l.DiffID)
		}
	}
	if _, has := built["ext4_path"]; has {
		t.Fatalf("an EROFS BUILT report must not carry ext4_path, got %+v", built)
	}
}
