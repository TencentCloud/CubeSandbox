// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// TestUnmarshalTemplateImageJobRequestPreservesTemplateID guards against a
// regression where decoding an already-submitted job's RequestJSON snapshot
// silently minted a SECOND, different template_id (via
// normalizeTemplateImageRequest's unconditional regeneration), leaving the
// job's real template_id row (definition + replicas) orphaned while a
// different, freshly generated ID got used downstream instead. See
// remote_build_resume.go's resumeRemoteBuiltTemplateImageJob, which decodes
// the snapshot and must operate on the SAME template_id the job (and its
// replicas) were created under.
func TestUnmarshalTemplateImageJobRequestPreservesTemplateID(t *testing.T) {
	original := &types.CreateTemplateFromImageReq{
		TemplateID:        "tpl-original0000000000000000",
		SourceImageRef:    "docker.io/library/nginx:latest",
		WritableLayerSize: "20Gi",
	}
	payload, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal fail: %v", err)
	}

	got, err := unmarshalTemplateImageJobRequest(string(payload))
	if err != nil {
		t.Fatalf("unmarshalTemplateImageJobRequest failed: %v", err)
	}
	if got.TemplateID != original.TemplateID {
		t.Fatalf("template_id must be preserved across decode: got %q, want %q", got.TemplateID, original.TemplateID)
	}
}

