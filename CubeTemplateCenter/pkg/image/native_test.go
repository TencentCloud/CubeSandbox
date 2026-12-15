// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"golang.org/x/oauth2"
)

func TestNativeRootfsExportEnabledParsesEnv(t *testing.T) {
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "")
	if !nativeRootfsExportEnabled() {
		t.Fatal("expected native rootfs export to be enabled by default")
	}

	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "false")
	if nativeRootfsExportEnabled() {
		t.Fatal("expected native rootfs export to be disabled")
	}

	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "not-a-bool")
	if !nativeRootfsExportEnabled() {
		t.Fatal("expected invalid native export env value to fallback to enabled")
	}
}

func TestRegistryAuthenticatorUsesADCForArtifactRegistryWhenKeychainAnonymous(t *testing.T) {
	setAuthSeams(t, fakeKeychain{auth: authn.Anonymous}, func(context.Context, ...string) (oauth2.TokenSource, error) {
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "wi-access-token"}), nil
	})

	ref, err := name.ParseReference("us-west1-docker.pkg.dev/project/repository/image:tag")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := registryAuthenticator(context.Background(), ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Username != "oauth2accesstoken" || cfg.Password != "wi-access-token" {
		t.Fatalf("unexpected ADC auth: %#v", cfg)
	}
}

