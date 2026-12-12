// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// makeTestCAPEM returns a freshly minted self-signed CA in PEM, so these
// tests exercise the real cube_egress_ca.Bake path the audit used to
// reproduce the Nix and openSUSE/SLES failures.
func makeTestCAPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "cube-egress-test-root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// injectTarEntry is a small tar entry builder used by the distro-style fixture
// layers below.
type injectTarEntry struct {
	name    string
	typ     byte
	mode    int64
	link    string
	content string
}

func buildInjectTestTar(t *testing.T, entries []injectTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link,
			ModTime: time.Unix(1700000000, 0), Format: tar.FormatPAX,
		}
		if e.typ == tar.TypeReg {
			hdr.Size = int64(len(e.content))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", e.name, err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.content)); err != nil {
				t.Fatalf("write tar content %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

const passwdContent = "root:x:0:0:root:/root:/bin/sh\n"

// nixStyleLayerTar mirrors a Nix image: etc/ssl/certs is a symlink into the
// Nix store, whose real bundle file lives outside every inject path.
func nixStyleLayerTar(t *testing.T) []byte {
	t.Helper()
	return buildInjectTestTar(t, []injectTarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, content: passwdContent},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/store/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/store/abc123-nss-cacert/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/store/abc123-nss-cacert/etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/store/abc123-nss-cacert/etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/store/abc123-nss-cacert/etc/ssl/certs/", typ: tar.TypeDir, mode: 0o755},
		{name: "nix/store/abc123-nss-cacert/etc/ssl/certs/ca-bundle.crt", typ: tar.TypeReg, mode: 0o644, content: "NIX IMAGE ROOT CA\n"},
		{name: "etc/ssl/certs", typ: tar.TypeSymlink, mode: 0o777, link: "/nix/store/abc123-nss-cacert/etc/ssl/certs"},
	})
}

// slesStyleLayerTar mirrors an openSUSE/SLES image: etc/ssl/certs is a
// symlink to /var/lib/ca-certificates/pem, also outside every inject path.
func slesStyleLayerTar(t *testing.T) []byte {
	t.Helper()
	return buildInjectTestTar(t, []injectTarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, content: passwdContent},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "var/", typ: tar.TypeDir, mode: 0o755},
		{name: "var/lib/", typ: tar.TypeDir, mode: 0o755},
		{name: "var/lib/ca-certificates/", typ: tar.TypeDir, mode: 0o755},
		{name: "var/lib/ca-certificates/pem/", typ: tar.TypeDir, mode: 0o755},
		{name: "var/lib/ca-certificates/pem/ca-bundle.pem", typ: tar.TypeReg, mode: 0o644, content: "SLES IMAGE ROOT CA\n"},
		{name: "etc/ssl/certs", typ: tar.TypeSymlink, mode: 0o777, link: "/var/lib/ca-certificates/pem"},
	})
}

// debianStyleLayerTar mirrors a Debian/Ubuntu image: a regular bundle file
// plus per-certificate symlinks into /usr/share/ca-certificates (not
// probed, and must not affect the build).
func debianStyleLayerTar(t *testing.T) []byte {
	t.Helper()
	return buildInjectTestTar(t, []injectTarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, content: passwdContent},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/certs/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/certs/ca-certificates.crt", typ: tar.TypeReg, mode: 0o644, content: "DEBIAN IMAGE ROOT CA BUNDLE\n"},
		{name: "usr/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/share/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/share/ca-certificates/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/share/ca-certificates/example.crt", typ: tar.TypeReg, mode: 0o644, content: "EXAMPLE ROOT\n"},
		{name: "etc/ssl/certs/example.pem", typ: tar.TypeSymlink, mode: 0o777, link: "/usr/share/ca-certificates/example.crt"},
	})
}

