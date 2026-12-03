// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"strings"
	"testing"
)

func TestSafePrintImageSpecMasksCredentials(t *testing.T) {
	spec := &ImageSpec{
		Image: "repo/image:tag",
		Annotations: map[string]string{
			MasterAnnotationsImageUserName:          "user",
			MasterAnnotationsImagetoken:             "secret-token",
			MasterAnnotationRootfsArtifactToken:     "artifact-token",
			MasterAnnotationRootfsArtifactURL:       "http://master:8089/cube/template/artifact/download?artifact_id=rfs-1&token=url-token",
			MasterAnnotationRootfsArtifactDirectURL: "https://s3.example/b/rfs.ext4?X-Amz-Signature=secret-sig",
			"plain.key":                             "visible",
		},
	}
	out := SafePrintImageSpec(spec)
	if strings.Contains(out, "secret-token") {
		t.Errorf("SafePrintImageSpec leaked token: %s", out)
	}
	if strings.Contains(out, "artifact-token") {
		t.Errorf("SafePrintImageSpec leaked artifact token: %s", out)
	}
	if strings.Contains(out, "url-token") || !strings.Contains(out, "artifact_id=rfs-1") {
		t.Errorf("SafePrintImageSpec must hide only the token in the artifact url: %s", out)
	}
	if strings.Contains(out, "secret-sig") {
		t.Errorf("SafePrintImageSpec leaked presigned url: %s", out)
	}
	if !strings.Contains(out, "\"plain.key\":\"visible\"") {
		t.Errorf("non-sensitive annotation should stay visible: %s", out)
	}
	// The input spec must be left untouched.
	if got := spec.GetToken(); got != "secret-token" {
		t.Errorf("original spec mutated: token = %q", got)
	}
	if got := spec.GetUsername(); got != "user" {
		t.Errorf("original spec mutated: username = %q", got)
	}
}

func TestSafePrintImageSpecNil(t *testing.T) {
	if got := SafePrintImageSpec(nil); got != "nil" {
		t.Errorf("SafePrintImageSpec(nil) = %q, want %q", got, "nil")
	}
}