func TestRegistryAuthenticatorPrefersKeychainCredsOverADC(t *testing.T) {
	setAuthSeams(t, fakeKeychain{auth: authn.FromConfig(authn.AuthConfig{Username: "kc-user", Password: "kc-pass"})}, func(context.Context, ...string) (oauth2.TokenSource, error) {
		t.Fatal("ADC must not be consulted when the keychain has credentials")
		return nil, nil
	})

	ref, err := name.ParseReference("us-west1-docker.pkg.dev/project/repository/image:tag")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := registryAuthenticator(context.Background(), ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Username != "kc-user" || cfg.Password != "kc-pass" {
		t.Fatalf("unexpected keychain auth: %#v", cfg)
	}
}

func TestRegistryAuthenticatorPrefersExplicitCredentials(t *testing.T) {
	// Explicit credentials must win even when keychain and ADC would both supply creds.
	setAuthSeams(t, fakeKeychain{auth: authn.FromConfig(authn.AuthConfig{Username: "kc-user", Password: "kc-pass"})}, func(context.Context, ...string) (oauth2.TokenSource, error) {
		t.Fatal("ADC must not be consulted when explicit credentials are supplied")
		return nil, nil
	})

	ref, err := name.ParseReference("us-west1-docker.pkg.dev/project/repository/image:tag")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := registryAuthenticator(context.Background(), ref, &RegistryAuthConfig{Username: "user", Password: "password"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Username != "user" || cfg.Password != "password" {
		t.Fatalf("unexpected explicit auth: %#v", cfg)
	}
}

func TestRegistryAuthenticatorSkipsADCForNonGoogleRegistry(t *testing.T) {
	setAuthSeams(t, fakeKeychain{auth: authn.Anonymous}, func(context.Context, ...string) (oauth2.TokenSource, error) {
		t.Fatal("ADC must not be consulted for non-Artifact-Registry refs")
		return nil, nil
	})

	for _, refStr := range []string{
		"gcr.io/project/repo:tag",
		"asia.gcr.io/project/repo:tag",
		"registry.example.com/ns/repo:tag",
		"docker.io/library/alpine:latest",
	} {
		ref, err := name.ParseReference(refStr)
		if err != nil {
			t.Fatalf("parse %q: %v", refStr, err)
		}
		auth, err := registryAuthenticator(context.Background(), ref, nil)
		if err != nil {
			t.Fatalf("ref %q: %v", refStr, err)
		}
		if auth != authn.Anonymous {
			t.Fatalf("ref %q: expected anonymous, got %#v", refStr, auth)
		}
	}
}

func TestRegistryAuthenticatorFallsBackToAnonymousWhenADCUnavailable(t *testing.T) {
	setAuthSeams(t, fakeKeychain{auth: authn.Anonymous}, func(context.Context, ...string) (oauth2.TokenSource, error) {
		return nil, errors.New("no google creds found")
	})

	ref, err := name.ParseReference("us-west1-docker.pkg.dev/project/repository/image:tag")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := registryAuthenticator(context.Background(), ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	if auth != authn.Anonymous {
		t.Fatalf("expected anonymous fallback, got %#v", auth)
	}
}

func TestRegistryAuthenticatorPropagatesKeychainError(t *testing.T) {
	// ADC is never reached because the keychain error propagates first.
	setAuthSeams(t, fakeKeychain{err: errors.New("keychain boom")}, nil)

	ref, err := name.ParseReference("us-west1-docker.pkg.dev/project/repository/image:tag")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registryAuthenticator(context.Background(), ref, nil); err == nil {
		t.Fatal("expected keychain error to propagate")
	}
}

func TestTokenSourceAuthenticatorRefreshesPerRequest(t *testing.T) {
	src := &countingTokenSource{}
	a := &tokenSourceAuthenticator{source: src}

	first, err := a.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if first.Password != "token-1" || second.Password != "token-2" {
		t.Fatalf("expected per-call token refresh, got %q then %q", first.Password, second.Password)
	}
}

func TestIsGoogleArtifactRegistry(t *testing.T) {
	cases := []struct {
		registry string
		want     bool
	}{
		{"us-west1-docker.pkg.dev", true},
		{"us-east1.pkg.dev", true},
		{"US-WEST1-DOCKER.PKG.DEV", true}, // case-insensitive
		{"gcr.io", false},
		{"asia.gcr.io", false},
		{"pkg.dev", false},
		{"docker.io", false},
		{"registry.example.com", false},
	}
	for _, c := range cases {
		if got := isGoogleArtifactRegistry(c.registry); got != c.want {
			t.Errorf("isGoogleArtifactRegistry(%q)=%v, want %v", c.registry, got, c.want)
		}
	}
}

// setAuthSeams swaps the auth resolution seams for the duration of a test and
// restores them via t.Cleanup. Pass nil for ts when ADC must never be consulted.
func setAuthSeams(t *testing.T, kc authn.Keychain, ts func(context.Context, ...string) (oauth2.TokenSource, error)) {
	t.Helper()
	oldKC := defaultKeychain
	oldTS := googleDefaultTokenSource
	defaultKeychain = kc
	googleDefaultTokenSource = ts
	t.Cleanup(func() {
		defaultKeychain = oldKC
		googleDefaultTokenSource = oldTS
	})
}

// fakeKeychain lets tests control what the default keychain resolves to.
type fakeKeychain struct {
	auth authn.Authenticator
	err  error
}

func (k fakeKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return k.auth, k.err
}

// countingTokenSource returns a fresh access token on every call.
type countingTokenSource struct {
	calls int
}

func (s *countingTokenSource) Token() (*oauth2.Token, error) {
	s.calls++
	return &oauth2.Token{AccessToken: fmt.Sprintf("token-%d", s.calls)}, nil
}

func TestNativeExportConcurrencyParsesEnv(t *testing.T) {
	t.Setenv(nativeExportJobsEnv, "")
	if got := nativeExportConcurrency(); got != defaultNativeExportConcurrency {
		t.Fatalf("default concurrency=%d, want %d", got, defaultNativeExportConcurrency)
	}

	t.Setenv(nativeExportJobsEnv, "12")
	if got := nativeExportConcurrency(); got != 12 {
		t.Fatalf("configured concurrency=%d, want 12", got)
	}

	t.Setenv(nativeExportJobsEnv, "0")
	if got := nativeExportConcurrency(); got != defaultNativeExportConcurrency {
		t.Fatalf("invalid concurrency=%d, want %d", got, defaultNativeExportConcurrency)
	}

	t.Setenv(nativeExportJobsEnv, "128")
	if got := nativeExportConcurrency(); got != maxNativeExportConcurrency {
		t.Fatalf("capped concurrency=%d, want %d", got, maxNativeExportConcurrency)
	}
}

func TestPrepareNativeSourceExtractsDigestAndConfig(t *testing.T) {
	s := httptest.NewServer(registry.New())
	defer s.Close()

	// Create a dummy image
	img, err := mutate.Config(empty.Image, v1.Config{
		Cmd: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatalf("mutate.Config: %v", err)
	}

	// Create a dummy layer
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(withCurrentOwnership(&tar.Header{Name: "test.txt", Size: 4, Mode: 0644}))
	tw.Write([]byte("test"))
	tw.Close()
	layer, _ := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b.Bytes())), nil
	})
	img, _ = mutate.AppendLayers(img, layer)

	ref, _ := name.ParseReference(s.URL[7:] + "/test-native:latest")
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	spec := SourceSpec{
		ImageRef:         "docker://" + ref.Name(),
		RegistryUsername: "",
		RegistryPassword: "",
	}

	source, err := prepareNativeSource(context.Background(), spec)
	if err != nil {
		t.Fatalf("prepareNativeSource failed: %v", err)
	}

	if source.ExportMode != ExportModeNative {
		t.Errorf("expected ExportMode=ExportModeNative, got %q", source.ExportMode)
	}
	if len(source.Config.Cmd) == 0 || source.Config.Cmd[0] != "/bin/sh" {
		t.Errorf("expected Config.Cmd=[/bin/sh], got %v", source.Config.Cmd)
	}

	digest, _ := img.Digest()
	expectedDigest := s.URL[7:] + "/test-native@" + digest.String()
	if source.Digest != expectedDigest {
		t.Errorf("expected Digest=%q, got %q", expectedDigest, source.Digest)
	}

	// We appended 1 layer, let's just make sure CompressedSizeBytes > 0
	if source.CompressedSizeBytes <= 0 {
		t.Errorf("expected CompressedSizeBytes > 0, got %d", source.CompressedSizeBytes)
	}
	if source.RegistryAuth != nil {
		t.Errorf("expected RegistryAuth to be nil without explicit credentials, got %#v", source.RegistryAuth)
	}
}

func TestPrepareNativeSourceAcceptsHTTPRegistryPrefix(t *testing.T) {
	s := httptest.NewServer(registry.New())
	defer s.Close()

	img, err := mutate.Config(empty.Image, v1.Config{Cmd: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("mutate.Config: %v", err)
	}
	ref, err := name.ParseReference(strings.TrimPrefix(s.URL, "http://")+"/test-http:latest", name.Insecure)
	if err != nil {
		t.Fatalf("ParseReference: %v", err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	source, err := prepareNativeSource(context.Background(), SourceSpec{
		ImageRef: "http://" + ref.Name(),
	})
	if err != nil {
		t.Fatalf("prepareNativeSource failed: %v", err)
	}
	if source.ExportMode != ExportModeNative {
		t.Errorf("expected ExportMode=ExportModeNative, got %q", source.ExportMode)
	}
	if source.nativeImage == nil {
		t.Fatal("expected prepared native image to be cached")
	}
}

func TestPrepareSourceUsesNativeWhenEnabled(t *testing.T) {
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")

	img, err := mutate.Config(empty.Image, v1.Config{
		Cmd: []string{"native"},
	})
	if err != nil {
		t.Fatalf("mutate.Config: %v", err)
	}

	tests := []struct {
		name string
		fn   func(context.Context, SourceSpec) (*PreparedSource, error)
	}{
		{name: "PrepareSource", fn: PrepareSource},
		{name: "PrepareLocalSource", fn: PrepareLocalSource},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.ApplyFuncReturn(remote.Image, img, nil)
			defer patches.Reset()
			source, err := tt.fn(context.Background(), SourceSpec{
				ImageRef:         "example.com/native:latest",
				RegistryUsername: "user",
				RegistryPassword: "pass",
			})
			if err != nil {
				t.Fatalf("%s failed: %v", tt.name, err)
			}
			if source.ExportMode != ExportModeNative {
				t.Fatalf("ExportMode=%q, want %q", source.ExportMode, ExportModeNative)
			}
			if source.RegistryAuth == nil || source.RegistryAuth.Username != "user" || source.RegistryAuth.Password != "pass" {
				t.Fatalf("unexpected RegistryAuth: %#v", source.RegistryAuth)
			}
			if len(source.Config.Cmd) != 1 || source.Config.Cmd[0] != "native" {
				t.Fatalf("Config.Cmd=%v, want [native]", source.Config.Cmd)
			}
			if source.nativeImage == nil {
				t.Fatal("expected prepared native image to be cached")
			}
		})
	}
}

func TestImageDigestFromReferenceMatchesDockerlessCanonicalName(t *testing.T) {
	tests := []struct {
		name     string
		imageRef string
		want     string
	}{
		{
			name:     "docker hub short name",
			imageRef: "nginx:latest",
			want:     "docker.io/library/nginx@sha256:abcd",
		},
		{
			name:     "docker hub explicit alias",
			imageRef: "docker.io/library/nginx:latest",
			want:     "docker.io/library/nginx@sha256:abcd",
		},
		{
			name:     "non docker hub registry",
			imageRef: "example.com/ns/app:stable",
			want:     "example.com/ns/app@sha256:abcd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := name.ParseReference(tt.imageRef)
			if err != nil {
				t.Fatalf("ParseReference(%q): %v", tt.imageRef, err)
			}
			if got := imageDigestFromReference(ref, "sha256:abcd"); got != tt.want {
				t.Fatalf("imageDigestFromReference(%q)=%q, want %q", tt.imageRef, got, tt.want)
			}
		})
	}
}

func TestStreamRegistryWhiteoutResolution(t *testing.T) {
	// Base layer: creates /dir/file1 and /dir/file2
	var b1 bytes.Buffer
	tw1 := tar.NewWriter(&b1)
	tw1.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/", Mode: 0755, Typeflag: tar.TypeDir}))
	tw1.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/file1", Size: 4, Mode: 0644}))
	tw1.Write([]byte("data"))
	tw1.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/file2", Size: 4, Mode: 0644}))
	tw1.Write([]byte("data"))
	tw1.Close()
	l1, _ := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b1.Bytes())), nil
	})

	// Second layer: deletes /dir/file1 via whiteout, and makes an opaque dir marker /dir/.wh..wh..opq
	var b2 bytes.Buffer
	tw2 := tar.NewWriter(&b2)
	tw2.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/.wh.file1", Size: 0, Mode: 0644}))
	tw2.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/.wh..wh..opq", Size: 0, Mode: 0644}))
	tw2.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/file3", Size: 4, Mode: 0644})) // New file
	tw2.Write([]byte("data"))
	tw2.Close()
	l2, _ := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b2.Bytes())), nil
	})

	img, _ := mutate.AppendLayers(empty.Image, l1, l2)

	destDir := t.TempDir()
	source := &PreparedSource{
		LocalRef:    "docker.io/library/test-whiteout:latest",
		nativeImage: img,
	}

	err := StreamRegistryToDir(context.Background(), source, destDir)
	if err != nil {
		t.Fatalf("StreamRegistryToDir failed: %v", err)
	}

	// Verify the result
	// file1 should be deleted by whiteout
	if _, err := os.Stat(filepath.Join(destDir, "dir", "file1")); !os.IsNotExist(err) {
		t.Errorf("expected dir/file1 to be deleted by whiteout, but it exists")
	}
	// file2 should be deleted by the opaque directory marker
	if _, err := os.Stat(filepath.Join(destDir, "dir", "file2")); !os.IsNotExist(err) {
		t.Errorf("expected dir/file2 to be deleted by opaque dir marker, but it exists")
	}
	// file3 should exist
	if _, err := os.Stat(filepath.Join(destDir, "dir", "file3")); err != nil {
		t.Errorf("expected dir/file3 to exist, but got: %v", err)
	}
}

