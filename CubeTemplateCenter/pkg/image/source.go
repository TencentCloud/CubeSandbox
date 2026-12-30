// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

func PrepareLocalSource(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	// Validate the reference up front so both the docker and dockerless branches
	// enforce the same argument-injection guard before the ref is handed to
	// external CLI subprocesses (docker / skopeo).
	if err := ValidateImageRef(spec.ImageRef); err != nil {
		return nil, err
	}
	if nativeRootfsExportEnabled() {
		source, err := prepareNativeSource(ctx, spec)
		return withLocalDockerFallback(ctx, spec, source, err)
	}
	// In dockerless mode a redo re-resolves the source from the registry via
	// skopeo, or from the local docker daemon when local fallback is enabled
	// and the registry definitively reports the image missing or denied. This
	// intentionally relaxes the docker-path requirement that the image still
	// exist locally.
	if hasDockerlessRootfsExportTools() {
		source, err := prepareDockerlessSource(ctx, spec)
		return withLocalDockerFallback(ctx, spec, source, err)
	}
	inspectOutput, err := dockerOutput(ctx, "", "image", "inspect", "--", spec.ImageRef)
	if err != nil {
		return nil, fmt.Errorf("redo requires source image %s to still exist locally: %w", spec.ImageRef, err)
	}
	var inspectList []dockerInspectImage
	if err := json.Unmarshal(inspectOutput, &inspectList); err != nil {
		return nil, fmt.Errorf("unmarshal local docker inspect output: %w", err)
	}
	if len(inspectList) == 0 {
		return nil, fmt.Errorf("docker image inspect returned empty result for %s", spec.ImageRef)
	}
	inspectInfo := inspectList[0]
	configJSON, err := json.Marshal(inspectInfo.Config)
	if err != nil {
		return nil, fmt.Errorf("marshal image Config: %w", err)
	}
	return &PreparedSource{
		LocalRef:       spec.ImageRef,
		Digest:         firstNonEmptyDigest(inspectInfo),
		Config:         inspectInfo.Config,
		ConfigJSON:     string(configJSON),
		MasterNodeIP:   NormalizeBaseURL(spec.DownloadBaseURL),
		OnPullProgress: spec.OnPullProgress,
	}, nil
}

func PrepareSource(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	if nativeRootfsExportEnabled() {
		source, err := prepareNativeSource(ctx, spec)
		return withLocalDockerFallback(ctx, spec, source, err)
	}
	if hasDockerlessRootfsExportTools() {
		source, err := prepareDockerlessSource(ctx, spec)
		return withLocalDockerFallback(ctx, spec, source, err)
	}
	return prepareDockerSource(ctx, spec)
}

const localImageFallbackEnv = "CUBEMASTER_LOCAL_IMAGE_FALLBACK_ENABLED"

// localImageFallbackEnabled reports whether TemplateCenter may fall back to an
// image already present in the local docker daemon when the registry lookup
// fails. Default is false: Docker Hub returns UNAUTHORIZED for both private
// and nonexistent repositories, so enabling this lets any caller who can create
// templates build from images cached in the host daemon (such as control-plane
// images or private images pulled with other credentials) by guessing their
// names.
func localImageFallbackEnabled() bool {
	if v := strings.TrimSpace(os.Getenv(localImageFallbackEnv)); v != "" {
		enabled, err := strconv.ParseBool(v)
		return err == nil && enabled
	}
	return false
}

type registryLookupFailureKind int

const (
	registryLookupFailureOther registryLookupFailureKind = iota
	registryLookupFailureNotFound
	registryLookupFailureDenied
)

// registryLookupError marks a failure to resolve the image from its registry
// along with how the registry responded. Only definitive not-found or denied
// responses are eligible for the local docker fallback; failures after
// resolution and transient registry errors are not wrapped, so they never
// trigger the fallback.
type registryLookupError struct {
	err  error
	kind registryLookupFailureKind
}

func (e *registryLookupError) Error() string { return e.err.Error() }
func (e *registryLookupError) Unwrap() error { return e.err }

