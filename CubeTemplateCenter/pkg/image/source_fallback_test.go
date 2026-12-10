// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

const localOnlyRef = "localtest/app:v1"

func localEngineImage() *dockerInspectImage {
	return &dockerInspectImage{
		ID:     "sha256:localimage",
		Config: DockerImageConfig{Cmd: []string{"app"}, WorkingDir: "/srv"},
	}
}

func nativeUnauthorizedErr() *transport.Error {
	return &transport.Error{
		StatusCode: http.StatusUnauthorized,
		Errors: []transport.Diagnostic{
			{Code: transport.UnauthorizedErrorCode, Message: "authentication required"},
		},
	}
}

func nativeDeniedErr() *transport.Error {
	return &transport.Error{
		StatusCode: http.StatusForbidden,
		Errors: []transport.Diagnostic{
			{Code: transport.DeniedErrorCode, Message: "requested access to the resource is denied"},
		},
	}
}

func nativeNotFoundErr(code transport.ErrorCode) *transport.Error {
	return &transport.Error{
		StatusCode: http.StatusNotFound,
		Errors: []transport.Diagnostic{
			{Code: code, Message: "not found"},
		},
	}
}

func enableLocalImageFallback(t *testing.T) {
	t.Helper()
	t.Setenv(localImageFallbackEnv, "true")
}

// engineWithLocalImage serves inspect for localOnlyRef and fails the test on
// any pull: the fallback must only use an image that is already local.
func engineWithLocalImage(t *testing.T, present bool) *fakeEngineClient {
	t.Helper()
	return &fakeEngineClient{
		inspect: func(_ context.Context, ref string) (*dockerInspectImage, error) {
			if present && ref == localOnlyRef {
				return localEngineImage(), nil
			}
			return nil, errEngineImageNotFound
		},
		pull: func(context.Context, string, string) (io.ReadCloser, error) {
			t.Fatal("local docker fallback must not pull")
			return nil, nil
		},
	}
}

func engineMustNotBeConsulted(t *testing.T, reason string) *fakeEngineClient {
	t.Helper()
	return &fakeEngineClient{
		inspect: func(context.Context, string) (*dockerInspectImage, error) {
			t.Fatalf("docker must not be consulted (%s)", reason)
			return nil, nil
		},
		pull: func(context.Context, string, string) (io.ReadCloser, error) {
			t.Fatalf("docker must not pull (%s)", reason)
			return nil, nil
		},
	}
}

// withDockerExportTools reports the tools the docker export path runs.
func withDockerExportTools(t *testing.T) {
	t.Helper()
	withExecutableLookPath(t, func(file string) (string, error) {
		if file == "docker" || file == "tar" {
			return "/usr/bin/" + file, nil
		}
		return "", errors.New("not found")
	})
}

func withDockerlessAndDockerExportTools(t *testing.T) {
	t.Helper()
	withExecutableLookPath(t, func(file string) (string, error) {
		if file == "skopeo" || file == "umoci" || file == "docker" || file == "tar" {
			return "/usr/bin/" + file, nil
		}
		return "", errors.New("not found")
	})
}

// configErrImage resolves from the registry but fails to fetch its config.
type configErrImage struct{ v1.Image }

func (configErrImage) ConfigFile() (*v1.ConfigFile, error) {
	return nil, errors.New("config blob fetch failed")
}

func assertLocalDockerSource(t *testing.T, got *PreparedSource, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("expected local docker fallback, got error: %v", err)
	}
	if got.ExportMode != ExportModeDocker {
		t.Fatalf("ExportMode=%q, want docker", got.ExportMode)
	}
	if got.LocalRef != localOnlyRef || got.Digest != "sha256:localimage" || got.Config.WorkingDir != "/srv" {
		t.Fatalf("unexpected local source: %#v", got)
	}
}

func TestLocalImageFallbackDisabledByDefault(t *testing.T) {
	for _, raw := range []string{"", "false", "0", "not-a-bool"} {
		t.Run("env="+raw, func(t *testing.T) {
			t.Setenv(localImageFallbackEnv, raw)
			t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
			patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeUnauthorizedErr())
			defer patches.Reset()
			withEngineClient(t, engineMustNotBeConsulted(t, "fallback disabled"), nil)
			withDockerExportTools(t)

			for name, fn := range map[string]func(context.Context, SourceSpec) (*PreparedSource, error){
				"PrepareSource":      PrepareSource,
				"PrepareLocalSource": PrepareLocalSource,
			} {
				t.Run(name, func(t *testing.T) {
					_, err := fn(context.Background(), SourceSpec{ImageRef: localOnlyRef})
					if err == nil || !strings.Contains(err.Error(), "UNAUTHORIZED") {
						t.Fatalf("expected original native error when fallback is disabled, got %v", err)
					}
				})
			}
		})
	}
}