func TestStreamRegistryUsesPreparedNativeImage(t *testing.T) {
	var b1 bytes.Buffer
	tw1 := tar.NewWriter(&b1)
	tw1.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/", Mode: 0755, Typeflag: tar.TypeDir}))
	tw1.WriteHeader(withCurrentOwnership(&tar.Header{Name: "dir/file1", Size: 4, Mode: 0644}))
	tw1.Write([]byte("data"))
	tw1.Close()
	l1, _ := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b1.Bytes())), nil
	})

	img, _ := mutate.AppendLayers(empty.Image, l1)

	patches := gomonkey.ApplyFunc(remote.Image, func(name.Reference, ...remote.Option) (v1.Image, error) {
		t.Fatal("remote.Image should not be called when nativeImage is already cached")
		return nil, nil
	})
	t.Cleanup(func() {
		patches.Reset()
	})

	source := &PreparedSource{
		LocalRef:    "docker.io/library/test-native:latest",
		nativeImage: img,
	}

	destDir := t.TempDir()
	if err := StreamRegistryToDir(context.Background(), source, destDir); err != nil {
		t.Fatalf("StreamRegistryToDir failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(destDir, "dir", "file1")); err != nil {
		t.Fatalf("expected dir/file1 to exist, but got: %v", err)
	}
}