func TestBuildTemplateSpecFingerprintIgnoresRuntimeOverrides(t *testing.T) {
	base := func(overrides *types.ContainerOverrides) *types.CreateTemplateFromImageReq {
		return &types.CreateTemplateFromImageReq{
			SourceImageRef:     "docker.io/library/nginx:latest",
			WritableLayerSize:  "20Gi",
			InstanceType:       "cubebox",
			NetworkType:        "tap",
			ContainerOverrides: overrides,
		}
	}
	const digest = "repo@sha256:aaa"

	fpNil := buildTemplateSpecFingerprint(base(nil), digest)
	cases := []struct {
		name      string
		overrides *types.ContainerOverrides
	}{
		{name: "empty", overrides: &types.ContainerOverrides{}},
		{name: "empty-annotations", overrides: &types.ContainerOverrides{Annotations: map[string]string{}}},
		{name: "annotations", overrides: &types.ContainerOverrides{Annotations: map[string]string{"k": "v"}}},
		{name: "dns", overrides: &types.ContainerOverrides{DnsConfig: &types.DNSConfig{Servers: []string{"8.8.8.8"}}}},
		{name: "host-aliases", overrides: &types.ContainerOverrides{HostAliases: []*types.HostAlias{{
			Ip:        "10.0.0.8",
			Hostnames: []string{"registry.internal"},
		}}}},
		{name: "resources-1c1g", overrides: &types.ContainerOverrides{Resources: &types.Resource{Cpu: "1000m", Mem: "1024Mi"}}},
		{name: "resources-4c8g", overrides: &types.ContainerOverrides{Resources: &types.Resource{Cpu: "4000m", Mem: "8192Mi"}}},
		{name: "sc-empty", overrides: &types.ContainerOverrides{SecurityContext: &types.ContainerSecurityContext{}}},
		{name: "sc-privileged", overrides: &types.ContainerOverrides{SecurityContext: &types.ContainerSecurityContext{Privileged: true}}},
		{name: "sc-no-new-privs", overrides: &types.ContainerOverrides{SecurityContext: &types.ContainerSecurityContext{NoNewPrivs: true}}},
		{name: "sc-readonly-rootfs", overrides: &types.ContainerOverrides{SecurityContext: &types.ContainerSecurityContext{ReadonlyRootfs: true}}},
		{name: "sc-capabilities", overrides: &types.ContainerOverrides{SecurityContext: &types.ContainerSecurityContext{
			Capabilities: &types.Capability{AddCapabilities: []string{"CAP_NET_ADMIN"}},
		}}},
		{
			name: "all-runtime-overrides",
			overrides: &types.ContainerOverrides{
				Resources:    &types.Resource{Cpu: "2000m", Mem: "2048Mi"},
				Command:      []string{"/bin/sh"},
				Args:         []string{"-c", "sleep infinity"},
				WorkingDir:   "/workspace",
				Envs:         []*types.KeyValue{{Key: "FOO", Value: "bar"}},
				Probe:        &types.Probe{TimeoutMs: 30000},
				VolumeMounts: []*cubeboxv1.VolumeMounts{{Name: "data", ContainerPath: "/data"}},
				RLimit:       &types.RLimit{NoFile: 1024},
				SecurityContext: &types.ContainerSecurityContext{
					Privileged:     true,
					NoNewPrivs:     true,
					ReadonlyRootfs: true,
					Capabilities:   &types.Capability{AddCapabilities: []string{"CAP_NET_ADMIN"}},
				},
			},
		},
	}
	for _, tc := range cases {
		if got := buildTemplateSpecFingerprint(base(tc.overrides), digest); got != fpNil {
			t.Fatalf("%s should not affect fingerprint: got=%q want=%q", tc.name, got, fpNil)
		}
	}

	// Other per-template request fields do not change the rootfs.
	perTemplate := []struct {
		name string
		mut  func(*types.CreateTemplateFromImageReq)
	}{
		{"writable-layer-size", func(r *types.CreateTemplateFromImageReq) { r.WritableLayerSize = "50Gi" }},
		{"exposed-ports", func(r *types.CreateTemplateFromImageReq) { r.ExposedPorts = []int32{8080, 9000} }},
		{"instance-type", func(r *types.CreateTemplateFromImageReq) { r.InstanceType = "other" }},
		{"network-type", func(r *types.CreateTemplateFromImageReq) { r.NetworkType = "other" }},
		{"lifecycle", func(r *types.CreateTemplateFromImageReq) {
			r.Lifecycle = &cubeboxv1.TemplateLifecycleCommands{PostStart: []string{"/bin/init"}}
		}},
	}
	for _, tc := range perTemplate {
		req := base(nil)
		tc.mut(req)
		if got := buildTemplateSpecFingerprint(req, digest); got != fpNil {
			t.Fatalf("%s should not affect fingerprint: got=%q want=%q", tc.name, got, fpNil)
		}
	}

	// The resolved template user is stored with the artifact, so every user
	// field must split artifacts but runtime-only fields must not.
	uid1000 := &types.Int64Value{Value: 1000}
	uid0 := &types.Int64Value{Value: 0}
	gid1001 := &types.Int64Value{Value: 1001}
	gid0 := &types.Int64Value{Value: 0}
	userCases := []struct {
		name string
		sc   types.ContainerSecurityContext
	}{
		{name: "run-as-user-1000", sc: types.ContainerSecurityContext{RunAsUser: uid1000}},
		{name: "run-as-user-0", sc: types.ContainerSecurityContext{RunAsUser: uid0}},
		{name: "run-as-username", sc: types.ContainerSecurityContext{RunAsUsername: "sandbox"}},
		{name: "run-as-user-and-group-1001", sc: types.ContainerSecurityContext{RunAsUser: uid1000, RunAsGroup: gid1001}},
		{name: "run-as-user-and-group-0", sc: types.ContainerSecurityContext{RunAsUser: uid1000, RunAsGroup: gid0}},
		{name: "run-as-username-and-group", sc: types.ContainerSecurityContext{RunAsUsername: "sandbox", RunAsGroup: gid1001}},
	}
	seenUserFPs := make(map[string]string, len(userCases))
	for _, tc := range userCases {
		scOnly := tc.sc
		scWithRuntime := tc.sc
		scWithRuntime.Privileged = true
		scWithRuntime.NoNewPrivs = true
		scWithRuntime.ReadonlyRootfs = true
		scWithRuntime.Capabilities = &types.Capability{AddCapabilities: []string{"CAP_NET_BIND_SERVICE"}}

		fpOnly := buildTemplateSpecFingerprint(base(&types.ContainerOverrides{
			SecurityContext: &scOnly,
		}), digest)
		fpExtra := buildTemplateSpecFingerprint(base(&types.ContainerOverrides{
			SecurityContext: &scWithRuntime,
			Envs:            []*types.KeyValue{{Key: "A", Value: "1"}},
			DnsConfig:       &types.DNSConfig{Servers: []string{"8.8.8.8"}},
		}), digest)
		if fpOnly != fpExtra {
			t.Fatalf("%s: runtime overrides and runtime-only SC fields should not alter fingerprint: %q vs %q", tc.name, fpOnly, fpExtra)
		}
		if fpOnly == fpNil {
			t.Fatalf("%s must still affect fingerprint: %q", tc.name, fpOnly)
		}
		if prev, dup := seenUserFPs[fpOnly]; dup {
			t.Fatalf("%s collided with %s on fingerprint %q", tc.name, prev, fpOnly)
		}
		seenUserFPs[fpOnly] = tc.name
	}
}