func TestPrepareSourceFallsBackToLocalDockerImageWhenNativeResolveFails(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	withEngineClient(t, engineWithLocalImage(t, true), nil)
	withDockerExportTools(t)

	for errName, lookupErr := range map[string]error{
		"UNAUTHORIZED":     nativeUnauthorizedErr(),
		"DENIED":           nativeDeniedErr(),
		"HTTP_401":         &transport.Error{StatusCode: http.StatusUnauthorized},
		"HTTP_403":         &transport.Error{StatusCode: http.StatusForbidden},
		"NAME_UNKNOWN":     nativeNotFoundErr(transport.NameUnknownErrorCode),
		"MANIFEST_UNKNOWN": nativeNotFoundErr(transport.ManifestUnknownErrorCode),
		"HTTP_404":         &transport.Error{StatusCode: http.StatusNotFound},
	} {
		t.Run(errName, func(t *testing.T) {
			patches := gomonkey.ApplyFuncReturn(remote.Image, nil, lookupErr)
			defer patches.Reset()

			for name, fn := range map[string]func(context.Context, SourceSpec) (*PreparedSource, error){
				"PrepareSource":      PrepareSource,
				"PrepareLocalSource": PrepareLocalSource,
			} {
				t.Run(name, func(t *testing.T) {
					got, err := fn(context.Background(), SourceSpec{ImageRef: localOnlyRef})
					assertLocalDockerSource(t, got, err)
				})
			}
		})
	}
}

func TestPrepareSourceLocalFallbackKeepsUserImage(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	patches := gomonkey.ApplyFuncReturn(remote.Image, nil, &transport.Error{StatusCode: http.StatusNotFound})
	defer patches.Reset()
	withEngineClient(t, engineWithLocalImage(t, true), nil)
	withDockerExportTools(t)
	patches.ApplyFunc(dockerRun, func(ctx context.Context, configDir string, args ...string) error {
		t.Fatalf("cleanup must not touch the user's local image, got docker %v", args)
		return nil
	})

	got, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	assertLocalDockerSource(t, got, err)
	got.Cleanup(context.Background())
}

func TestPrepareSourceKeepsNativeErrorWhenImageIsNotLocal(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeUnauthorizedErr())
	defer patches.Reset()
	withEngineClient(t, engineWithLocalImage(t, false), nil)
	withDockerExportTools(t)
	patches.ApplyFunc(dockerOutput, func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		return nil, errors.New("Error: No such image")
	})

	got, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	if err == nil || !strings.Contains(err.Error(), "native export failed to resolve image") || !strings.Contains(err.Error(), "UNAUTHORIZED") {
		t.Fatalf("expected the original native error, got source=%#v err=%v", got, err)
	}
}

func TestPrepareSourcePrefersRegistryWhenResolvable(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	patches := gomonkey.ApplyFuncReturn(remote.Image, empty.Image, nil)
	defer patches.Reset()
	withEngineClient(t, engineMustNotBeConsulted(t, "registry resolved image"), nil)

	got, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	if err != nil {
		t.Fatalf("PrepareSource failed: %v", err)
	}
	if got.ExportMode != ExportModeNative {
		t.Fatalf("ExportMode=%q, want native", got.ExportMode)
	}
}

func TestPrepareSourceFallsBackToLocalDockerImageWhenSkopeoFails(t *testing.T) {
	enableLocalImageFallback(t)
	disableNativeRootfsExport(t)
	withDockerlessAndDockerExportTools(t)
	disableEngineClient(t)

	for errName, stderrErr := range map[string]string{
		"denied":           "requested access to the resource is denied",
		"unauthorized":     "unauthorized: authentication required",
		"http_401":         "invalid status code from registry 401 (Unauthorized)",
		"http_403":         "received unexpected HTTP status: 403 Forbidden",
		"manifest_unknown": "reading manifest v1 in registry.example.com/localtest/app: manifest unknown: manifest unknown",
		"name_unknown":     "NAME_UNKNOWN: repository name not known to registry",
		"http_404":         "invalid status code from registry 404 (Not Found)",
	} {
		t.Run(errName, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(skopeoOutput, func(ctx context.Context, authFile string, args ...string) ([]byte, error) {
				return nil, errors.New(stderrErr)
			})
			patches.ApplyFunc(dockerOutput, func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
				if len(args) == 4 && args[0] == "image" && args[1] == "inspect" && args[3] == localOnlyRef {
					return []byte(`[{"Id":"sha256:localimage","Config":{"Cmd":["app"],"WorkingDir":"/srv"}}]`), nil
				}
				t.Fatalf("unexpected dockerOutput args=%v", args)
				return nil, nil
			})

			got, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
			assertLocalDockerSource(t, got, err)
		})
	}
}