// fedoraStyleLayerTar mirrors a Fedora image: etc/ssl/certs is a symlink
// into /etc/pki/tls/certs, which is itself under an inject path, so the
// probe resolves cleanly; the real bundle lives directly under etc/pki.
func fedoraStyleLayerTar(t *testing.T) []byte {
	t.Helper()
	return buildInjectTestTar(t, []injectTarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, content: passwdContent},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/pki/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/pki/tls/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/pki/tls/certs/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/pki/tls/certs/ca-bundle.crt", typ: tar.TypeReg, mode: 0o644, content: "FEDORA IMAGE ROOT CA\n"},
		{name: "etc/ssl/certs", typ: tar.TypeSymlink, mode: 0o777, link: "/etc/pki/tls/certs"},
	})
}

// debianHardLinkStyleLayerTar is the Debian-style layer, but
// etc/ssl/certs/ca-certificates.crt is a HARD LINK to a file elsewhere in
// the same layer that is outside every inject path: the content exists in
// the image, but the partial rootfs the inject layer is built from cannot
// hold it.
func debianHardLinkStyleLayerTar(t *testing.T) []byte {
	t.Helper()
	return buildInjectTestTar(t, []injectTarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, content: passwdContent},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/certs/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/share/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/share/ca-certificates/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/share/ca-certificates/bundle.crt", typ: tar.TypeReg, mode: 0o644, content: "HARD LINKED BUNDLE\n"},
		{name: "etc/ssl/certs/ca-certificates.crt", typ: tar.TypeLink, link: "usr/share/ca-certificates/bundle.crt"},
	})
}

func TestErofsBuildInjectSpecHardLinkToUncapturedFileFails(t *testing.T) {
	job, cr := newInjectSpecTestJob(t, debianHardLinkStyleLayerTar(t), makeTestCAPEM(t))
	err := job.run(context.Background())
	if !errors.Is(err, erofs.ErrInjectLinkOutside) {
		t.Fatalf("run() error = %v, want ErrInjectLinkOutside", err)
	}
	if !strings.Contains(err.Error(), "is a hard link to") {
		t.Fatalf("error %q does not identify the problem as a hard link", err)
	}
	assertImageAdvice(t, err)
	if cr.byStatus("BUILT") != nil {
		t.Fatalf("BUILT must never be reported when a probe path is a hard link to uncaptured content, got %+v", cr.snapshot())
	}
	if cr.byStatus("FAILED") == nil {
		t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
	}
}

// newInjectSpecTestJob builds an erofsBuildJob with a real converter and a
// real CA PEM, so its injectSpec exercises the real erofsInjectProbes /
// cube_egress_ca.Bake path.
func newInjectSpecTestJob(t *testing.T, layerTar []byte, caPEM []byte) (*erofsBuildJob, *capturingReporter) {
	t.Helper()
	reporter, cr := newCapturingReporter(t, nil)
	layer := newFakeLayer(layerTar)
	job := &erofsBuildJob{
		JobID: "job-injectspec-1", ArtifactID: "rfs-injectspec-1", Fingerprint: "fp-injectspec-1",
		Request:   &types.CreateTemplateFromImageReq{},
		Source:    &image.PreparedSource{Digest: "sha256:" + hexFill('a'), ConfigJSON: "{}", MasterNodeIP: "http://master.example"},
		Converter: realEROFSConverter(t), Store: newMemObjectStore(), Backend: "fs",
		Blobs: newFakeLeaseIndex(), CAPEM: caPEM, CAFP: "fp-of-ca",
		WorkDir: t.TempDir(), Reporter: reporter, Logger: cubelog.WithContext(context.Background()),
		openImage: oneLayerTarOpen([]erofs.Layer{layer}),
	}
	return job, cr
}

func TestErofsBuildInjectSpecNixStyleFailsWithLinkOutside(t *testing.T) {
	job, cr := newInjectSpecTestJob(t, nixStyleLayerTar(t), makeTestCAPEM(t))
	err := job.run(context.Background())
	if !errors.Is(err, erofs.ErrInjectLinkOutside) {
		t.Fatalf("run() error = %v, want ErrInjectLinkOutside", err)
	}
	assertImageAdvice(t, err)
	if cr.byStatus("BUILT") != nil {
		t.Fatalf("BUILT must never be reported for a Nix-style image with an unreproducible link, got %+v", cr.snapshot())
	}
	if cr.byStatus("FAILED") == nil {
		t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
	}
}