func assertStructFieldsClassified(t *testing.T, typ reflect.Type, retained, excluded map[string]bool) {
	t.Helper()
	seen := make(map[string]bool, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		seen[name] = true
		if retained[name] == excluded[name] {
			t.Fatalf("%s.%s must be classified in exactly one of retained or excluded", typ, name)
		}
	}
	for name := range retained {
		if !seen[name] {
			t.Fatalf("stale retained field %q no longer exists on %s", name, typ)
		}
	}
	for name := range excluded {
		if !seen[name] {
			t.Fatalf("stale excluded field %q no longer exists on %s", name, typ)
		}
	}
}

// TestFingerprintContainerOverridesClassifiesAllFields forces an explicit
// fingerprint decision when ContainerOverrides gains a field.
func TestFingerprintContainerOverridesClassifiesAllFields(t *testing.T) {
	assertStructFieldsClassified(t, reflect.TypeOf(types.ContainerOverrides{}),
		map[string]bool{"SecurityContext": true},
		map[string]bool{
			"DnsConfig": true, "HostAliases": true, "Annotations": true, "Command": true, "Args": true,
			"WorkingDir": true, "Envs": true, "Resources": true, "Probe": true,
			"VolumeMounts": true, "RLimit": true,
		},
	)
}

// TestFingerprintSecurityContextClassifiesAllFields forces an explicit
// fingerprint decision when ContainerSecurityContext gains a field.
func TestFingerprintSecurityContextClassifiesAllFields(t *testing.T) {
	assertStructFieldsClassified(t, reflect.TypeOf(types.ContainerSecurityContext{}),
		map[string]bool{"RunAsUser": true, "RunAsGroup": true, "RunAsUsername": true},
		map[string]bool{"Privileged": true, "Capabilities": true, "NoNewPrivs": true, "ReadonlyRootfs": true},
	)
}

// TestFingerprintCreateTemplateRequestClassifiesAllFields forces an explicit
// fingerprint decision when a top-level request field is added; influencing
// means it is read by the builder or shapes a hash input.
func TestFingerprintCreateTemplateRequestClassifiesAllFields(t *testing.T) {
	influencing := map[string]bool{
		"SourceImageRef":     true,
		"ContainerOverrides": true,
		"WithCubeCA":         true,
	}
	notInFingerprint := map[string]bool{
		"Request": true, "RegistryUsername": true, "RegistryPassword": true,
		"TemplateID": true, "Alias": true, "InstanceType": true,
		"NetworkType": true, "CubeNetworkConfig": true,
		"WritableLayerSize": true, "ExposedPorts": true,
		"DistributionScope": true, "Qos": true, "Wait": true,
		"Lifecycle": true, "WithCubeCAEnv": true, "EnableIvshmem": true,
		"CgroupMode": true, "Backend": true, "MaxCPU": true, "MaxMemory": true,
	}
	assertStructFieldsClassified(t, reflect.TypeOf(types.CreateTemplateFromImageReq{}), influencing, notInFingerprint)
}