func TestPrepareSourceDoesNotFallBackOnTransientNativeErrors(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	withDockerExportTools(t)

	cases := map[string]error{
		"timeout": context.DeadlineExceeded,
		"dns":     &net.DNSError{Err: "no such host", Name: "registry.example.com"},
		"http500": &transport.Error{StatusCode: http.StatusInternalServerError},
		"http503": &transport.Error{StatusCode: http.StatusServiceUnavailable},
		"http429": &transport.Error{
			StatusCode: http.StatusTooManyRequests,
			Errors:     []transport.Diagnostic{{Code: transport.TooManyRequestsErrorCode, Message: "rate limit exceeded"}},
		},
		"platform_mismatch": errors.New("no child with platform linux/amd64 in index"),
	}

	for name, lookupErr := range cases {
		t.Run(name, func(t *testing.T) {
			patches := gomonkey.ApplyFuncReturn(remote.Image, nil, lookupErr)
			defer patches.Reset()
			withEngineClient(t, engineMustNotBeConsulted(t, "transient native error "+name), nil)

			_, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
			if err == nil || !errors.Is(err, lookupErr) {
				t.Fatalf("expected original transient error %v, got %v", lookupErr, err)
			}
		})
	}
}

func TestPrepareSourceDoesNotFallBackOnTransientSkopeoErrors(t *testing.T) {
	enableLocalImageFallback(t)
	disableNativeRootfsExport(t)
	withDockerlessAndDockerExportTools(t)
	disableEngineClient(t)

	cases := map[string]string{
		"timeout":                  "pinging container registry registry.example.com: context deadline exceeded",
		"dns":                      `pinging container registry registry.example.com: dial tcp: lookup registry.example.com: no such host`,
		"http500":                  "received unexpected HTTP status: 500 Internal Server Error",
		"http503":                  "received unexpected HTTP status: 503 Service Unavailable",
		"http429":                  "reading manifest v1: toomanyrequests: You have reached your pull rate limit",
		"local_permission_denied":  "open /tmp/cubemaster-skopeo-auth/auth.json: permission denied",
		"denied_in_ref_on_timeout": `Get "https://registry.example.com/v2/localtest/denied-app/manifests/v1": i/o timeout`,
	}

	for name, stderrMsg := range cases {
		t.Run(name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(skopeoOutput, func(ctx context.Context, authFile string, args ...string) ([]byte, error) {
				return nil, errors.New(stderrMsg)
			})
			patches.ApplyFunc(dockerOutput, func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
				t.Fatalf("docker must not be consulted on transient skopeo error %s, got %v", name, args)
				return nil, nil
			})

			_, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
			if err == nil || !strings.Contains(err.Error(), stderrMsg) {
				t.Fatalf("expected original skopeo error %q, got %v", stderrMsg, err)
			}
		})
	}
}

func TestPrepareSourceWithCredentialsNativeDeniedVsNotFound(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	withDockerExportTools(t)

	specWithCreds := SourceSpec{
		ImageRef:         localOnlyRef,
		RegistryUsername: "alice",
		RegistryPassword: "wrong-password",
	}

	t.Run("denied_401_does_not_fall_back", func(t *testing.T) {
		patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeUnauthorizedErr())
		defer patches.Reset()
		withEngineClient(t, engineMustNotBeConsulted(t, "explicit creds denied 401"), nil)

		_, err := PrepareSource(context.Background(), specWithCreds)
		if err == nil || !strings.Contains(err.Error(), "UNAUTHORIZED") {
			t.Fatalf("expected original auth error, got %v", err)
		}
	})

	t.Run("denied_403_does_not_fall_back", func(t *testing.T) {
		patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeDeniedErr())
		defer patches.Reset()
		withEngineClient(t, engineMustNotBeConsulted(t, "explicit creds denied 403"), nil)

		_, err := PrepareSource(context.Background(), specWithCreds)
		if err == nil || !strings.Contains(err.Error(), "DENIED") {
			t.Fatalf("expected original auth error, got %v", err)
		}
	})

	t.Run("not_found_404_still_falls_back", func(t *testing.T) {
		patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeNotFoundErr(transport.ManifestUnknownErrorCode))
		defer patches.Reset()
		withEngineClient(t, engineWithLocalImage(t, true), nil)

		got, err := PrepareSource(context.Background(), specWithCreds)
		assertLocalDockerSource(t, got, err)
	})
}

