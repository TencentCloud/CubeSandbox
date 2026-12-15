// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func cubestorSharedImageVolumeName(artifactID string) string {
	id := strings.TrimSpace(artifactID)
	if id == "" {
		return ""
	}
	return "img-" + id
}

func generateTemplateCreateRequest(ctx context.Context, req *types.CreateTemplateFromImageReq, artifact *models.RootfsArtifact, imageCfg DockerImageConfig, downloadBaseURL string) (*types.CreateCubeSandboxReq, error) {
	annotations := map[string]string{
		constants.CubeAnnotationAppSnapshotTemplateID:      req.TemplateID,
		constants.CubeAnnotationsAppSnapshotCreate:         "true",
		constants.CubeAnnotationAppSnapshotVersion:         DefaultTemplateVersion,
		constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		constants.CubeAnnotationRootfsArtifactID:           artifact.ArtifactID,
		constants.CubeAnnotationWritableLayerSize:          req.WritableLayerSize,
		constants.CubeAnnotationTemplateSpecFingerprint:    artifact.TemplateSpecFingerprint,
	}
	if req.Qos != nil {
		networkQosAnnotation, err := qos.MarshalNetworkAnnotation(req.Qos.Network)
		if err != nil {
			return nil, err
		}
		if networkQosAnnotation != "" {
			annotations[constants.CubeAnnotationsNetWork] = networkQosAnnotation
		}
		blockIOQosAnnotation, err := qos.MarshalBlockIOAnnotation(req.Qos.BlockIO)
		if err != nil {
			return nil, err
		}
		if blockIOQosAnnotation != "" {
			annotations[constants.CubeAnnotationsBlkQos] = blockIOQosAnnotation
		}
	}
	if ShouldInjectEnvdIntoTemplate(req) {
		annotations[constants.CubeAnnotationsInjectEnvd] = constants.CubeAnnotationsInjectEnvdOptIn
	}
	sizeGi, err := quantityToGi(req.WritableLayerSize)
	if err == nil && sizeGi > 0 {
		annotations[constants.CubeAnnotationsSystemDiskSize] = strconv.FormatInt(sizeGi, 10)
	}
	if len(req.ExposedPorts) > 0 {
		annotations[constants.AnnotationsExposedPort] = formatExposedPortsAnnotation(req.ExposedPorts)
	}
	if req.EnableIvshmem != nil && *req.EnableIvshmem {
		annotations[constants.CubeAnnotationEnableIvshmem] = "true"
	}
	if req.CgroupMode != nil && *req.CgroupMode != "" {
		annotations[constants.CubeAnnotationCgroupMode] = *req.CgroupMode
	}
	if err := applyTemplateMaxResourceAnnotations(req, annotations); err != nil {
		return nil, err
	}
	rootVolume := &types.Volume{
		Name: rootfsWritableVolumeName,
		VolumeSource: &types.VolumeSource{
			EmptyDir: &types.EmptyDirVolumeSource{
				SizeLimit: req.WritableLayerSize,
			},
		},
	}
	// The stored request always carries the CubeMaster download endpoint, the
	// one address the deployment guarantees every node can reach; it can then
	// proxy to CubeTemplateCenter / S3 as needed. The optional direct S3 URL is
	// added only at distribution time (artifactDirectDownloadURL) and is never
	// persisted here, so nodes that cannot dial the object store still work.
	downloadURL := buildDownloadURL(effectiveArtifactDownloadBaseURL(downloadBaseURL, artifact), artifact.ArtifactID, artifact.DownloadToken)
	imageAnnotations := map[string]string{
		constants.CubeAnnotationRootfsArtifactID:        artifact.ArtifactID,
		constants.CubeAnnotationRootfsArtifactURL:       downloadURL,
		constants.CubeAnnotationRootfsArtifactToken:     artifact.DownloadToken,
		constants.CubeAnnotationRootfsArtifactSHA256:    artifact.Ext4SHA256,
		constants.CubeAnnotationRootfsArtifactSizeBytes: strconv.FormatInt(artifact.Ext4SizeBytes, 10),
		constants.CubeAnnotationWritableLayerSize:       req.WritableLayerSize,
		constants.CubeAnnotationTemplateSpecFingerprint: artifact.TemplateSpecFingerprint,
	}
	if isEROFSArtifact(artifact) {
		baseURL := effectiveArtifactDownloadBaseURL(downloadBaseURL, artifact)
		applyEROFSAnnotations(imageAnnotations, artifact, baseURL)
		// The format also goes on the request itself: scheduling reads it from
		// there, and it survives a create that supplies its own containers.
		annotations[constants.CubeAnnotationRootfsFormat] = RootfsFormatEROFS
	} else if constants.IsCubestorBackend(req.Backend) {
		// The shared cubestor image volume only carries an ext4 rootfs; an
		// EROFS artifact is composed from its blobs instead.
		if volName := cubestorSharedImageVolumeName(artifact.ArtifactID); volName != "" {
			imageAnnotations[constants.CubeAnnotationRootfsImageVolume] = volName
		}
	}
	command := imageCfg.Entrypoint
	args := imageCfg.Cmd
	if req.ContainerOverrides != nil {
		if len(req.ContainerOverrides.Command) > 0 {
			command = req.ContainerOverrides.Command
		}
		if len(req.ContainerOverrides.Args) > 0 {
			args = req.ContainerOverrides.Args
		}
	}
	envs := envListToKeyValues(imageCfg.Env)
	withRuntimeCA := runtimeCAEnvEnabled(req) && artifact.CubeEgressCABaked && imageCfg.CubeEgressCABundlePath != ""
	if withRuntimeCA {
		// Image ENV and explicit template overrides both win over defaults.
		envs = mergeEnvOverrides(runtimeCAEnvDefaults(imageCfg.CubeEgressCABundlePath), envs)
	}
	if req.ContainerOverrides != nil {
		envs = mergeEnvOverrides(envs, req.ContainerOverrides.Envs)
	}
	if withRuntimeCA {
		// envd does not inherit the container environment for commands. Carry
		// just these defaults through the template for its /init request too.
		selected := make(map[string]bool, len(defaultRuntimeCAEnvNames))
		for _, name := range defaultRuntimeCAEnvNames {
			selected[name] = true
		}
		caEnvs := make(map[string]string, len(selected))
		for _, kv := range envs {
			if selected[kv.Key] {
				caEnvs[kv.Key] = kv.Value
			}
		}
		payload, err := json.Marshal(caEnvs)
		if err != nil {
			return nil, fmt.Errorf("marshal runtime CA environment: %w", err)
		}
		annotations[constants.CubeAnnotationRuntimeCAEnv] = string(payload)
	}
	workingDir := imageCfg.WorkingDir
	if req.ContainerOverrides != nil && req.ContainerOverrides.WorkingDir != "" {
		workingDir = req.ContainerOverrides.WorkingDir
	}
	resources := &types.Resource{Cpu: defaultTemplateCPU, Mem: defaultTemplateMemory}
	if req.ContainerOverrides != nil && req.ContainerOverrides.Resources != nil {
		resources = req.ContainerOverrides.Resources
	}
	securityContext := &types.ContainerSecurityContext{Privileged: true, ReadonlyRootfs: false}
	if req.ContainerOverrides != nil && req.ContainerOverrides.SecurityContext != nil {
		securityContext = req.ContainerOverrides.SecurityContext
		securityContext.ReadonlyRootfs = false
		// A custom user only changes the container process; the build itself
		// must stay privileged so the guest can set up its devices.
		if securityContext.RunAsUser != nil || securityContext.RunAsUsername != "" {
			securityContext.Privileged = true
		}
	}
	if req.ContainerOverrides != nil && req.ContainerOverrides.VolumeMounts != nil {
		for _, mount := range req.ContainerOverrides.VolumeMounts {
			if mount != nil && mount.ContainerPath == "/" {
				return nil, fmt.Errorf("container_overrides.volume_mounts must not override / because writable rootfs is template-owned")
			}
		}
	}
	volumeMounts := []*cubeboxv1.VolumeMounts{{
		Name:          rootfsWritableVolumeName,
		ContainerPath: "/",
	}}
	if req.ContainerOverrides != nil && len(req.ContainerOverrides.VolumeMounts) > 0 {
		volumeMounts = append(volumeMounts, req.ContainerOverrides.VolumeMounts...)
	}
	containerAnnotations := map[string]string{}
	if req.ContainerOverrides != nil && req.ContainerOverrides.Annotations != nil {
		for k, v := range req.ContainerOverrides.Annotations {
			containerAnnotations[k] = v
		}
	}
	container := &types.Container{
		Name:            "cubebox-name-0",
		Image:           &types.ImageSpec{Image: artifact.ArtifactID, StorageMedia: imagev1.ImageStorageMediaType_ext4.String(), WritableLayerSize: req.WritableLayerSize, Annotations: imageAnnotations},
		Command:         command,
		Args:            args,
		WorkingDir:      workingDir,
		Envs:            envs,
		VolumeMounts:    volumeMounts,
		DnsConfig:       dnsConfigOrNil(req.ContainerOverrides),
		RLimit:          defaultRLimit(req.ContainerOverrides),
		Resources:       resources,
		SecurityContext: securityContext,
		Probe:           probeOrNil(req.ContainerOverrides),
		Annotations:     containerAnnotations,
		Lifecycle:       req.Lifecycle,
	}
	out := &types.CreateCubeSandboxReq{
		Request:           &types.Request{RequestID: req.RequestID},
		Volumes:           []*types.Volume{rootVolume},
		Containers:        []*types.Container{container},
		Annotations:       annotations,
		InstanceType:      req.InstanceType,
		NetworkType:       req.NetworkType,
		CubeNetworkConfig: cloneCubeNetworkConfig(req.CubeNetworkConfig),
		Backend:           req.Backend,
	}
	if err := stampCreateRequestBackend(out, req.Backend); err != nil {
		return nil, err
	}
	return out, nil
}