func classifyNativeRegistryLookupError(err error) registryLookupFailureKind {
	var terr *transport.Error
	if !errors.As(err, &terr) {
		return registryLookupFailureOther
	}
	// Check denied codes before not-found so auth rejections are never
	// misclassified as not-found when explicit credentials were supplied.
	hasNotFound := false
	for _, diag := range terr.Errors {
		switch diag.Code {
		case transport.UnauthorizedErrorCode, transport.DeniedErrorCode:
			return registryLookupFailureDenied
		case transport.NameUnknownErrorCode, transport.ManifestUnknownErrorCode:
			hasNotFound = true
		}
	}
	if hasNotFound {
		return registryLookupFailureNotFound
	}
	switch terr.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return registryLookupFailureDenied
	case http.StatusNotFound:
		return registryLookupFailureNotFound
	}
	return registryLookupFailureOther
}

func classifySkopeoRegistryLookupError(err error) registryLookupFailureKind {
	if err == nil || errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrPermission) {
		return registryLookupFailureOther
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "executable file not found") || strings.Contains(lower, "permission denied") {
		return registryLookupFailureOther
	}
	// Check denied markers before not-found so auth rejections are never
	// misclassified as not-found when explicit credentials were supplied.
	for _, marker := range []string{
		"unauthorized:",
		": unauthorized",
		"401 unauthorized",
		"401 (unauthorized)",
		"authentication required",
		"requested access to the resource is denied",
		"access denied",
		"denied:",
		": denied",
		"403 forbidden",
		"403 (forbidden)",
		"forbidden:",
		": forbidden",
		"status 401",
		"status: 401",
		"status code 401",
		"registry 401",
		"http 401",
		"status 403",
		"status: 403",
		"status code 403",
		"registry 403",
		"http 403",
	} {
		if strings.Contains(lower, marker) {
			return registryLookupFailureDenied
		}
	}
	for _, marker := range []string{
		"manifest_unknown",
		"manifest unknown",
		"name_unknown",
		"name unknown",
		"repository name not known",
		"404 not found",
		"404 (not found)",
		"status 404",
		"status: 404",
		"status code 404",
		"registry 404",
		"http 404",
		": not found",
		"manifest not found",
		"image not found",
		"repository not found",
	} {
		if strings.Contains(lower, marker) {
			return registryLookupFailureNotFound
		}
	}
	return registryLookupFailureOther
}

// withLocalDockerFallback returns the registry-resolved source unchanged. Only
// when CUBEMASTER_LOCAL_IMAGE_FALLBACK_ENABLED is enabled, the registry
// definitively reported the image as missing or denied (and explicit registry
// credentials were not rejected), and the docker daemon already holds the image
// (built or loaded locally, never pushed) does it switch to that local copy.
// The local image is never pulled and is not removed after the build.
func withLocalDockerFallback(ctx context.Context, spec SourceSpec, source *PreparedSource, err error) (*PreparedSource, error) {
	if err == nil {
		return source, nil
	}
	if !localImageFallbackEnabled() {
		return nil, err
	}
	var lookupErr *registryLookupError
	if !errors.As(err, &lookupErr) || ValidateImageRef(spec.ImageRef) != nil {
		return nil, err
	}
	if lookupErr.kind == registryLookupFailureOther {
		return nil, err
	}
	if lookupErr.kind == registryLookupFailureDenied && (spec.RegistryUsername != "" || spec.RegistryPassword != "") {
		return nil, err
	}
	local, localErr := prepareExistingDockerSource(ctx, spec)
	if localErr != nil {
		return nil, err
	}
	log.G(ctx).Warnf("image %s could not be resolved from its registry (%v); using the copy in the local docker daemon", spec.ImageRef, err)
	return local, nil
}

// prepareExistingDockerSource inspects an image already present in the local
// docker daemon. It fails instead of pulling when the image is absent, and when
// the docker CLI or tar is missing: the engine API can find the image without
// the CLI, but the docker export path runs `docker export` piped into tar, and
// the native and dockerless preflights check for neither.
//
// Digest formatting intentionally stays on dockerInspectToPreparedSource's bare
// sha256:... form (via firstNonEmptyDigest) rather than native/dockerless's
// name@sha256:... form so existing docker-path fingerprints are unchanged; a
// fallback image only changes artifact ID once it becomes resolvable remotely.
func prepareExistingDockerSource(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	for _, tool := range []string{"docker", "tar"} {
		if _, err := executableLookPath(tool); err != nil {
			return nil, err
		}
	}
	if cli, err := newEngineClient(); err == nil {
		if info, err := engineImageInspectWithClient(ctx, cli, spec.ImageRef); err == nil {
			return dockerInspectToPreparedSource(spec, *info, true, "")
		}
	}
	inspectOutput, err := dockerOutput(ctx, "", "image", "inspect", "--", spec.ImageRef)
	if err != nil {
		return nil, err
	}
	var inspectList []dockerInspectImage
	if err := json.Unmarshal(inspectOutput, &inspectList); err != nil {
		return nil, fmt.Errorf("unmarshal local docker inspect output: %w", err)
	}
	if len(inspectList) == 0 {
		return nil, fmt.Errorf("docker image inspect returned empty result for %s", spec.ImageRef)
	}
	return dockerInspectToPreparedSource(spec, inspectList[0], true, "")
}

