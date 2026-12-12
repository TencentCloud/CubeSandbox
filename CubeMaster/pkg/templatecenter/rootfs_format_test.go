// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// stubArtifactObjectStoreConfigured overrides the seam for the duration of
// the test and restores it on cleanup.
func stubArtifactObjectStoreConfigured(t *testing.T, configured bool) {
	t.Helper()
	old := artifactObjectStoreConfigured
	artifactObjectStoreConfigured = func() bool { return configured }
	t.Cleanup(func() { artifactObjectStoreConfigured = old })
}

func TestRootfsFormatForNewBuilds(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		storeOK bool
		want    string
	}{
		{"unset defaults to ext4", "", false, RootfsFormatExt4},
		{"unset with store configured still ext4", "", true, RootfsFormatExt4},
		{"explicit ext4", "ext4", true, RootfsFormatExt4},
		{"erofs without object store falls back", "erofs", false, RootfsFormatExt4},
		{"erofs with object store wins", "erofs", true, RootfsFormatEROFS},
		{"uppercase EROFS with store", "EROFS", true, RootfsFormatEROFS},
		{"invalid value falls back to ext4", "zfs", true, RootfsFormatExt4},
		{"whitespace around valid value", "  erofs  ", true, RootfsFormatEROFS},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvRootfsFormat, c.env)
			stubArtifactObjectStoreConfigured(t, c.storeOK)
			require.Equal(t, c.want, rootfsFormatForNewBuilds(context.Background()))
		})
	}
}

func TestApplyRootfsFormatOverwritesCallerValue(t *testing.T) {
	t.Setenv(EnvRootfsFormat, "erofs")
	stubArtifactObjectStoreConfigured(t, true)
	req := &types.CreateTemplateFromImageReq{RootfsFormat: "something-the-caller-sent"}
	applyRootfsFormat(context.Background(), req)
	require.Equal(t, RootfsFormatEROFS, req.RootfsFormat)

	t.Setenv(EnvRootfsFormat, "ext4")
	req2 := &types.CreateTemplateFromImageReq{RootfsFormat: "erofs"}
	applyRootfsFormat(context.Background(), req2)
	require.Empty(t, req2.RootfsFormat, "ext4 must stay implicit (empty), not the literal string ext4")

	require.NotPanics(t, func() { applyRootfsFormat(context.Background(), nil) })
}

func TestRequestRootfsFormatJSONOmitsExt4(t *testing.T) {
	// ext4 (empty RootfsFormat): the field must be entirely absent from the
	// JSON, so persisted request_json (and its fingerprint) is byte-identical
	// to a pre-format request.
	ext4 := &types.CreateTemplateFromImageReq{TemplateID: "tpl-1"}
	raw, err := json.Marshal(ext4)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "rootfs_format")
	require.Equal(t, RootfsFormatExt4, requestRootfsFormat(ext4))

	erofs := &types.CreateTemplateFromImageReq{TemplateID: "tpl-1", RootfsFormat: RootfsFormatEROFS}
	raw2, err := json.Marshal(erofs)
	require.NoError(t, err)
	require.Contains(t, string(raw2), `"rootfs_format":"erofs"`)
	require.Equal(t, RootfsFormatEROFS, requestRootfsFormat(erofs))

	require.Equal(t, RootfsFormatExt4, requestRootfsFormat(nil))
	mixedCase := &types.CreateTemplateFromImageReq{RootfsFormat: " ErOfS "}
	require.Equal(t, RootfsFormatEROFS, requestRootfsFormat(mixedCase))
}

func TestArtifactRootfsFormatAndIsEROFSArtifact(t *testing.T) {
	require.Equal(t, RootfsFormatExt4, artifactRootfsFormat(nil))
	require.False(t, isEROFSArtifact(nil))

	legacyRow := &models.RootfsArtifact{} // written before the column existed
	require.Equal(t, RootfsFormatExt4, artifactRootfsFormat(legacyRow))
	require.False(t, isEROFSArtifact(legacyRow))

	ext4Row := &models.RootfsArtifact{RootfsFormat: RootfsFormatExt4}
	require.Equal(t, RootfsFormatExt4, artifactRootfsFormat(ext4Row))
	require.False(t, isEROFSArtifact(ext4Row))

	erofsRow := &models.RootfsArtifact{RootfsFormat: " EROFS "}
	require.Equal(t, RootfsFormatEROFS, artifactRootfsFormat(erofsRow))
	require.True(t, isEROFSArtifact(erofsRow))
}