func TestPrepareSourceWithCredentialsSkopeoDeniedVsNotFound(t *testing.T) {
	enableLocalImageFallback(t)
	disableNativeRootfsExport(t)
	withDockerlessAndDockerExportTools(t)
	disableEngineClient(t)

	specWithCreds := SourceSpec{
		ImageRef:         localOnlyRef,
		RegistryUsername: "alice",
		RegistryPassword: "wrong-password",
	}

	t.Run("denied_401_does_not_fall_back", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(skopeoOutput, func(ctx context.Context, authFile string, args ...string) ([]byte, error) {
			return nil, errors.New("unauthorized: authentication required")
		})
		patches.ApplyFunc(dockerOutput, func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
			t.Fatalf("docker must not be consulted when explicit creds are rejected, got %v", args)
			return nil, nil
		})

		_, err := PrepareSource(context.Background(), specWithCreds)
		if err == nil || !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("expected original skopeo auth error, got %v", err)
		}
	})

	t.Run("not_found_404_still_falls_back", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(skopeoOutput, func(ctx context.Context, authFile string, args ...string) ([]byte, error) {
			return nil, errors.New("reading manifest v1 in docker.io/localtest/app: manifest unknown")
		})
		patches.ApplyFunc(dockerOutput, func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
			if len(args) == 4 && args[0] == "image" && args[1] == "inspect" && args[3] == localOnlyRef {
				return []byte(`[{"Id":"sha256:localimage","Config":{"Cmd":["app"],"WorkingDir":"/srv"}}]`), nil
			}
			t.Fatalf("unexpected dockerOutput args=%v", args)
			return nil, nil
		})

		got, err := PrepareSource(context.Background(), specWithCreds)
		assertLocalDockerSource(t, got, err)
	})
}

func TestPrepareSourceDoesNotFallBackWithoutTar(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeUnauthorizedErr())
	defer patches.Reset()
	withEngineClient(t, engineWithLocalImage(t, true), nil)
	withExecutableLookPath(t, func(file string) (string, error) {
		return "", errors.New("not found")
	})

	_, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	if err == nil || !strings.Contains(err.Error(), "native export failed to resolve image") {
		t.Fatalf("expected the original native error when tar is unavailable, got %v", err)
	}
}

// The engine API can find the image while the docker CLI the export path runs
// is absent, e.g. TemplateCenter in a container with the socket bind-mounted.
func TestPrepareSourceDoesNotFallBackWithoutDockerCLI(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	patches := gomonkey.ApplyFuncReturn(remote.Image, nil, nativeUnauthorizedErr())
	defer patches.Reset()
	withEngineClient(t, engineWithLocalImage(t, true), nil)
	withExecutableLookPath(t, func(file string) (string, error) {
		if file == "tar" {
			return "/usr/bin/tar", nil
		}
		return "", errors.New("not found")
	})

	_, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	if err == nil || !strings.Contains(err.Error(), "native export failed to resolve image") {
		t.Fatalf("expected the original native error when the docker CLI is unavailable, got %v", err)
	}
}

// A failure after the registry resolved the image must not switch to a
// same-tag local image, which may be stale.
func TestPrepareSourceDoesNotFallBackAfterNativeResolve(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	patches := gomonkey.ApplyFuncReturn(remote.Image, configErrImage{empty.Image}, nil)
	defer patches.Reset()
	withEngineClient(t, engineMustNotBeConsulted(t, "registry resolved image"), nil)
	withDockerExportTools(t)

	_, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	if err == nil || !strings.Contains(err.Error(), "config blob fetch failed") {
		t.Fatalf("expected the config fetch error, got %v", err)
	}
}

func TestPrepareSourceDoesNotFallBackAfterSkopeoResolve(t *testing.T) {
	enableLocalImageFallback(t)
	disableNativeRootfsExport(t)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	withDockerlessAndDockerExportTools(t)
	patches.ApplyFunc(skopeoOutput, func(ctx context.Context, authFile string, args ...string) ([]byte, error) {
		if len(args) > 1 && args[1] == "--config" {
			return nil, errors.New("connection reset by peer")
		}
		return []byte(`{"Digest":"sha256:remote"}`), nil
	})
	disableEngineClient(t)
	patches.ApplyFunc(dockerOutput, func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		t.Fatalf("docker must not be consulted after skopeo resolved the image, got %v", args)
		return nil, nil
	})

	_, err := PrepareSource(context.Background(), SourceSpec{ImageRef: localOnlyRef})
	if err == nil || !strings.Contains(err.Error(), "skopeo inspect --config") {
		t.Fatalf("expected the skopeo --config error, got %v", err)
	}
}

func TestPrepareSourceDoesNotFallBackForInvalidImageRef(t *testing.T) {
	enableLocalImageFallback(t)
	t.Setenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED", "true")
	withDockerExportTools(t)
	withEngineClient(t, engineMustNotBeConsulted(t, "invalid image ref"), nil)

	if _, err := PrepareSource(context.Background(), SourceSpec{ImageRef: "--help"}); err == nil {
		t.Fatal("expected invalid image ref to be rejected")
	}
}