// assertImageAdvice checks that err tells the user how to change the image
// and names no rootfs format.
func assertImageAdvice(t *testing.T, err error) {
	t.Helper()
	if !strings.Contains(err.Error(), "reaches outside the paths a layered EROFS build can inject into safely") ||
		!strings.Contains(err.Error(), "Change the image so these paths are regular files and directories, or links that stay within them") {
		t.Fatalf("error %q does not carry the advice to change the image", err)
	}
	if strings.Contains(err.Error(), "ext4") {
		t.Fatalf("error %q mentions ext4; the advice is about the image", err)
	}
}

func TestErofsBuildInjectSpecSLESStyleFailsWithLinkOutsideNotFileExists(t *testing.T) {
	job, cr := newInjectSpecTestJob(t, slesStyleLayerTar(t), makeTestCAPEM(t))
	err := job.run(context.Background())
	if !errors.Is(err, erofs.ErrInjectLinkOutside) {
		t.Fatalf("run() error = %v, want ErrInjectLinkOutside (not a generic mkdir/file-exists failure)", err)
	}
	if strings.Contains(err.Error(), "file exists") {
		t.Fatalf("error still looks like the old mkdir failure, not the new explicit check: %v", err)
	}
	assertImageAdvice(t, err)
	if cr.byStatus("FAILED") == nil {
		t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
	}
}

func TestErofsBuildInjectSpecDebianStyleBuildsAndBakesOverExistingBundle(t *testing.T) {
	job, cr := newInjectSpecTestJob(t, debianStyleLayerTar(t), makeTestCAPEM(t))
	store := job.Store.(memObjectStore)
	if err := job.run(context.Background()); err != nil {
		t.Fatalf("run(): %v", err)
	}
	built := cr.byStatus("BUILT")
	if built == nil {
		t.Fatalf("no BUILT report captured; reports=%+v", cr.snapshot())
	}
	if baked, _ := built["cube_egress_ca_baked"].(bool); !baked {
		t.Fatalf("cube_egress_ca_baked = %v, want true (the image's own bundle must have been baked into)", built["cube_egress_ca_baked"])
	}
	manifestJSON, _ := built["rootfs_manifest"].(string)
	m, err := rootfsmanifest.Parse([]byte(manifestJSON))
	if err != nil {
		t.Fatalf("parse rootfs_manifest: %v", err)
	}
	bundle := extractInjectBundlePath(t, store, m, "etc/ssl/certs/ca-certificates.crt")
	if !strings.Contains(string(bundle), "DEBIAN IMAGE ROOT CA BUNDLE") {
		t.Fatalf("inject bundle lost the image's own certificates: %q", bundle)
	}
	if !strings.Contains(string(bundle), "BEGIN CERTIFICATE") {
		t.Fatalf("inject bundle does not contain the Cube CA: %q", bundle)
	}
}

func TestErofsBuildInjectSpecFedoraStyleBuilds(t *testing.T) {
	job, cr := newInjectSpecTestJob(t, fedoraStyleLayerTar(t), makeTestCAPEM(t))
	if err := job.run(context.Background()); err != nil {
		t.Fatalf("run(): %v", err)
	}
	built := cr.byStatus("BUILT")
	if built == nil {
		t.Fatalf("no BUILT report captured; reports=%+v", cr.snapshot())
	}
	if baked, _ := built["cube_egress_ca_baked"].(bool); !baked {
		t.Fatalf("cube_egress_ca_baked = %v, want true", built["cube_egress_ca_baked"])
	}
}

