// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
)

// Regression coverage for the P1 bug where READY-artifact reuse only ever
// checked os.Stat(Ext4Path), so an S3-backed artifact built by a sibling TC
// replica (no shared local disk) was always treated as "missing" and
// silently rebuilt instead of reused.

func TestArtifactDataExistsS3ObjectConfirmed(t *testing.T) {
	artifact := &models.RootfsArtifact{
		ArtifactID:  "rfs-1",
		ArtifactURL: "https://s3.example.com/bucket/rfs-1",
		Ext4Path:    filepath.Join(t.TempDir(), "does-not-exist.ext4"), // local copy absent on this replica
	}
	statS3 := func() (bool, error) { return true, nil }

	reason, ok := artifactDataExists(artifact, statS3)
	if !ok {
		t.Fatalf("expected reuse when S3 HEAD confirms the object exists, reason=%q", reason)
	}
}

func TestArtifactDataExistsS3ObjectMissing(t *testing.T) {
	artifact := &models.RootfsArtifact{
		ArtifactID:  "rfs-2",
		ArtifactURL: "https://s3.example.com/bucket/rfs-2",
		Ext4Path:    filepath.Join(t.TempDir(), "does-not-exist.ext4"),
	}
	statS3 := func() (bool, error) { return false, nil }

	if _, ok := artifactDataExists(artifact, statS3); ok {
		t.Fatal("expected no-reuse when S3 HEAD confirms the object is gone")
	}
}

func TestArtifactDataExistsS3ErrorFallsBackToLocalDisk(t *testing.T) {
	dir := t.TempDir()
	ext4Path := filepath.Join(dir, "rootfs.ext4")
	if err := os.WriteFile(ext4Path, []byte("data"), 0o644); err != nil {
		t.Fatalf("write ext4: %v", err)
	}
	artifact := &models.RootfsArtifact{
		ArtifactID:  "rfs-3",
		ArtifactURL: "https://s3.example.com/bucket/rfs-3",
		Ext4Path:    ext4Path,
	}
	statS3 := func() (bool, error) { return false, errors.New("network timeout") }

	if _, ok := artifactDataExists(artifact, statS3); !ok {
		t.Fatal("expected fallback to local disk when the S3 HEAD request itself errors")
	}
}

func TestArtifactDataExistsBackendWithoutURL(t *testing.T) {
	artifact := &models.RootfsArtifact{
		ArtifactID:     "rfs-backend",
		StorageBackend: "fs",
		Ext4Path:       filepath.Join(t.TempDir(), "does-not-exist.ext4"),
	}
	statS3 := func() (bool, error) { return true, nil }
	if _, ok := artifactDataExists(artifact, statS3); !ok {
		t.Fatal("expected reuse when storage_backend is set even without artifact_url")
	}
}

func TestArtifactDataExistsLocalOnlyArtifact(t *testing.T) {
	dir := t.TempDir()
	ext4Path := filepath.Join(dir, "rootfs.ext4")
	if err := os.WriteFile(ext4Path, []byte("data"), 0o644); err != nil {
		t.Fatalf("write ext4: %v", err)
	}
	artifact := &models.RootfsArtifact{
		ArtifactID: "rfs-4",
		Ext4Path:   ext4Path,
		// ArtifactURL empty: local-only artifact, no S3 involved.
	}

	if _, ok := artifactDataExists(artifact, nil); !ok {
		t.Fatal("expected reuse for a local-only artifact whose ext4 file exists")
	}

	artifact.Ext4Path = filepath.Join(dir, "missing.ext4")
	if _, ok := artifactDataExists(artifact, nil); ok {
		t.Fatal("expected no-reuse for a local-only artifact whose ext4 file is missing")
	}
}

// fakeArtifactS3 is an in-memory artifactS3Ops for presign-guard tests.
type fakeArtifactS3 struct {
	objects map[string]bool
}

func (f *fakeArtifactS3) Stat(_ context.Context, artifactID string) (bool, error) {
	return f.objects[artifactID], nil
}

func (f *fakeArtifactS3) PresignedGetURL(_ context.Context, artifactID string) (string, error) {
	return "https://s3.example.com/bucket/" + artifactID + ".ext4?sig=x", nil
}

// Regression: reusing a legacy artifact that predates S3 (artifact_url empty,
// ext4 on local disk, nothing in the bucket) must NOT produce a presigned URL
// -- the signed URL 404s for cubelets and marks the row S3-backed, skipping
// the working local-file serving path.
func TestArtifactPresignedURLSkipsObjectsMissingFromBucket(t *testing.T) {
	s3 := &fakeArtifactS3{objects: map[string]bool{}}
	logger := log.G(context.Background())
	if got := artifactPresignedURL(context.Background(), true, s3, "rfs-legacy", logger); got != "" {
		t.Fatalf("expected empty URL for an object that was never uploaded, got %q", got)
	}
}

func TestArtifactPresignedURLSignsExistingObject(t *testing.T) {
	s3 := &fakeArtifactS3{objects: map[string]bool{"rfs-fresh": true}}
	logger := log.G(context.Background())
	got := artifactPresignedURL(context.Background(), true, s3, "rfs-fresh", logger)
	if !strings.Contains(got, "rfs-fresh.ext4") {
		t.Fatalf("expected presigned URL for an existing object, got %q", got)
	}
}

func TestArtifactPresignedURLDisabledWhenS3Off(t *testing.T) {
	s3 := &fakeArtifactS3{objects: map[string]bool{"rfs-1": true}}
	logger := log.G(context.Background())
	if got := artifactPresignedURL(context.Background(), false, s3, "rfs-1", logger); got != "" {
		t.Fatalf("expected empty URL when S3 is disabled, got %q", got)
	}
}

