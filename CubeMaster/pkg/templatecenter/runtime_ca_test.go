// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestRuntimeCAFingerprintIgnoresLifecycleAndEnvOptOut(t *testing.T) {
	hookA := &cubeboxv1.TemplateLifecycleCommands{PreStop: []string{"/bin/flush-a"}}
	hookB := &cubeboxv1.TemplateLifecycleCommands{PreStop: []string{"/bin/flush-b"}}
	if buildTemplateSpecFingerprintWithCA(&types.CreateTemplateFromImageReq{Lifecycle: hookA}, "image", "ca") !=
		buildTemplateSpecFingerprintWithCA(&types.CreateTemplateFromImageReq{Lifecycle: hookB}, "image", "ca") {
		t.Fatal("lifecycle hooks are per template and must not split the CA-baked artifact identity")
	}

	no := false
	if buildTemplateSpecFingerprintWithCA(&types.CreateTemplateFromImageReq{Lifecycle: hookA}, "image", "ca") !=
		buildTemplateSpecFingerprintWithCA(&types.CreateTemplateFromImageReq{Lifecycle: hookA, WithCubeCAEnv: &no}, "image", "ca") {
		t.Fatal("env opt-out changed the CA-baked artifact identity")
	}
}

func TestRuntimeCAEnvironmentPrecedenceAndOptOut(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name        string
		ca, env     *bool
		baked       bool
		path        string
		certPath    string
		wantDefault bool
	}{
		{"defaults", nil, nil, true, "/etc/ssl/certs/ca-certificates.crt", "/etc/cube/ca/cube-egress-ca.pem", true},
		{"RHEL", nil, nil, true, "/etc/pki/tls/certs/ca-bundle.crt", "/etc/cube/ca/cube-egress-ca.pem", true},
		{"legacy artifact without cert path", nil, nil, true, "/bundle", "", true},
		{"bake disabled", &no, nil, true, "/bundle", "/cert", false},
		{"env disabled", nil, &no, true, "/bundle", "/cert", false},
		{"unbaked", nil, nil, false, "/bundle", "/cert", false},
		{"legacy artifact", nil, nil, true, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &types.CreateTemplateFromImageReq{
				Request: &types.Request{RequestID: "ca-env"}, TemplateID: "ca-template",
				WritableLayerSize: "1Gi", InstanceType: "cubebox", NetworkType: "tap",
				WithCubeCA: tc.ca, WithCubeCAEnv: tc.env,
				ContainerOverrides: &types.ContainerOverrides{Envs: []*types.KeyValue{
					{Key: "REQUESTS_CA_BUNDLE", Value: "/explicit/template.pem"},
					{Key: "CURL_CA_BUNDLE", Value: ""},
				}},
			}
			artifact := &models.RootfsArtifact{ArtifactID: "ca-artifact", CubeEgressCABaked: tc.baked}
			cfg := DockerImageConfig{CubeEgressCABundlePath: tc.path, CubeEgressCACertPath: tc.certPath, Env: []string{
				"PATH=/usr/bin", "NODE_EXTRA_CA_CERTS=/explicit/image.pem", "REQUESTS_CA_BUNDLE=/image.pem",
			}}
			got, err := generateTemplateCreateRequest(context.Background(), req, artifact, cfg, "http://master.example")
			if err != nil {
				t.Fatal(err)
			}
			env := map[string]string{}
			for _, kv := range got.Containers[0].Envs {
				env[kv.Key] = kv.Value
			}
			if env["PATH"] != "/usr/bin" || env["NODE_EXTRA_CA_CERTS"] != "/explicit/image.pem" || env["REQUESTS_CA_BUNDLE"] != "/explicit/template.pem" {
				t.Fatalf("explicit values lost: %v", env)
			}
			if v, ok := env["CURL_CA_BUNDLE"]; !ok || v != "" {
				t.Fatalf("explicit empty value lost: %v", env)
			}
			v, ok := env["SSL_CERT_FILE"]
			if ok != tc.wantDefault || (ok && v != tc.path) {
				t.Fatalf("unexpected default: %v", env)
			}
			v, ok = env["CUBE_EGRESS_CA_CERT"]
			wantCert := tc.wantDefault && tc.certPath != ""
			if ok != wantCert || (ok && v != tc.certPath) {
				t.Fatalf("unexpected CUBE_EGRESS_CA_CERT default: %v", env)
			}
			raw, hasDefaults := got.Annotations[constants.CubeAnnotationRuntimeCAEnv]
			if hasDefaults != tc.wantDefault {
				t.Fatalf("unexpected envd defaults: %s", raw)
			}
			if hasDefaults {
				var defaults map[string]string
				if err := json.Unmarshal([]byte(raw), &defaults); err != nil {
					t.Fatal(err)
				}
				wantCount := 5
				if tc.certPath != "" {
					wantCount = 6
				}
				if len(defaults) != wantCount {
					t.Fatalf("envd must receive only CA defaults: %v", defaults)
				}
				for key, value := range defaults {
					if value != env[key] {
						t.Fatalf("envd and application differ for %s", key)
					}
				}
			}
		})
	}
}

