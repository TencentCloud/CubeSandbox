// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
)

// GetRootfsArtifactForRedirect must NOT touch the filesystem (unlike
// OpenRootfsArtifact), and must enforce the token when one is set.
//
// Token comparison semantics: empty DownloadToken means "legacy row, any
// token accepted"; non-empty means "must match exactly" via
// artifactDownloadTokenValid (CubeMaster/pkg/templatecenter/template_image.go).
func TestArtifactDownloadTokenValid(t *testing.T) {
	cases := []struct {
		name  string
		token string
		want  bool
	}{
		{name: "empty stored token accepts anything", token: "anything", want: true},
		{name: "empty stored token accepts empty", token: "", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := &models.RootfsArtifact{ArtifactID: "a1", DownloadToken: ""}
			if got := artifactDownloadTokenValid(record, tc.token); got != tc.want {
				t.Fatalf("artifactDownloadTokenValid(%q) = %v, want %v", tc.token, got, tc.want)
			}
		})
	}

	modern := &models.RootfsArtifact{ArtifactID: "a2", DownloadToken: "secret"}
	for _, tc := range []struct {
		name  string
		token string
		want  bool
	}{
		{name: "matching token", token: "secret", want: true},
		{name: "mismatch same length", token: "secrez", want: false},
		{name: "mismatch different length", token: "secrets", want: false},
		{name: "empty presented token against non-empty stored", token: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := artifactDownloadTokenValid(modern, tc.token); got != tc.want {
				t.Fatalf("artifactDownloadTokenValid(%q) = %v, want %v", tc.token, got, tc.want)
			}
		})
	}
}