// TestPostExportHeldPathsCoversHookTargets runs the real post-export hook steps
// (user resolution, envd injection, CubeEgress CA baking) and verifies every
// touched file is declared in postExportHeldPaths(), and that envdPayload stays
// reusable across a fallback re-injection before ReleaseData().
func TestPostExportHeldPathsCoversHookTargets(t *testing.T) {
	if emptyPaths, emptyDirs := postExportHeldPaths(nil, nil, nil); len(emptyPaths) != 0 || len(emptyDirs) != 0 {
		t.Fatalf("postExportHeldPaths(nil, nil, nil) = (%v, %v), want empty", emptyPaths, emptyDirs)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	envdBytes := append([]byte{0x7f, 'E', 'L', 'F'}, bytes.Repeat([]byte{'x'}, 32)...)
	payload, err := templatecenter.NewEnvdInjectionPayloadFromBytes(envdBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer payload.ReleaseData()

	req := &types.CreateTemplateFromImageReq{
		ContainerOverrides: &types.ContainerOverrides{
			SecurityContext: &types.ContainerSecurityContext{RunAsUsername: "sandbox"},
		},
	}
	paths, dirs := postExportHeldPaths(req, payload, caPEM)
	pathSet, dirSet := make(map[string]bool, len(paths)), make(map[string]bool, len(dirs))
	for _, p := range paths {
		pathSet[p] = true
	}
	for _, d := range dirs {
		dirSet[d] = true
	}

	assertAllFilesHeld := func(root string) {
		t.Helper()
		if err := filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, full)
			if err == nil && !pathSet[filepath.ToSlash(rel)] {
				t.Errorf("hook wrote %q not declared in postExportHeldPaths()", rel)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Case 1: full rootfs with bundle files and anchor dirs present.
	rootfs := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		full := filepath.Join(rootfs, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("etc/passwd", []byte("sandbox:x:1000:1000::/home/sandbox:/bin/sh\n"))
	for _, rel := range cube_egress_ca.BundleFiles() {
		mustWrite(rel, []byte("# existing bundle\n"))
	}
	for _, rel := range cube_egress_ca.AnchorDirs() {
		if err := os.MkdirAll(filepath.Join(rootfs, rel), 0o755); err != nil {
			t.Fatal(err)
		}
		if !dirSet[rel] {
			t.Errorf("postExportHeldPaths missing anchor dir %q", rel)
		}
	}
	if resolved, err := templatecenter.ResolveTemplateUserFromRootfs(rootfs, req); err != nil || resolved == nil || resolved.UID != 1000 {
		t.Fatalf("ResolveTemplateUserFromRootfs = (%+v, %v), want uid 1000", resolved, err)
	}
	if _, err := templatecenter.InjectEnvdPayloadIntoRootfs(context.Background(), rootfs, payload); err != nil {
		t.Fatal(err)
	}
	if res, err := cube_egress_ca.Bake(rootfs, caPEM); err != nil || !res.Baked {
		t.Fatalf("Bake = (%+v, %v), want Baked=true", res, err)
	}
	assertAllFilesHeld(rootfs)

	// Case 2: distroless rootfs (seedBundlePath) + fallback envd re-injection.
	emptyRootfs := t.TempDir()
	if res, err := cube_egress_ca.Bake(emptyRootfs, caPEM); err != nil || !res.Seeded {
		t.Fatalf("Bake(empty) = (%+v, %v), want Seeded=true", res, err)
	}
	if _, err := templatecenter.InjectEnvdPayloadIntoRootfs(context.Background(), emptyRootfs, payload); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(emptyRootfs, constants.CubeEnvdInImagePath)); err != nil || !bytes.Equal(got, envdBytes) {
		t.Fatalf("fallback envd mismatch: len=%d err=%v", len(got), err)
	}
	assertAllFilesHeld(emptyRootfs)
}

func TestPostExportImageErrorsClassifyAsPermanent(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "test-perm-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	caFP, err := cube_egress_ca.FingerprintOf(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	envdBytes := append([]byte{0x7f, 'E', 'L', 'F'}, bytes.Repeat([]byte{'A'}, 32)...)
	payload, err := templatecenter.NewEnvdInjectionPayloadFromBytes(envdBytes)
	if err != nil {
		t.Fatal(err)
	}

	// 1. CA bake image layout error (non-directory intermediate) must classify as image error -> ErrPostExportPermanent.
	caBadRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(caBadRoot, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caBadRoot, "etc/ssl"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, caErr := ApplyCubeEgressCAToRootfs(context.Background(), caBadRoot, caPEM, caFP)
	if caErr == nil || !cube_egress_ca.IsImageError(caErr) {
		t.Fatalf("ApplyCubeEgressCAToRootfs err=%v, want IsImageError=true", caErr)
	}
	wrappedCA := errors.Join(image.ErrPostExportPermanent, caErr)
	if !errors.Is(wrappedCA, image.ErrPostExportPermanent) || !cube_egress_ca.IsImageError(wrappedCA) {
		t.Fatalf("wrapped CA error lost sentinel: %v", wrappedCA)
	}

	// 2. Envd inject image layout error (leaf symlink) must classify as image error.
	envdBadRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(envdBadRoot, "usr/local/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(envdBadRoot, constants.CubeEnvdInImagePath)); err != nil {
		t.Fatal(err)
	}
	_, envdErr := templatecenter.InjectEnvdPayloadIntoRootfs(context.Background(), envdBadRoot, payload)
	if envdErr == nil || !templatecenter.IsEnvdInjectImageError(envdErr) {
		t.Fatalf("InjectEnvdPayloadIntoRootfs err=%v, want IsEnvdInjectImageError=true", envdErr)
	}
}