func prepareNativeSource(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	if err := ValidateImageRef(spec.ImageRef); err != nil {
		return nil, err
	}

	ref, err := parseImageReference(spec.ImageRef)
	if err != nil {
		return nil, fmt.Errorf("native export failed to parse image ref %q: %w", spec.ImageRef, err)
	}

	var authCfg *RegistryAuthConfig
	if spec.RegistryUsername != "" || spec.RegistryPassword != "" {
		authCfg = &RegistryAuthConfig{Username: spec.RegistryUsername, Password: spec.RegistryPassword}
	}
	auth, err := registryAuthenticator(ctx, ref, authCfg)
	if err != nil {
		return nil, fmt.Errorf("native export failed to resolve registry auth for %q: %w", spec.ImageRef, err)
	}
	jobs := nativeExportConcurrency()
	platOpt := remote.WithPlatform(defaultPlatform())
	jobsOpt := remote.WithJobs(jobs)

	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuth(auth), platOpt, jobsOpt)
	if err != nil {
		wrapped := fmt.Errorf("native export failed to resolve image %q (if this is a multi-arch index, verify the requested platform exists): %w", spec.ImageRef, err)
		if kind := classifyNativeRegistryLookupError(err); kind != registryLookupFailureOther {
			return nil, &registryLookupError{err: wrapped, kind: kind}
		}
		return nil, wrapped
	}

	cfgFile, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("failed to get config file for %q: %w", spec.ImageRef, err)
	}

	manifest, err := img.Manifest()
	if err != nil {
		return nil, fmt.Errorf("failed to get manifest for %q: %w", spec.ImageRef, err)
	}

	var compressedSize int64
	for _, layer := range manifest.Layers {
		compressedSize += layer.Size
	}

	digest, err := img.Digest()
	if err != nil {
		return nil, fmt.Errorf("failed to get digest for %q: %w", spec.ImageRef, err)
	}

	// Make sure the digest aligns with the dockerless/skopeo canonical format
	// (name@sha256:...) to preserve fingerprint cache hits.
	unifiedDigest := imageDigestFromReference(ref, digest.String())

	cfg := convertV1Config(cfgFile.Config)
	configJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal image Config: %w", err)
	}

	return &PreparedSource{
		LocalRef:            spec.ImageRef,
		Digest:              unifiedDigest,
		Config:              cfg,
		ConfigJSON:          string(configJSON),
		MasterNodeIP:        NormalizeBaseURL(spec.DownloadBaseURL),
		ExportMode:          ExportModeNative,
		CompressedSizeBytes: compressedSize,
		RegistryAuth:        authCfg,
		nativeImage:         img,
		Cleanup:             func(context.Context) {}, // no-op for native
		OnPullProgress:      spec.OnPullProgress,
	}, nil
}

// convertV1Config extracts only the fields necessary for container execution.
// Fields like ExposedPorts, Volumes, Labels, StopSignal, and Healthcheck
// are intentionally omitted as they are not relevant to Cube's runtime
// configuration or rootfs extraction logic.
func convertV1Config(cfg v1.Config) DockerImageConfig {
	return DockerImageConfig{
		Entrypoint: cfg.Entrypoint,
		Cmd:        cfg.Cmd,
		Env:        cfg.Env,
		WorkingDir: cfg.WorkingDir,
		User:       cfg.User,
	}
}