// extractInjectBundlePath fetches the inject blob of m from store, extracts
// it with fsck.erofs (next to the pinned mkfs.erofs, else on PATH), and
// returns the bytes of path inside it. Without fsck.erofs it skips the test,
// or fails it in CI like realEROFSConverter.
func extractInjectBundlePath(t *testing.T, store memObjectStore, m *rootfsmanifest.Manifest, path string) []byte {
	t.Helper()
	fsck := "fsck.erofs"
	if mkfs := os.Getenv("CUBE_TEMPLATE_CENTER_MKFS_EROFS"); mkfs != "" {
		fsck = filepath.Join(filepath.Dir(mkfs), "fsck.erofs")
	}
	if _, err := exec.LookPath(fsck); err != nil {
		if os.Getenv("CI") != "" || os.Getenv("CUBE_REQUIRE_EROFS_TESTS") == "1" {
			t.Fatalf("fsck.erofs is required in CI next to mkfs.erofs: %v", err)
		}
		t.Skipf("fsck.erofs not found, skipping content check: %v", err)
	}
	rc, err := store.Get(context.Background(), m.Inject.ObjectKey)
	if err != nil {
		t.Fatalf("get inject object: %v", err)
	}
	defer rc.Close()
	var decompressed bytes.Buffer
	if _, err := erofs.Decompress(&decompressed, rc); err != nil {
		t.Fatalf("decompress inject object: %v", err)
	}
	dir := t.TempDir()
	blobPath := filepath.Join(dir, "inject.erofs")
	if err := os.WriteFile(blobPath, decompressed.Bytes(), 0o644); err != nil {
		t.Fatalf("write inject blob: %v", err)
	}
	out := filepath.Join(dir, "root")
	cmd := exec.Command(fsck, "--extract="+out, "--no-preserve", blobPath)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fsck.erofs --extract: %v: %s", err, b)
	}
	data, err := os.ReadFile(filepath.Join(out, path))
	if err != nil {
		t.Fatalf("read %s from extracted inject layer: %v", path, err)
	}
	return data
}

// TestCubeEgressCATargetPathsUnderInjectPaths checks that every target
// cube_egress_ca.Bake reads or writes is under one of erofsInjectPaths, and
// that TargetPaths has no duplicates: a future CA target added to
// cube_egress_ca without a matching erofsInjectPaths entry would otherwise
// silently fall outside what the inject layer captures.
func TestCubeEgressCATargetPathsUnderInjectPaths(t *testing.T) {
	targets := cube_egress_ca.TargetPaths()
	if len(targets) == 0 {
		t.Fatal("cube_egress_ca.TargetPaths() returned nothing")
	}
	seen := map[string]bool{}
	for _, p := range targets {
		if seen[p] {
			t.Errorf("TargetPaths has a duplicate: %q", p)
		}
		seen[p] = true
		if !pathUnderAny(p, erofsInjectPaths) {
			t.Errorf("CA target %q is not under any erofsInjectPaths entry %v", p, erofsInjectPaths)
		}
	}
	if !seen[cube_egress_ca.AnchorFileName] {
		// AnchorFileName itself is a basename, not a path; just check that
		// every anchor-looking target ends in it.
		hasAnchor := false
		for _, p := range targets {
			if strings.HasSuffix(p, "/"+cube_egress_ca.AnchorFileName) {
				hasAnchor = true
			}
		}
		if !hasAnchor {
			t.Errorf("no target ends in the anchor file name %q: %v", cube_egress_ca.AnchorFileName, targets)
		}
	}
}

func pathUnderAny(p string, paths []string) bool {
	for _, s := range paths {
		if p == s || strings.HasPrefix(p, s+"/") {
			return true
		}
	}
	return false
}

