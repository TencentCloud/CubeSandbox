// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestValidateSnapshotName(t *testing.T) {
	for _, name := range []string{"snap-x", "tpl-x", " snap-x", "tpl-", "snap-"} {
		if err := validateSnapshotName(name); !errors.Is(err, ErrInvalidSnapshotName) {
			t.Fatalf("validateSnapshotName(%q) = %v, want ErrInvalidSnapshotName", name, err)
		}
	}
	for _, name := range []string{"", "   ", "prod", "Snap-x", "e2e-snap-1", "My Snapshot", "snapshot-1"} {
		if err := validateSnapshotName(name); err != nil {
			t.Fatalf("validateSnapshotName(%q) returned unexpected error: %v", name, err)
		}
	}
}

// TestValidateTemplateAlias exercises the alias format contract used by the
// template-alias feature (#584): the alias must be lowercase alphanumeric and
// hyphens, start with an alphanumeric character, be at most 64 characters,
// and must not collide with the tpl-/snap- ID-prefix namespace. An empty
// alias is valid — it means "no alias requested".
func TestValidateTemplateAlias(t *testing.T) {
	const maxLen = 64
	longAlias := strings.Repeat("a", maxLen+1) // 65 chars — one over the limit

	tests := []struct {
		name      string
		alias     string
		wantValid bool
	}{
		// Valid cases.
		{name: "simple", alias: "my-app", wantValid: true},
		{name: "with-version", alias: "app-v2", wantValid: true},
		{name: "single-char", alias: "a", wantValid: true},
		{name: "alphanumeric", alias: "abc123", wantValid: true},
		{name: "leading-digit", alias: "1", wantValid: true},
		{name: "digit-prefixed", alias: "2nd-app", wantValid: true},
		{name: "max-length-63-chars", alias: strings.Repeat("a", maxLen-1), wantValid: true},
		{name: "max-length-64-chars", alias: strings.Repeat("a", maxLen), wantValid: true},
		{name: "trailing-dash", alias: "myapp-", wantValid: true},
		{name: "empty-means-no-alias", alias: "", wantValid: true},
		{name: "whitespace-only-trims-to-empty", alias: "   ", wantValid: true},

		// Invalid cases.
		{name: "uppercase", alias: "MyApp", wantValid: false},
		{name: "tpl-prefix", alias: "tpl-xxx", wantValid: false},
		{name: "snap-prefix", alias: "snap-xxx", wantValid: false},
		{name: "bare-tpl-prefix", alias: "tpl-", wantValid: false},
		{name: "bare-snap-prefix", alias: "snap-", wantValid: false},
		{name: "too-long-65-chars", alias: longAlias, wantValid: false},
		{name: "underscore", alias: "my_app", wantValid: false},
		{name: "leading-dash", alias: "-myapp", wantValid: false},
		{name: "internal-space", alias: "my app", wantValid: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTemplateAlias(tc.alias)
			if tc.wantValid && err != nil {
				t.Fatalf("validateTemplateAlias(%q) returned unexpected error: %v", tc.alias, err)
			}
			if !tc.wantValid && err == nil {
				t.Fatalf("validateTemplateAlias(%q) returned nil, want an error", tc.alias)
			}
		})
	}
}

// TestNormalizeTemplateImageRequestValidatesHostAliases covers the submit-time
// contract: host aliases are validated and normalized in
// normalizeTemplateImageRequest, so an invalid entry is rejected before any
// build job or BUILDING artifact row exists.
func TestNormalizeTemplateImageRequestValidatesHostAliases(t *testing.T) {
	base := func(aliases []*types.HostAlias) *types.CreateTemplateFromImageReq {
		return &types.CreateTemplateFromImageReq{
			Request:           &types.Request{RequestID: "req-1"},
			SourceImageRef:    "docker.io/library/nginx:latest",
			WritableLayerSize: "20Gi",
			ContainerOverrides: &types.ContainerOverrides{
				HostAliases: aliases,
			},
		}
	}

	t.Run("normalizes", func(t *testing.T) {
		req, err := normalizeTemplateImageRequest(base([]*types.HostAlias{{
			Ip:        " 10.0.0.8 ",
			Hostnames: []string{" registry.internal ", "registry.internal", "git.internal"},
		}}))
		if err != nil {
			t.Fatalf("normalizeTemplateImageRequest failed: %v", err)
		}
		want := []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry.internal", "git.internal"}}}
		if !reflect.DeepEqual(req.ContainerOverrides.HostAliases, want) {
			t.Fatalf("HostAliases=%+v, want %+v", req.ContainerOverrides.HostAliases, want)
		}
	})

	t.Run("keeps caller overrides untouched", func(t *testing.T) {
		original := base([]*types.HostAlias{{Ip: " 10.0.0.8 ", Hostnames: []string{" registry.internal "}}})
		if _, err := normalizeTemplateImageRequest(original); err != nil {
			t.Fatalf("normalizeTemplateImageRequest failed: %v", err)
		}
		if got := original.ContainerOverrides.HostAliases[0].Ip; got != " 10.0.0.8 " {
			t.Fatalf("caller request was mutated: ip=%q", got)
		}
	})

	t.Run("accepts bracketed-free ipv6", func(t *testing.T) {
		req, err := normalizeTemplateImageRequest(base([]*types.HostAlias{{
			Ip:        "2001:db8::1",
			Hostnames: []string{"v6.internal"},
		}}))
		if err != nil {
			t.Fatalf("normalizeTemplateImageRequest failed: %v", err)
		}
		if got := req.ContainerOverrides.HostAliases[0].Ip; got != "2001:db8::1" {
			t.Fatalf("ip=%q", got)
		}
	})

	for _, tc := range []struct {
		name    string
		aliases []*types.HostAlias
	}{
		{name: "invalid ip", aliases: []*types.HostAlias{{Ip: "not-an-ip", Hostnames: []string{"registry.internal"}}}},
		{name: "null entry", aliases: []*types.HostAlias{nil}},
		{name: "empty hostnames", aliases: []*types.HostAlias{{Ip: "10.0.0.8"}}},
		{name: "blank hostname", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"   "}}}},
		{name: "embedded newline", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry.internal\n10.0.0.9 evil.internal"}}}},
		{name: "embedded carriage return", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry.internal\r evil.internal"}}}},
		{name: "other control character", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry\x00.internal"}}}},
		{name: "comment marker", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry.internal #comment"}}}},
		{name: "inner space", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry internal"}}}},
		{name: "inner tab", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry\tinternal"}}}},
		{name: "colon", aliases: []*types.HostAlias{{Ip: "10.0.0.8", Hostnames: []string{"registry:internal"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeTemplateImageRequest(base(tc.aliases)); err == nil {
				t.Fatalf("expected %s to be rejected at submission", tc.name)
			}
		})
	}
}