func TestStreamRegistryCancelWhileSchedulingReturnsContextError(t *testing.T) {
	t.Setenv(nativeExportJobsEnv, "1")

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		canceled := make(chan struct{})
		release := make(chan struct{})
		firstLayer := testCompressedLayer{
			rc: &cancelOnReadCloser{
				cancel:   cancel,
				canceled: canceled,
				release:  release,
			},
		}
		secondLayer := testCompressedLayer{
			rc: io.NopCloser(bytes.NewReader(nil)),
		}

		destDir := t.TempDir()
		done := make(chan error, 1)
		go func() {
			done <- StreamRegistryToDir(ctx, &PreparedSource{
				LocalRef: "docker.io/library/test-native:latest",
				nativeImage: testImage{
					Image:  empty.Image,
					layers: []v1.Layer{firstLayer, secondLayer},
				},
			}, destDir)
		}()

		<-canceled
		close(release)

		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamRegistryToDir error=%v, want context.Canceled", err)
		}
	})
}

type testImage struct {
	v1.Image
	layers []v1.Layer
}

func (i testImage) Layers() ([]v1.Layer, error) {
	return i.layers, nil
}

type testCompressedLayer struct {
	v1.Layer
	rc io.ReadCloser
}

func (l testCompressedLayer) Compressed() (io.ReadCloser, error) {
	return l.rc, nil
}