// TestErofsBuildJobRunPayloadAssemblyFailureAbandonsAndFailsBeforeRenewal
// checks item 6 of the fixup ticket: builtPayload is assembled before the
// lease renewal, and a failure there must abandon everything the build
// stored, report FAILED, never send BUILT, and never issue a renewal lease
// call (there is nothing to renew for: the build is already being
// abandoned).
func TestErofsBuildJobRunPayloadAssemblyFailureAbandonsAndFailsBeforeRenewal(t *testing.T) {
	reporter, cr := newCapturingReporter(t, nil)
	blobs := newFakeLeaseIndex()
	store := newMemObjectStore()
	layer := singleFakeLayer(t)

	job := newTestErofsBuildJob(t, reporter, blobs, store, oneLayerTarOpen([]erofs.Layer{layer}))
	job.CAPEM = makeTestCAPEM(t)
	job.CAFP = "fp-of-ca"
	// A layer with no ssl bundle at all triggers Bake's seed path, which
	// sets caResult.BundlePath; imageConfigWithCABundle then fails because
	// Source.ConfigJSON is not a JSON object.
	job.Source.ConfigJSON = "not-json"

	err := job.run(context.Background())
	if err == nil {
		t.Fatal("run() = nil, want an error (payload assembly must fail)")
	}
	if cr.byStatus("BUILT") != nil {
		t.Fatalf("BUILT must never be reported when payload assembly fails, got %+v", cr.snapshot())
	}
	if cr.byStatus("FAILED") == nil {
		t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
	}
	if len(blobs.abandonCalls) != 1 {
		t.Fatalf("abandon calls = %d, want exactly 1", len(blobs.abandonCalls))
	}
	stored := blobs.totalAbandoned()
	roles := map[rootfsmanifest.Role]int{}
	for _, o := range stored {
		roles[o.Role]++
	}
	if roles[rootfsmanifest.RoleLayer] != 1 || roles[rootfsmanifest.RoleInject] != 1 || roles[rootfsmanifest.RoleMeta] != 1 {
		t.Fatalf("abandoned roles = %+v, want exactly 1 layer + 1 inject + 1 meta (everything erofs.Build stored)", roles)
	}
	// renewReusedLeases has nothing to renew here (nothing was reused), but
	// the important property is there is no SECOND lease call beyond the
	// build's own leasing: payload assembly failing must short-circuit
	// before any renewal attempt.
	if len(blobs.leaseCalls) > 1 {
		t.Fatalf("lease was called %d times, want at most 1 (the build's own lease; no renewal attempt after payload assembly failed)", len(blobs.leaseCalls))
	}
}

// TestErofsInjectProbesMatrix checks every combination of what a build
// actually injects: a path must be probed only when the corresponding
// injection runs, so an image that is untouched there still builds.
func TestErofsInjectProbesMatrix(t *testing.T) {
	envdPath := strings.TrimPrefix(constants.CubeEnvdInImagePath, "/")
	caTargets := cube_egress_ca.TargetPaths()

	for _, bakeCA := range []bool{false, true} {
		for _, injectEnvd := range []bool{false, true} {
			for _, resolveUser := range []bool{false, true} {
				t.Run(fmt.Sprintf("bakeCA=%t/injectEnvd=%t/resolveUser=%t", bakeCA, injectEnvd, resolveUser), func(t *testing.T) {
					got := erofsInjectProbes(bakeCA, injectEnvd, resolveUser)
					var want []string
					if bakeCA {
						want = append(want, caTargets...)
					}
					if injectEnvd {
						want = append(want, envdPath)
					}
					if resolveUser {
						want = append(want, "etc/passwd")
					}
					if !slices.Equal(got, want) {
						t.Fatalf("erofsInjectProbes(%t, %t, %t) = %v, want %v", bakeCA, injectEnvd, resolveUser, got, want)
					}
				})
			}
		}
	}
}