func prepareDockerlessSource(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	if err := ValidateImageRef(spec.ImageRef); err != nil {
		return nil, err
	}
	authFile, cleanup, err := createSkopeoAuthFile(spec.ImageRef, spec.RegistryUsername, spec.RegistryPassword)
	if err != nil {
		return nil, err
	}
	sourceRef := skopeoDockerImageRef(spec.ImageRef)
	inspectOutput, err := skopeoOutput(ctx, authFile, "inspect", sourceRef)
	if err != nil {
		cleanup()
		wrapped := fmt.Errorf("skopeo inspect %s failed: %w", spec.ImageRef, err)
		if kind := classifySkopeoRegistryLookupError(err); kind != registryLookupFailureOther {
			return nil, &registryLookupError{err: wrapped, kind: kind}
		}
		return nil, wrapped
	}
	configOutput, err := skopeoOutput(ctx, authFile, "inspect", "--config", sourceRef)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("skopeo inspect --config %s failed: %w", spec.ImageRef, err)
	}

	var inspectInfo skopeoInspectImage
	if err := json.Unmarshal(inspectOutput, &inspectInfo); err != nil {
		cleanup()
		return nil, fmt.Errorf("unmarshal skopeo inspect output: %w", err)
	}
	var configInfo skopeoInspectConfig
	if err := json.Unmarshal(configOutput, &configInfo); err != nil {
		cleanup()
		return nil, fmt.Errorf("unmarshal skopeo inspect config output: %w", err)
	}
	configJSON, err := json.Marshal(configInfo.Config)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("marshal image Config: %w", err)
	}
	return &PreparedSource{
		LocalRef:            spec.ImageRef,
		Digest:              skopeoImageDigest(inspectInfo, spec.ImageRef),
		Config:              configInfo.Config,
		ConfigJSON:          string(configJSON),
		MasterNodeIP:        NormalizeBaseURL(spec.DownloadBaseURL),
		ExportMode:          ExportModeDockerless,
		SkopeoAuthFile:      authFile,
		CompressedSizeBytes: skopeoLayersTotalSize(inspectInfo),
		OnPullProgress:      spec.OnPullProgress,
		Cleanup: func(context.Context) {
			cleanup()
		},
	}, nil
}

func prepareDockerSource(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	// Validate the reference up front so the docker prepare path enforces the
	// same argument-injection guard as the dockerless path before the ref is
	// handed to docker subprocesses.
	if err := ValidateImageRef(spec.ImageRef); err != nil {
		return nil, err
	}
	if source, err := prepareDockerSourceWithEngine(ctx, spec); err == nil {
		return source, nil
	}
	return prepareDockerSourceWithCLI(ctx, spec)
}

func prepareDockerSourceWithEngine(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	cli, err := newEngineClient()
	if err != nil {
		return nil, err
	}
	inspectInfo, err := engineImageInspectWithClient(ctx, cli, spec.ImageRef)
	imageExistsLocally := err == nil
	if err != nil && !errors.Is(err, errEngineImageNotFound) {
		return nil, err
	}
	if !imageExistsLocally {
		if err := engineImagePullWithClient(ctx, cli, spec); err != nil {
			return nil, err
		}
		inspectInfo, err = engineImageInspectWithClient(ctx, cli, spec.ImageRef)
		if err != nil {
			return nil, fmt.Errorf("engine image inspect %s failed after pull: %w", spec.ImageRef, err)
		}
	}
	return dockerInspectToPreparedSource(spec, *inspectInfo, imageExistsLocally, "")
}