func TestRuntimeCAEnvOptOutSurvivesJob(t *testing.T) {
	no := false
	req := &types.CreateTemplateFromImageReq{
		Request: &types.Request{RequestID: "ca"}, SourceImageRef: "python:3.12",
		WritableLayerSize: "1Gi", WithCubeCAEnv: &no,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := unmarshalTemplateImageJobRequest(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if stored.WithCubeCAEnv == nil || *stored.WithCubeCAEnv {
		t.Fatal("opt-out lost")
	}
	got, err := generateTemplateCreateRequest(context.Background(), stored,
		&models.RootfsArtifact{ArtifactID: "ca", CubeEgressCABaked: true},
		DockerImageConfig{CubeEgressCABundlePath: "/bundle", Env: []string{"PATH=/usr/bin"}}, "http://master.example")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Annotations[constants.CubeAnnotationRuntimeCAEnv]; ok {
		t.Fatal("opt-out still injected runtime CA defaults")
	}
	for _, kv := range got.Containers[0].Envs {
		switch kv.Key {
		case "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "CARGO_HTTP_CAINFO", "CUBE_EGRESS_CA_CERT":
			t.Fatalf("opt-out injected %s", kv.Key)
		}
	}
}

func TestRuntimeCATrustVersion(t *testing.T) {
	if got := runtimeCATrustVersion("ca"); got != "1" {
		t.Fatalf("trust version=%q, want 1", got)
	}
	if got := runtimeCATrustVersion(""); got != "" {
		t.Fatalf("trust version=%q, want empty without a CA fingerprint", got)
	}
}

func TestRuntimeCAMetadataSurvivesImageConfigDecodeAndPersistence(t *testing.T) {
	for _, payload := range []string{
		`{"Env":["A=1"],"_cube_egress_ca_bundle_path":"/bundle"}`,
		`{"Env":["A=1"],"_cube_egress_ca_bundle_path":"/bundle","_cube_egress_ca_cert_path":"/cert"}`,
		`{"config":{"Env":["A=1"]},"_cube_egress_ca_bundle_path":"/bundle"}`,
		`{"Config":{"Env":["A=1"]},"_cube_egress_ca_bundle_path":"/bundle"}`,
	} {
		wantCert := "/cert"
		if !strings.Contains(payload, "_cube_egress_ca_cert_path") {
			wantCert = ""
		}
		cfg, err := decodeImageConfigJSON(payload)
		if err != nil || cfg.CubeEgressCABundlePath != "/bundle" || cfg.CubeEgressCACertPath != wantCert || len(cfg.Env) != 1 {
			t.Fatalf("decoded=%+v err=%v", cfg, err)
		}
		stored, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		reused, err := decodeImageConfigJSON(string(stored))
		if err != nil || reused.CubeEgressCABundlePath != "/bundle" || reused.CubeEgressCACertPath != wantCert {
			t.Fatalf("reuse lost metadata: %+v %v", reused, err)
		}
	}
}

func TestRuntimeCAFingerprintSeparatesLegacyAndOptOut(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{SourceImageRef: "image", WritableLayerSize: "1Gi"}
	baked := buildTemplateSpecFingerprintWithCA(req, "digest", "ca")
	no := false
	req.WithCubeCAEnv = &no
	if got := buildTemplateSpecFingerprintWithCA(req, "digest", "ca"); got != baked {
		t.Fatal("env opt-out must keep the CA-baked artifact identity")
	}
	legacy := buildTemplateSpecFingerprintWithCA(req, "digest", "")
	if baked == legacy {
		t.Fatal("CA bake reused an artifact that does not record a bundle path")
	}
	req.WithCubeCAEnv = nil
	if got := buildTemplateSpecFingerprintWithCA(req, "digest", ""); got != legacy {
		t.Fatal("env option should not affect artifacts when CA baking is disabled")
	}
}