// TestRequestsTemplateUser checks every shape of request that must, or must
// not, be treated as resolving a template user against /etc/passwd.
func TestRequestsTemplateUser(t *testing.T) {
	tests := []struct {
		name string
		req  *types.CreateTemplateFromImageReq
		want bool
	}{
		{"nil request", nil, false},
		{"nil container overrides", &types.CreateTemplateFromImageReq{}, false},
		{"nil security context", &types.CreateTemplateFromImageReq{ContainerOverrides: &types.ContainerOverrides{}}, false},
		{"RunAsUser set", &types.CreateTemplateFromImageReq{ContainerOverrides: &types.ContainerOverrides{
			SecurityContext: &types.ContainerSecurityContext{RunAsUser: &types.Int64Value{Value: 1000}},
		}}, true},
		{"RunAsGroup set only", &types.CreateTemplateFromImageReq{ContainerOverrides: &types.ContainerOverrides{
			SecurityContext: &types.ContainerSecurityContext{RunAsGroup: &types.Int64Value{Value: 1000}},
		}}, true},
		{"RunAsUsername set", &types.CreateTemplateFromImageReq{ContainerOverrides: &types.ContainerOverrides{
			SecurityContext: &types.ContainerSecurityContext{RunAsUsername: "app"},
		}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := requestsTemplateUser(tt.req); got != tt.want {
				t.Errorf("requestsTemplateUser(%+v) = %v, want %v", tt.req, got, tt.want)
			}
		})
	}
}

// TestErofsBuildInjectSpecNixStyleBuildsWhenNothingInjectsThere checks that
// the Nix-style image (whose etc/ssl/certs symlink would otherwise fail the
// build) builds fine when nothing actually injects into etc/ssl: no CA PEM,
// no envd payload, no template user request, so erofsInjectProbes is empty
// and the symlink is never probed.
func TestErofsBuildInjectSpecNixStyleBuildsWhenNothingInjectsThere(t *testing.T) {
	job, cr := newInjectSpecTestJob(t, nixStyleLayerTar(t), nil)
	if err := job.run(context.Background()); err != nil {
		t.Fatalf("run(): %v, want success (nothing is injected, so the problematic link is never probed)", err)
	}
	if cr.byStatus("BUILT") == nil {
		t.Fatalf("no BUILT report captured; reports=%+v", cr.snapshot())
	}
}

// passwdSymlinkLayerTar has etc/passwd as a symlink to /usr/lib/passwd,
// whose target is outside every inject path: resolving the template user
// against it must fail, but the build must not care when no user is
// requested at all.
func passwdSymlinkLayerTar(t *testing.T) []byte {
	t.Helper()
	return buildInjectTestTar(t, []injectTarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/lib/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/lib/passwd", typ: tar.TypeReg, mode: 0o644, content: passwdContent},
		{name: "etc/passwd", typ: tar.TypeSymlink, mode: 0o777, link: "/usr/lib/passwd"},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
	})
}

func TestErofsBuildInjectSpecPasswdSymlinkOnlyFailsWhenTemplateUserRequested(t *testing.T) {
	layerTar := passwdSymlinkLayerTar(t)

	t.Run("no template user requested: builds", func(t *testing.T) {
		job, cr := newInjectSpecTestJob(t, layerTar, nil)
		if err := job.run(context.Background()); err != nil {
			t.Fatalf("run(): %v, want success (no template user is requested, so etc/passwd is never probed)", err)
		}
		if cr.byStatus("BUILT") == nil {
			t.Fatalf("no BUILT report captured; reports=%+v", cr.snapshot())
		}
	})

	t.Run("template user requested: fails", func(t *testing.T) {
		job, cr := newInjectSpecTestJob(t, layerTar, nil)
		job.Request = &types.CreateTemplateFromImageReq{ContainerOverrides: &types.ContainerOverrides{
			SecurityContext: &types.ContainerSecurityContext{RunAsUser: &types.Int64Value{Value: 1000}},
		}}
		err := job.run(context.Background())
		if !errors.Is(err, erofs.ErrInjectLinkOutside) {
			t.Fatalf("run() error = %v, want ErrInjectLinkOutside", err)
		}
		if cr.byStatus("BUILT") != nil {
			t.Fatalf("BUILT must never be reported, got %+v", cr.snapshot())
		}
		if cr.byStatus("FAILED") == nil {
			t.Fatalf("no FAILED report captured; reports=%+v", cr.snapshot())
		}
	})
}