// Digest must exist because StreamRegistryToDir builds its layer-cache key
// from layer.Digest(); the embedded nil v1.Layer would panic there.
func (l testCompressedLayer) Digest() (v1.Hash, error) {
	return v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("a", 64)}, nil
}

type cancelOnReadCloser struct {
	cancel   context.CancelFunc
	canceled chan struct{}
	release  chan struct{}
}

func (r *cancelOnReadCloser) Read([]byte) (int, error) {
	if r.cancel != nil {
		r.cancel()
		close(r.canceled)
		r.cancel = nil
	}
	<-r.release
	return 0, io.EOF
}

func (r *cancelOnReadCloser) Close() error {
	return nil
}

func TestStreamRegistryConcurrencyAndPipelining(t *testing.T) {
	makeTar := func(filename string) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(withCurrentOwnership(&tar.Header{Name: filename, Size: 4, Mode: 0644}))
		_, _ = tw.Write([]byte("data"))
		_ = tw.Close()
		return buf.Bytes()
	}

	// Verify that the semaphore correctly limits concurrent downloads.
	t.Run("ConcurrencyLimit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t.Setenv(nativeExportJobsEnv, "2")

			gates := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
			started := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
			layers := []v1.Layer{
				gatedCompressedLayer{data: makeTar("a.txt"), gate: gates[0], started: started[0]},
				gatedCompressedLayer{data: makeTar("b.txt"), gate: gates[1], started: started[1]},
				gatedCompressedLayer{data: makeTar("c.txt"), gate: gates[2], started: started[2]},
			}

			destDir := t.TempDir()
			var streamErr error
			go func() {
				streamErr = StreamRegistryToDir(context.Background(), &PreparedSource{
					LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: layers},
				}, destDir)
			}()
			synctest.Wait()

			// With jobs=2, exactly 2 goroutines should have acquired the semaphore.
			count := 0
			for _, ch := range started {
				select {
				case <-ch:
					count++
				default:
				}
			}
			if count != 2 {
				t.Fatalf("concurrent downloads = %d, want 2", count)
			}

			for i := range gates {
				close(gates[i])
			}
			synctest.Wait()

			if streamErr != nil {
				t.Fatalf("StreamRegistryToDir: %v", streamErr)
			}
		})
	})

	// Verify that layers are extracted in order even when downloads complete out of order.
	t.Run("OrderPreservingExtraction", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Set jobs >= numLayers so all goroutines acquire the semaphore immediately,
			// eliminating scheduling non-determinism and letting us focus on extraction ordering.
			t.Setenv(nativeExportJobsEnv, "3")

			gates := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
			layers := []v1.Layer{
				gatedCompressedLayer{data: makeTar("layer0.txt"), gate: gates[0]},
				gatedCompressedLayer{data: makeTar("layer1.txt"), gate: gates[1]},
				gatedCompressedLayer{data: makeTar("layer2.txt"), gate: gates[2]},
			}

			destDir := t.TempDir()
			var streamErr error
			go func() {
				streamErr = StreamRegistryToDir(context.Background(), &PreparedSource{
					LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: layers},
				}, destDir)
			}()
			synctest.Wait()

			// Release layer 2 first (out of order).
			// Phase 2 is blocked waiting for layer 0, so nothing should be extracted.
			close(gates[2])
			synctest.Wait()
			assertNotExists(t, filepath.Join(destDir, "layer2.txt"))

			// Release layer 0.
			// Phase 2 extracts layer 0, then blocks waiting for layer 1.
			close(gates[0])
			synctest.Wait()
			assertExists(t, filepath.Join(destDir, "layer0.txt"))
			assertNotExists(t, filepath.Join(destDir, "layer1.txt"))
			assertNotExists(t, filepath.Join(destDir, "layer2.txt"))

			// Release layer 1.
			// Phase 2 extracts layer 1, then immediately extracts layer 2 (already downloaded).
			close(gates[1])
			synctest.Wait()
			assertExists(t, filepath.Join(destDir, "layer1.txt"))
			assertExists(t, filepath.Join(destDir, "layer2.txt"))

			if streamErr != nil {
				t.Fatalf("StreamRegistryToDir: %v", streamErr)
			}
		})
	})
}

