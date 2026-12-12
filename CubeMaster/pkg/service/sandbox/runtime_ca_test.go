// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"encoding/json"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const runtimeCAAnnotation = `{"CARGO_HTTP_CAINFO":"/bundle","CURL_CA_BUNDLE":"/bundle","NODE_EXTRA_CA_CERTS":"/bundle","REQUESTS_CA_BUNDLE":"/bundle","SSL_CERT_FILE":"/bundle"}`

func TestRuntimeCAEnvdInitPaths(t *testing.T) {
	user := map[string]string{"CURL_CA_BUNDLE": "", "SESSION": "42"}
	for _, tc := range []struct {
		name      string
		ann       map[string]string
		user      map[string]string
		malformed bool
		wantErr   bool
		wantCA    bool
	}{
		{
			name: "snapshot does not call init",
			ann:  map[string]string{constants.CubeAnnotationsAppSnapshotCreate: "true", constants.CubeAnnotationsInjectEnvd: "true"},
			user: user,
		},
		{
			name: "preinstalled is unknown during snapshot",
			ann:  map[string]string{constants.CubeAnnotationsAppSnapshotCreate: "true"},
			user: user,
		},
		{
			name:   "injected restore applies defaults",
			ann:    map[string]string{constants.CubeAnnotationsInjectEnvd: "true", constants.CubeAnnotationComponentEnvdVersion: "0.5.11"},
			user:   user,
			wantCA: true,
		},
		{
			name:   "injected without a detected version retains defaults",
			wantCA: true,
			ann:    map[string]string{constants.CubeAnnotationsInjectEnvd: "true"},
		},
		{
			name:      "injected without a version rejects a bad annotation",
			wantErr:   true,
			ann:       map[string]string{constants.CubeAnnotationsInjectEnvd: "true"},
			user:      user,
			malformed: true,
		},
		{
			name:   "rootfs-only restore reloads defaults when envd was detected",
			ann:    map[string]string{constants.CubeAnnotationsInjectEnvd: "true", constants.CubeAnnotationComponentEnvdVersion: "0.5.11", constants.CubeAnnotationRestoreRootfsOnly: "true"},
			user:   user,
			wantCA: true,
		},
		{
			name:   "preinstalled create loads defaults",
			ann:    map[string]string{constants.CubeAnnotationComponentEnvdVersion: "0.5.11"},
			user:   user,
			wantCA: true,
		},
		{
			name:      "preinstalled rejects a bad annotation",
			ann:       map[string]string{constants.CubeAnnotationComponentEnvdVersion: "0.5.11"},
			malformed: true,
			wantErr:   true,
		},
		{
			name: "no envd passes user envs through",
			user: user,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &types.CreateCubeSandboxReq{
				Annotations:       map[string]string{},
				CreateTimeEnvVars: tc.user,
			}
			for key, value := range tc.ann {
				req.Annotations[key] = value
			}
			if tc.malformed {
				req.Annotations[constants.CubeAnnotationRuntimeCAEnv] = "{"
			} else if len(tc.ann) > 0 || tc.name == "no envd passes user envs through" {
				req.Annotations[constants.CubeAnnotationRuntimeCAEnv] = runtimeCAAnnotation
			}
			before := len(req.CreateTimeEnvVars)
			envs, err := envdInitEnvVars(req)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(req.CreateTimeEnvVars) != before {
				t.Fatal("mutated caller environment")
			}
			out := map[string]string{}
			if err := setCreateTimeEnvVarsAnnotation(out, envs); err != nil {
				t.Fatal(err)
			}
			raw := out[constants.CubeAnnotationCreateTimeEnvVars]
			if raw == "" {
				if tc.wantCA || tc.user != nil {
					t.Fatal("missing create-time env")
				}
				return
			}
			var got map[string]string
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			if tc.user != nil {
				if got["CURL_CA_BUNDLE"] != "" || got["SESSION"] != "42" {
					t.Fatalf("explicit create values lost: %v", got)
				}
			}
			if value, ok := got["SSL_CERT_FILE"]; ok != tc.wantCA || (ok && value != "/bundle") {
				t.Fatalf("CA default=%v wantCA=%v env=%v", value, tc.wantCA, got)
			}
			wantLen := len(defaultRuntimeCACount())
			if tc.user != nil {
				wantLen++
			}
			if tc.wantCA && len(got) != wantLen {
				t.Fatalf("merged env=%v", got)
			}
		})
	}
}

func defaultRuntimeCACount() map[string]struct{} {
	return map[string]struct{}{
		"NODE_EXTRA_CA_CERTS": {},
		"SSL_CERT_FILE":       {},
		"REQUESTS_CA_BUNDLE":  {},
		"CURL_CA_BUNDLE":      {},
		"CARGO_HTTP_CAINFO":   {},
	}
}

func TestRejectUserRuntimeCAAnnotations(t *testing.T) {
	ensureSandboxTestConfig(t)
	if !rejectUserCubeMasterAnnotation(constants.CubeAnnotationRuntimeCAEnv) ||
		!rejectUserCubeMasterAnnotation(constants.CubeAnnotationCreateTimeEnvVars) {
		t.Fatal("runtime CA annotations must not be user-settable")
	}
	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationsInjectEnvd:          "true",
			constants.CubeAnnotationComponentEnvdVersion: "0.5.11",
			constants.CubeAnnotationRuntimeCAEnv:         runtimeCAAnnotation,
			constants.CubeAnnotationCreateTimeEnvVars:    `{"FORGED":"1"}`,
		},
		CreateTimeEnvVars: map[string]string{"SESSION": "42"},
	}
	StripUntrustedRuntimeCAAnnotations(req)
	out := &cubebox.RunCubeSandboxRequest{}
	if err := checkAndGetAnnotation(req, out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out.Annotations[constants.CubeAnnotationRuntimeCAEnv]; ok {
		t.Fatal("forwarded user runtime CA annotation")
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out.Annotations[constants.CubeAnnotationCreateTimeEnvVars]), &got); err != nil {
		t.Fatal(err)
	}
	if got["FORGED"] != "" || got["SESSION"] != "42" || len(got) != 1 {
		t.Fatalf("create-time env=%v", got)
	}
	bare := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		constants.CubeAnnotationComponentEnvdVersion: "0.5.11",
		constants.CubeAnnotationCreateTimeEnvVars:    `{"FORGED":"1"}`,
		constants.CubeAnnotationRuntimeCAEnv:         runtimeCAAnnotation,
	}}
	StripUntrustedRuntimeCAAnnotations(bare)
	bareOut := &cubebox.RunCubeSandboxRequest{}
	if err := checkAndGetAnnotation(bare, bareOut); err != nil {
		t.Fatal(err)
	}
	if _, ok := bareOut.Annotations[constants.CubeAnnotationCreateTimeEnvVars]; ok {
		t.Fatal("forged create_time_env_vars was forwarded")
	}
	if _, ok := bareOut.Annotations[constants.CubeAnnotationRuntimeCAEnv]; ok {
		t.Fatal("forged runtime CA annotation was forwarded")
	}
}