func cloneCubeNetworkConfig(in *types.CubeNetworkConfig) *types.CubeNetworkConfig {
	return in.DeepCopy()
}

func formatTemplateImageCubeNetworkConfig(in *types.CubeNetworkConfig) string {
	if in == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	allowInternetAccess := "default(true)"
	if in.AllowInternetAccess != nil {
		allowInternetAccess = fmt.Sprintf("%t", *in.AllowInternetAccess)
	}
	return fmt.Sprintf("allow_internet_access=%s allow_out=%v deny_out=%v rules=%d",
		allowInternetAccess, in.AllowOut, in.DenyOut, len(in.Rules))
}

func dnsConfigOrNil(overrides *types.ContainerOverrides) *types.DNSConfig {
	if overrides == nil {
		return nil
	}
	return overrides.DnsConfig
}

func envListToKeyValues(envs []string) []*types.KeyValue {
	if len(envs) == 0 {
		return nil
	}
	out := make([]*types.KeyValue, 0, len(envs))
	for _, env := range envs {
		parts := strings.SplitN(env, "=", 2)
		kv := &types.KeyValue{Key: parts[0]}
		if len(parts) == 2 {
			kv.Value = parts[1]
		}
		out = append(out, kv)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Key < out[j].Key
	})
	return out
}