func withCurrentOwnership(header *tar.Header) *tar.Header {
	// archive.Apply preserves layer ownership. Unit fixtures that do not test
	// ownership must therefore use IDs the unprivileged builder can apply.
	header.Uid = os.Getuid()
	header.Gid = os.Getgid()
	return header
}

// --- Test helpers for gated layers ---

// gatedCompressedLayer is a v1.Layer whose Compressed() returns a reader that
// blocks on a gate channel, giving the test precise control over download completion order.
type gatedCompressedLayer struct {
	v1.Layer
	data    []byte
	gate    chan struct{} // close to unblock the download
	started chan struct{} // optional; closed on first Read to signal sem acquisition
}

func (l gatedCompressedLayer) Compressed() (io.ReadCloser, error) {
	return &gatedReader{data: l.data, gate: l.gate, started: l.started}, nil
}

// Digest must exist because StreamRegistryToDir builds its layer-cache key
// from layer.Digest(); the embedded nil v1.Layer would panic there.
func (l gatedCompressedLayer) Digest() (v1.Hash, error) {
	return v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("b", 64)}, nil
}

type gatedReader struct {
	data       []byte
	gate       chan struct{}
	started    chan struct{}
	gateOpened bool
	reader     *bytes.Reader
}

func (r *gatedReader) Read(p []byte) (int, error) {
	if !r.gateOpened {
		if r.started != nil {
			close(r.started)
		}
		<-r.gate
		r.gateOpened = true
		r.reader = bytes.NewReader(r.data)
	}
	return r.reader.Read(p)
}

func (r *gatedReader) Close() error { return nil }

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", filepath.Base(path), err)
	}
}

func assertNotExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to NOT exist", filepath.Base(path))
	}
}

// --- Retry / circuit-breaker tests ---

// scriptedLayer is a v1.Layer that returns a pre-scripted Compressed() result
// on each call, so a test can make the first attempt fail and a later one
// succeed. Calls counts invocations.
type scriptedLayer struct {
	v1.Layer
	scripts []func() (io.ReadCloser, error)
	calls   atomic.Int32
}

func (l *scriptedLayer) Compressed() (io.ReadCloser, error) {
	n := int(l.calls.Add(1)) - 1
	if n >= len(l.scripts) {
		n = len(l.scripts) - 1
	}
	return l.scripts[n]()
}

func (l *scriptedLayer) Digest() (v1.Hash, error) {
	return v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("c", 64)}, nil
}

// eofAfterReader returns its bytes followed by io.ErrUnexpectedEOF: a partial
// (transiently failed) download.
type eofAfterReader struct {
	data []byte
	sent bool
}