func TestRootfsArtifactFormat(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()

	got, err := RootfsArtifactFormat(ctx, "")
	require.NoError(t, err)
	require.Equal(t, RootfsFormatExt4, got)

	got, err = RootfsArtifactFormat(ctx, "does-not-exist")
	require.NoError(t, err)
	require.Equal(t, RootfsFormatExt4, got)

	require.NoError(t, db.Create(&models.RootfsArtifact{ArtifactID: "art-ext4", TemplateSpecFingerprint: "art-ext4"}).Error)
	got, err = RootfsArtifactFormat(ctx, "art-ext4")
	require.NoError(t, err)
	require.Equal(t, RootfsFormatExt4, got)

	require.NoError(t, db.Create(&models.RootfsArtifact{ArtifactID: "art-erofs", TemplateSpecFingerprint: "art-erofs", RootfsFormat: RootfsFormatEROFS}).Error)
	got, err = RootfsArtifactFormat(ctx, "art-erofs")
	require.NoError(t, err)
	require.Equal(t, RootfsFormatEROFS, got)

	// Soft-deleted rows still count.
	require.NoError(t, db.Where("artifact_id = ?", "art-erofs").Delete(&models.RootfsArtifact{}).Error)
	got, err = RootfsArtifactFormat(ctx, "art-erofs")
	require.NoError(t, err)
	require.Equal(t, RootfsFormatEROFS, got, "a soft-deleted artifact row still reports its real format")
}

// TestFingerprintExt4UnchangedByRootfsFormat is the required regression test:
// every existing ext4 request must keep exactly the fingerprint it had
// before rootfs formats existed.
func TestFingerprintExt4UnchangedByRootfsFormat(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{
		SourceImageRef: "registry.example.com/app:v1",
		TemplateID:     "tpl-fp-ext4",
	}
	fp := buildTemplateSpecFingerprintWithEnvdSHA(req, "sha256:source", "ca-fp", "sha256:envd")

	// Reproduce the pre-rootfs-format (v0.9.0) payload, which has no
	// rootfs_format or converter_id fields, independently, and confirm the
	// fingerprint matches.
	legacyPayload := struct {
		SourceImageDigest       string                   `json:"source_image_digest"`
		User                    *fingerprintTemplateUser `json:"user,omitempty"`
		CubeEgressCAFingerprint string                   `json:"cube_egress_ca_fingerprint,omitempty"`
		EnvdBinarySHA256        string                   `json:"envd_binary_sha256,omitempty"`
		RuntimeCATrustVersion   string                   `json:"runtime_ca_trust_version,omitempty"`
	}{
		SourceImageDigest:       "sha256:source",
		User:                    fingerprintUserIdentity(req),
		CubeEgressCAFingerprint: "ca-fp",
		EnvdBinarySHA256:        "sha256:envd",
		RuntimeCATrustVersion:   runtimeCATrustVersion("ca-fp"),
	}
	legacyBytes, err := json.Marshal(legacyPayload)
	require.NoError(t, err)
	sum := sha256.Sum256(legacyBytes)
	legacyFP := hex.EncodeToString(sum[:])
	require.Equal(t, legacyFP, fp, "an ext4 request's fingerprint must be byte-identical to the pre-rootfs-format payload")
}

func TestFingerprintChangesForEROFS(t *testing.T) {
	ext4Req := &types.CreateTemplateFromImageReq{SourceImageRef: "registry.example.com/app:v1", TemplateID: "tpl-fp"}
	erofsReq := &types.CreateTemplateFromImageReq{SourceImageRef: "registry.example.com/app:v1", TemplateID: "tpl-fp", RootfsFormat: RootfsFormatEROFS}

	ext4FP := buildTemplateSpecFingerprintWithEnvdSHA(ext4Req, "sha256:source", "", "")
	erofsFP := buildTemplateSpecFingerprintWithEnvdSHA(erofsReq, "sha256:source", "", "")
	require.NotEqual(t, ext4FP, erofsFP, "an erofs request must fingerprint differently from an otherwise-identical ext4 request")

	// Deterministic: recomputing gives the same value.
	require.Equal(t, erofsFP, buildTemplateSpecFingerprintWithEnvdSHA(erofsReq, "sha256:source", "", ""))

	// The erofs payload is the legacy payload plus the format and the pinned
	// converter id, so a new converter splits the artifacts it builds.
	require.NotEmpty(t, rootfsmanifest.ConverterID())
	erofsPayload := struct {
		SourceImageDigest string                   `json:"source_image_digest"`
		User              *fingerprintTemplateUser `json:"user,omitempty"`
		RootfsFormat      string                   `json:"rootfs_format,omitempty"`
		ConverterID       string                   `json:"converter_id,omitempty"`
	}{
		SourceImageDigest: "sha256:source",
		User:              fingerprintUserIdentity(erofsReq),
		RootfsFormat:      RootfsFormatEROFS,
		ConverterID:       rootfsmanifest.ConverterID(),
	}
	erofsBytes, err := json.Marshal(erofsPayload)
	require.NoError(t, err)
	sum := sha256.Sum256(erofsBytes)
	require.Equal(t, hex.EncodeToString(sum[:]), erofsFP, "the erofs fingerprint must fold in the format and the converter id")
}