// mergeEnvOverrides layers template env overrides on top of the image ENV the
// way `docker run -e` does: an override replaces the image value for the same
// key, and image variables without an override are kept. Replacing the whole
// list instead would silently drop settings the image depends on (LANG,
// LC_ALL, LD_LIBRARY_PATH, ...) as soon as a single --env is passed.
func mergeEnvOverrides(imageEnvs, overrides []*types.KeyValue) []*types.KeyValue {
	if len(overrides) == 0 {
		return imageEnvs
	}
	merged := make([]*types.KeyValue, 0, len(imageEnvs)+len(overrides))
	index := make(map[string]int, len(imageEnvs)+len(overrides))
	add := func(kv *types.KeyValue) {
		if kv == nil {
			return
		}
		if i, ok := index[kv.Key]; ok {
			merged[i] = kv
			return
		}
		index[kv.Key] = len(merged)
		merged = append(merged, kv)
	}
	for _, kv := range imageEnvs {
		add(kv)
	}
	for _, kv := range overrides {
		add(kv)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].Key < merged[j].Key
	})
	return merged
}

func defaultRLimit(overrides *types.ContainerOverrides) *types.RLimit {
	if overrides != nil && overrides.RLimit != nil {
		return overrides.RLimit
	}
	return &types.RLimit{NoFile: 1000000}
}

func probeOrNil(overrides *types.ContainerOverrides) *types.Probe {
	if overrides == nil {
		return nil
	}
	return overrides.Probe
}