func (r *eofAfterReader) Read(p []byte) (int, error) {
	if r.sent {
		return 0, io.ErrUnexpectedEOF
	}
	r.sent = true
	n := copy(p, r.data)
	return n, io.ErrUnexpectedEOF
}

func (r *eofAfterReader) Close() error { return nil }

// alwaysEOFReader always fails with io.ErrUnexpectedEOF.
type alwaysEOFReader struct{}

func (alwaysEOFReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (alwaysEOFReader) Close() error             { return nil }

func makeLayerTar(t *testing.T, filename string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(withCurrentOwnership(&tar.Header{Name: filename, Size: 4, Mode: 0644})); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	_, _ = tw.Write([]byte("data"))
	_ = tw.Close()
	return buf.Bytes()
}

func TestStreamRegistryRetrySucceedsAfterTransientEof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv(nativeExportJobsEnv, "1")
		full := makeLayerTar(t, "retried.txt")
		layer := &scriptedLayer{scripts: []func() (io.ReadCloser, error){
			func() (io.ReadCloser, error) {
				return &eofAfterReader{data: full[:len(full)/2]}, nil
			},
			func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(full)), nil
			},
		}}

		destDir := t.TempDir()
		err := StreamRegistryToDir(context.Background(), &PreparedSource{
			LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: []v1.Layer{layer}},
		}, destDir)
		if err != nil {
			t.Fatalf("StreamRegistryToDir: %v", err)
		}
		if got := layer.calls.Load(); got != 2 {
			t.Fatalf("Compressed calls = %d, want 2 (one retry)", got)
		}
		if _, err := os.Stat(filepath.Join(destDir, "retried.txt")); err != nil {
			t.Fatalf("expected retried.txt to be extracted: %v", err)
		}
	})
}

func TestStreamRegistryRetryExhaustionReturnsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv(nativeExportJobsEnv, "1")
		layer := &scriptedLayer{scripts: []func() (io.ReadCloser, error){
			func() (io.ReadCloser, error) { return alwaysEOFReader{}, nil },
		}}

		destDir := t.TempDir()
		err := StreamRegistryToDir(context.Background(), &PreparedSource{
			LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: []v1.Layer{layer}},
		}, destDir)
		if err == nil {
			t.Fatal("expected error after retry exhaustion")
		}
		// Initial attempt + layerDownloadMaxRetries retries.
		if got, want := int(layer.calls.Load()), layerDownloadMaxRetries+1; got != want {
			t.Fatalf("Compressed calls = %d, want %d", got, want)
		}
		if !strings.Contains(err.Error(), "after") || !strings.Contains(err.Error(), "attempts") {
			t.Fatalf("error = %v, want retry-exhaustion message", err)
		}
	})
}

func TestStreamRegistryPermanentErrorNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv(nativeExportJobsEnv, "1")
		layer := &scriptedLayer{scripts: []func() (io.ReadCloser, error){
			func() (io.ReadCloser, error) { return nil, errors.New("unauthorized: access denied") },
		}}

		destDir := t.TempDir()
		err := StreamRegistryToDir(context.Background(), &PreparedSource{
			LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: []v1.Layer{layer}},
		}, destDir)
		if err == nil {
			t.Fatal("expected permanent error")
		}
		if !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("error = %v, want wrapped unauthorized", err)
		}
		if got := layer.calls.Load(); got != 1 {
			t.Fatalf("Compressed calls = %d, want 1 (no retry on permanent error)", got)
		}
		if errors.Is(err, ErrCircuitTripped) {
			t.Fatalf("permanent error must not be reported as circuit trip: %v", err)
		}
	})
}