func prepareDockerSourceWithCLI(ctx context.Context, spec SourceSpec) (*PreparedSource, error) {
	var (
		dockerConfigDir       string
		removeDockerConfigDir bool
		imageExistsLocally    bool
		inspectOutput         []byte
		err                   error
	)
	defer func() {
		if removeDockerConfigDir && dockerConfigDir != "" {
			_ = os.RemoveAll(dockerConfigDir)
		}
	}()
	inspectOutput, err = dockerOutput(ctx, "", "image", "inspect", "--", spec.ImageRef)
	if err == nil {
		imageExistsLocally = true
	}
	if spec.RegistryUsername != "" || spec.RegistryPassword != "" {
		tmpDir, err := os.MkdirTemp("", "cubemaster-docker-config-*")
		if err != nil {
			return nil, err
		}
		dockerConfigDir = tmpDir
		removeDockerConfigDir = true
		if err := dockerLogin(ctx, dockerConfigDir, spec.ImageRef, spec.RegistryUsername, spec.RegistryPassword); err != nil {
			return nil, err
		}
	}
	if !imageExistsLocally {
		if err := dockerPull(ctx, dockerConfigDir, spec.ImageRef, spec.OnPullProgress); err != nil {
			return nil, fmt.Errorf("docker pull %s failed: %w", spec.ImageRef, err)
		}
		inspectOutput, err = dockerOutput(ctx, dockerConfigDir, "image", "inspect", "--", spec.ImageRef)
		if err != nil {
			return nil, fmt.Errorf("docker image inspect %s failed: %w", spec.ImageRef, err)
		}
	}
	var inspectList []dockerInspectImage
	if err := json.Unmarshal(inspectOutput, &inspectList); err != nil {
		return nil, fmt.Errorf("unmarshal docker inspect output: %w", err)
	}
	if len(inspectList) == 0 {
		return nil, fmt.Errorf("docker image inspect returned empty result for %s", spec.ImageRef)
	}
	source, err := dockerInspectToPreparedSource(spec, inspectList[0], imageExistsLocally, dockerConfigDir)
	if err != nil {
		return nil, err
	}
	removeDockerConfigDir = false
	return source, nil
}

func dockerInspectToPreparedSource(spec SourceSpec, inspectInfo dockerInspectImage, imageExistsLocally bool, dockerConfigDir string) (*PreparedSource, error) {
	configJSON, err := json.Marshal(inspectInfo.Config)
	if err != nil {
		return nil, fmt.Errorf("marshal image Config: %w", err)
	}
	source := &PreparedSource{
		LocalRef:       spec.ImageRef,
		Digest:         firstNonEmptyDigest(inspectInfo),
		Config:         inspectInfo.Config,
		ConfigJSON:     string(configJSON),
		MasterNodeIP:   NormalizeBaseURL(spec.DownloadBaseURL),
		OnPullProgress: spec.OnPullProgress,
		Cleanup: func(cleanupCtx context.Context) {
			if dockerConfigDir != "" {
				_ = os.RemoveAll(dockerConfigDir)
			}
			if !imageExistsLocally {
				_ = dockerRun(cleanupCtx, "", "image", "rm", "-f", "--", spec.ImageRef)
			}
		},
	}
	return source, nil
}

func createSkopeoAuthFile(imageRef, username, password string) (string, func(), error) {
	if username == "" && password == "" {
		return "", func() {}, nil
	}
	tmpDir, err := os.MkdirTemp("", "cubemaster-skopeo-auth-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tmpDir)
	}
	authPayload := map[string]any{
		"auths": map[string]any{
			registryHostFromImageRef(imageRef): map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
			},
		},
	}
	payload, err := json.Marshal(authPayload)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	authFile := filepath.Join(tmpDir, "auth.json")
	if err := os.WriteFile(authFile, payload, 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return authFile, cleanup, nil
}

func skopeoImageDigest(info skopeoInspectImage, imageRef string) string {
	if info.Digest == "" {
		return ""
	}
	name := info.Name
	if name == "" {
		name = imageNameWithoutTagDigest(imageRef)
	}
	if name == "" {
		return info.Digest
	}
	return name + "@" + info.Digest
}

// imageDigestFromReference unifies native digest formatting with skopeo's
// canonical dockerless form so equivalent refs share cache keys.
func imageDigestFromReference(ref name.Reference, hexDigest string) string {
	if hexDigest == "" {
		return ""
	}
	namePart := dockerlessCanonicalName(ref.Context().Name())
	if namePart == "" {
		return hexDigest
	}
	return namePart + "@" + hexDigest
}

func dockerlessCanonicalName(namePart string) string {
	if strings.HasPrefix(namePart, "index.docker.io/") {
		return "docker.io/" + strings.TrimPrefix(namePart, "index.docker.io/")
	}
	return namePart
}

func firstNonEmptyDigest(info dockerInspectImage) string {
	if len(info.RepoDigests) > 0 && info.RepoDigests[0] != "" {
		rd := info.RepoDigests[0]
		// RepoDigests entries are canonical references of the form
		// "name@sha256:...". We only want the digest portion so that
		// callers can compose "ref@digest" without producing
		// "name:tag@name@sha256:..." style duplication.
		if at := strings.Index(rd, "@"); at >= 0 && at+1 < len(rd) {
			return rd[at+1:]
		}
		return rd
	}
	return info.ID
}
