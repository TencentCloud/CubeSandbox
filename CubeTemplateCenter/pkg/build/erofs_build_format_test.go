// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
)

func TestResolveBuildRootfsFormat(t *testing.T) {
	cases := []struct {
		name       string
		format     string
		mode       image.ExportMode
		wantFormat string
		wantNote   bool
	}{
		{"no format requested", "", image.ExportModeDocker, templatecenter.RootfsFormatExt4, false},
		{"erofs on native", "erofs", image.ExportModeNative, templatecenter.RootfsFormatEROFS, false},
		{"erofs on dockerless", "erofs", image.ExportModeDockerless, templatecenter.RootfsFormatEROFS, false},
		{"erofs on docker falls back", "erofs", image.ExportModeDocker, templatecenter.RootfsFormatExt4, true},
		{"erofs case insensitive", "ErOfS", image.ExportModeNative, templatecenter.RootfsFormatEROFS, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &types.CreateTemplateFromImageReq{RootfsFormat: tc.format}
			format, note := resolveBuildRootfsFormat(req, tc.mode)
			if format != tc.wantFormat {
				t.Fatalf("format = %q, want %q", format, tc.wantFormat)
			}
			if (note != "") != tc.wantNote {
				t.Fatalf("note = %q, want non-empty=%v", note, tc.wantNote)
			}
		})
	}
}

// TestResolveBuildRootfsFormatRewritesRequest checks that a fallback to ext4
// mutates the SAME request pointer, since the fingerprint is computed from
// req after this call: an ext4 artifact must never carry an EROFS
// fingerprint.
func TestResolveBuildRootfsFormatRewritesRequest(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{RootfsFormat: "erofs"}
	format, note := resolveBuildRootfsFormat(req, image.ExportModeDocker)
	if format != templatecenter.RootfsFormatExt4 {
		t.Fatalf("format = %q, want ext4", format)
	}
	if note == "" {
		t.Fatal("expected a non-empty fallback note")
	}
	if req.RootfsFormat != templatecenter.RootfsFormatExt4 {
		t.Fatalf("req.RootfsFormat = %q, want it rewritten to ext4", req.RootfsFormat)
	}
}

// TestResolveBuildRootfsFormatFallbackFingerprintsLikeExt4 verifies that a
// request rewritten from erofs to ext4 (docker engine fallback) fingerprints
// identically to a request that never asked for erofs: a rebuild of the same
// spec must hit the same cached ext4 artifact regardless of which path it
// took to resolve ext4.
func TestResolveBuildRootfsFormatFallbackFingerprintsLikeExt4(t *testing.T) {
	plainExt4 := &types.CreateTemplateFromImageReq{RootfsFormat: ""}
	fellBack := &types.CreateTemplateFromImageReq{RootfsFormat: "erofs"}

	format, note := resolveBuildRootfsFormat(fellBack, image.ExportModeDocker)
	if format != templatecenter.RootfsFormatExt4 || note == "" {
		t.Fatalf("resolveBuildRootfsFormat = (%q, %q), want (ext4, <non-empty>)", format, note)
	}

	const digest, ca, envdSHA = "sha256:deadbeef", "", ""
	wantFP := templatecenter.BuildTemplateSpecFingerprintWithEnvdSHA(plainExt4, digest, ca, envdSHA)
	gotFP := templatecenter.BuildTemplateSpecFingerprintWithEnvdSHA(fellBack, digest, ca, envdSHA)
	if gotFP != wantFP {
		t.Fatalf("fingerprint of the ext4 fallback = %s, want %s (same as a request that never asked for erofs)", gotFP, wantFP)
	}
}

func TestIsEROFSArtifactRow(t *testing.T) {
	cases := []struct {
		name string
		row  *models.RootfsArtifact
		want bool
	}{
		{"nil row", nil, false},
		{"erofs format lowercase", &models.RootfsArtifact{RootfsFormat: "erofs"}, true},
		{"erofs format uppercase", &models.RootfsArtifact{RootfsFormat: "EROFS"}, true},
		{"erofs format padded", &models.RootfsArtifact{RootfsFormat: "  erofs  "}, true},
		{"plain ext4 row", &models.RootfsArtifact{RootfsFormat: "ext4", Ext4SHA256: "sha256:cafebabe"}, false},
		{"empty row", &models.RootfsArtifact{}, false},
		{
			"layout digest without format column set",
			&models.RootfsArtifact{RootfsFormat: "", Ext4SHA256: layoutDigestFixture(t)},
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEROFSArtifactRow(tc.row); got != tc.want {
				t.Fatalf("isEROFSArtifactRow(%+v) = %v, want %v", tc.row, got, tc.want)
			}
		})
	}
}

// layoutDigestFixture returns a string that rootfsmanifest.IsLayoutDigest
// recognizes, built the same way Ext4SHA256 is overloaded to carry a layout
// digest for legacy EROFS rows (see isEROFSArtifactRow's doc comment).
func layoutDigestFixture(t *testing.T) string {
	t.Helper()
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("build manifest fixture: %v", err)
	}
	digest, err := m.CompositeDigest()
	if err != nil {
		t.Fatalf("CompositeDigest: %v", err)
	}
	return digest
}