func TestStreamRegistryCircuitBreakerTrips(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// jobs=4 -> threshold = max(4/2,2) = 2. Two always-failing layers are
		// enough to trip the breaker while the other two are still in flight.
		t.Setenv(nativeExportJobsEnv, "4")
		newFailing := func() *scriptedLayer {
			return &scriptedLayer{scripts: []func() (io.ReadCloser, error){
				func() (io.ReadCloser, error) { return alwaysEOFReader{}, nil },
			}}
		}
		layers := []v1.Layer{newFailing(), newFailing()}

		destDir := t.TempDir()
		err := StreamRegistryToDir(context.Background(), &PreparedSource{
			LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: layers},
		}, destDir)
		if err == nil {
			t.Fatal("expected circuit breaker error")
		}
		if !errors.Is(err, ErrCircuitTripped) {
			t.Fatalf("error = %v, want errors.Is(ErrCircuitTripped)", err)
		}
		// Root cause must be preserved via Unwrap.
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("error = %v, want wrapped io.ErrUnexpectedEOF root cause", err)
		}
		if !strings.Contains(err.Error(), "circuit breaker tripped") {
			t.Fatalf("error = %v, want circuit breaker message", err)
		}
	})
}

func TestStreamRegistryCacheHitMaterializesFile(t *testing.T) {
	// Regression: a cache hit must still produce a prefetch file for the apply
	// stage. A hit that left path empty broke every cached build.
	t.Setenv(nativeExportJobsEnv, "1")
	content := makeLayerTar(t, "cached.txt")
	digest := testDigest(content)

	// Install a test cache as the process-wide singleton.
	oldCache := sharedLayerCache
	t.Cleanup(func() {
		sharedLayerCache = oldCache
		sharedLayerCacheOnce = sync.Once{}
	})
	sharedLayerCache = newTestCache(t, 1<<20)
	sharedLayerCacheOnce = sync.Once{}
	sharedLayerCacheOnce.Do(func() {}) // mark initialized so getLayerCache returns it
	if _, err := sharedLayerCache.Put(context.Background(), digest, bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	hash, err := v1.NewHash(digest)
	if err != nil {
		t.Fatalf("NewHash: %v", err)
	}
	layer := &cachedHitLayer{hash: hash}

	destDir := t.TempDir()
	if err := StreamRegistryToDir(context.Background(), &PreparedSource{
		LocalRef: "test:latest", nativeImage: testImage{Image: empty.Image, layers: []v1.Layer{layer}},
	}, destDir); err != nil {
		t.Fatalf("StreamRegistryToDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "cached.txt")); err != nil {
		t.Fatalf("expected cached.txt to be extracted from cache: %v", err)
	}
}

// cachedHitLayer's Digest returns a fixed hash and Compressed panics: a cache
// hit must never touch the network.
type cachedHitLayer struct {
	v1.Layer
	hash v1.Hash
}

func (l *cachedHitLayer) Digest() (v1.Hash, error) { return l.hash, nil }

func (l *cachedHitLayer) Compressed() (io.ReadCloser, error) {
	return nil, errors.New("Compressed must not be called on a cache hit")
}

func TestNativeExportTimeout(t *testing.T) {
	// Unknown size -> floor.
	if got := nativeExportTimeout(0); got != nativeExportWallClockTimeout {
		t.Fatalf("timeout(0) = %v, want floor %v", got, nativeExportWallClockTimeout)
	}
	// Small image -> floor.
	if got := nativeExportTimeout(1 << 20); got != nativeExportWallClockTimeout {
		t.Fatalf("timeout(1MiB) = %v, want floor %v", got, nativeExportWallClockTimeout)
	}
	// Large image -> size-derived budget above the floor.
	// 60 GiB at 1 MiB/s = 60 * 1024 s.
	const size = int64(60) << 30
	want := time.Duration(size/nativeExportFloorThroughputBytesPerSec) * time.Second
	if got := nativeExportTimeout(size); got != want {
		t.Fatalf("timeout(60GiB) = %v, want %v", got, want)
	}
	if nativeExportTimeout(size) <= nativeExportWallClockTimeout {
		t.Fatalf("large image budget should exceed the floor")
	}
}

func TestIsRetryableLayerErrorRegistryStatus(t *testing.T) {
	// 429 and 5xx are transient (transport.Error.Temporary reports them).
	for _, code := range []int{429, 500, 502, 503, 504} {
		err := &transport.Error{StatusCode: code}
		if !isRetryableLayerError(err) {
			t.Fatalf("status %d should be retryable", code)
		}
	}
	// 401/403/404 are permanent.
	for _, code := range []int{401, 403, 404} {
		err := &transport.Error{StatusCode: code}
		if isRetryableLayerError(err) {
			t.Fatalf("status %d should NOT be retryable", code)
		}
	}
}