// applyEROFSAnnotations turns ext4 image annotations into those of a layered
// EROFS artifact: the format, the manifest URL and its digest. The ext4
// sha256 annotation is dropped: Ext4SHA256 of an EROFS row is a layout
// digest, and an ext4 code path that hashed a file against it must not get
// the chance to.
func applyEROFSAnnotations(annotations map[string]string, artifact *models.RootfsArtifact, baseURL string) {
	delete(annotations, constants.CubeAnnotationRootfsArtifactSHA256)
	delete(annotations, constants.CubeAnnotationRootfsArtifactDirectURL)
	annotations[constants.CubeAnnotationRootfsFormat] = RootfsFormatEROFS
	annotations[constants.CubeAnnotationRootfsManifestURL] = buildManifestURL(baseURL, artifact.ArtifactID, artifact.DownloadToken)
	annotations[constants.CubeAnnotationRootfsManifestDigest] = artifact.RootfsManifestDigest
}

// buildManifestURL is the node-facing manifest URL of an EROFS artifact,
// served like the ext4 download URL through CubeMaster. Object URLs derive
// from it (rootfsmanifest.ObjectURL).
func buildManifestURL(baseURL, artifactID, token string) string {
	return buildArtifactEndpointURL(baseURL, "/cube/template/artifact/manifest", artifactID, token)
}

func buildDownloadURL(baseURL, artifactID, token string) string {
	return buildArtifactEndpointURL(baseURL, "/cube/template/artifact/download", artifactID, token)
}

func buildArtifactEndpointURL(baseURL, endpoint, artifactID, token string) string {
	trimmed := strings.TrimRight(NormalizeBaseURL(baseURL), "/")
	if trimmed == "" {
		trimmed = "http://" + artifactRootHostHint()
	}
	u, err := url.Parse(trimmed + endpoint)
	if err != nil {
		return trimmed
	}
	query := u.Query()
	query.Set("artifact_id", artifactID)
	query.Set("token", token)
	u.RawQuery = query.Encode()
	return u.String()
}

// HostReachableByOtherNodes reports whether a host[:port] value can be dialed
// from another node. Wildcard binds (0.0.0.0, [::], ::) and loopback
// (localhost, 127.0.0.0/8, ::1) are only meaningful on this host, so they must
// never be handed to a Cubelet as a download address.
func HostReachableByOtherNodes(host string) bool {
	host = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	if host[0] == '[' {
		if end := strings.Index(host, "]"); end > 0 {
			host = host[1:end]
		}
	} else if idx := strings.LastIndex(host, ":"); idx > 0 && !strings.Contains(host[idx+1:], "]") {
		host = host[:idx]
	}
	host = strings.ToLower(host)
	switch host {
	case "", "0.0.0.0", "::", "localhost", "localhost.localdomain", "ip6-localhost":
		return false
	}
	if strings.HasPrefix(host, "127.") || host == "::1" {
		return false
	}
	return true
}

const sharedEnvNodeIP = "CUBE_SANDBOX_NODE_IP"

// ExternallyUsableBaseURL reports whether raw is a base URL other nodes can
// dial: non-empty, parseable, and not wildcard/loopback.
func ExternallyUsableBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(NormalizeBaseURL(trimmed))
	if err != nil {
		return false
	}
	return HostReachableByOtherNodes(u.Host)
}

// RewriteLoopbackBaseURLWithSharedNodeIP rewrites a loopback/wildcard base URL
// (127.0.0.1 / localhost / 0.0.0.0 / ::) to the routable node IP already
// exported in CUBE_SANDBOX_NODE_IP, preserving scheme and port.
//
// Returns "" when raw does not need rewriting, the node IP env is absent, or
// the env itself is unusable.
func RewriteLoopbackBaseURLWithSharedNodeIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	nodeIP := strings.TrimSpace(os.Getenv(sharedEnvNodeIP))
	if nodeIP == "" {
		return ""
	}
	parsedNodeIP := net.ParseIP(nodeIP)
	if parsedNodeIP == nil || parsedNodeIP.IsLoopback() || parsedNodeIP.IsUnspecified() {
		return ""
	}
	u, err := url.Parse(NormalizeBaseURL(raw))
	if err != nil {
		return ""
	}
	host := strings.TrimSpace(strings.ToLower(u.Hostname()))
	if !baseURLHostNeedsSharedNodeIP(host) {
		return ""
	}
	if port := strings.TrimSpace(u.Port()); port != "" {
		u.Host = net.JoinHostPort(nodeIP, port)
	} else {
		u.Host = nodeIP
	}
	return strings.TrimRight(u.String(), "/")
}

func baseURLHostNeedsSharedNodeIP(host string) bool {
	switch host {
	case "", "localhost", "localhost.localdomain", "ip6-localhost":
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsUnspecified()
}

// effectiveArtifactDownloadBaseURL picks the CubeMaster base URL embedded into
// Cubelet-facing download URLs. Every candidate must be externally usable:
// one-click historically ships CUBE_MASTER_ADDR=http://127.0.0.1:8089, and old
// artifact rows may carry a wildcard master_node_ip (http://0.0.0.0:8089) --
// handing either to a remote Cubelet makes every artifact download fail while
// the build job itself reports success. Unusable candidates are skipped with a
// warning so resolution falls through to the next source (or "" , which
// callers already treat as "not ready for distribution").
func effectiveArtifactDownloadBaseURL(fallback string, artifact *models.RootfsArtifact) string {
	if addr := strings.TrimSpace(os.Getenv(config.EnvMasterAddr)); addr != "" {
		if rewritten := RewriteLoopbackBaseURLWithSharedNodeIP(addr); rewritten != "" {
			return rewritten
		}
		if ExternallyUsableBaseURL(addr) {
			return NormalizeBaseURL(addr)
		}
		log.G(context.Background()).Warnf("environment %s=%q is wildcard/loopback and %s is unavailable; falling through", config.EnvMasterAddr, addr, sharedEnvNodeIP)
	}
	if cfg := config.GetConfig(); cfg != nil && cfg.Common != nil {
		if addr := strings.TrimSpace(cfg.Common.MasterAddr); addr != "" {
			if rewritten := RewriteLoopbackBaseURLWithSharedNodeIP(addr); rewritten != "" {
				return rewritten
			}
			if ExternallyUsableBaseURL(addr) {
				return NormalizeBaseURL(addr)
			}
			log.G(context.Background()).Warnf("configured master addr %q is wildcard/loopback and %s is unavailable; falling through", addr, sharedEnvNodeIP)
		}
	}
	if trimmed := strings.TrimSpace(fallback); trimmed != "" {
		if rewritten := RewriteLoopbackBaseURLWithSharedNodeIP(trimmed); rewritten != "" {
			return rewritten
		}
		if ExternallyUsableBaseURL(trimmed) {
			return NormalizeBaseURL(trimmed)
		}
		log.G(context.Background()).Warnf("request-derived download base URL %q is wildcard/loopback and %s is unavailable; falling through to the artifact row", trimmed, sharedEnvNodeIP)
	}
	if artifact != nil {
		if trimmed := strings.TrimSpace(artifact.MasterNodeIP); trimmed != "" {
			if rewritten := RewriteLoopbackBaseURLWithSharedNodeIP(trimmed); rewritten != "" {
				return rewritten
			}
			if ExternallyUsableBaseURL(trimmed) {
				return NormalizeBaseURL(trimmed)
			}
			log.G(context.Background()).Warnf("artifact %s master_node_ip %q is wildcard/loopback and %s is unavailable; no usable download base URL", artifact.ArtifactID, trimmed, sharedEnvNodeIP)
		}
	}
	return ""
}

func artifactRootHostHint() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "127.0.0.1"
	}
	return host
}

func quantityToGi(value string) (int64, error) {
	v := strings.TrimSpace(strings.ToLower(value))
	switch {
	case strings.HasSuffix(v, "gi"):
		return strconv.ParseInt(strings.TrimSuffix(v, "gi"), 10, 64)
	case strings.HasSuffix(v, "g"):
		return strconv.ParseInt(strings.TrimSuffix(v, "g"), 10, 64)
	case strings.HasSuffix(v, "mi"):
		mi, err := strconv.ParseInt(strings.TrimSuffix(v, "mi"), 10, 64)
		if err != nil {
			return 0, err
		}
		if mi%1024 == 0 {
			return mi / 1024, nil
		}
		return mi/1024 + 1, nil
	default:
		return strconv.ParseInt(v, 10, 64)
	}
}

func formatExposedPortsAnnotation(ports []int32) string {
	if len(ports) == 0 {
		return ""
	}
	values := make([]string, 0, len(ports))
	for _, port := range ports {
		values = append(values, strconv.FormatInt(int64(port), 10))
	}
	return strings.Join(values, ":")
}
