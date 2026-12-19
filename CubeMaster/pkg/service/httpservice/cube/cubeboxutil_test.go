// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

func TestMergeEgressRulesPrependsRequestRulesAndKeepsSameNamedTemplateRules(t *testing.T) {
	templateRules := []*types.EgressRule{
		{
			Name: "shared",
			Match: &types.EgressRuleMatch{
				Host: strPtr("template.example.com"),
			},
			Action: &types.EgressRuleAction{Allow: false},
		},
		{
			Name: "template-only",
			Match: &types.EgressRuleMatch{
				Host: strPtr("template-only.example.com"),
			},
			Action: &types.EgressRuleAction{Allow: true},
		},
	}
	requestRules := []*types.EgressRule{
		{
			Name: "shared",
			Match: &types.EgressRuleMatch{
				Host: strPtr("request.example.com"),
			},
			Action: &types.EgressRuleAction{Allow: true},
		},
		{
			Name: "request-only",
			Match: &types.EgressRuleMatch{
				Host: strPtr("request-only.example.com"),
			},
			Action: &types.EgressRuleAction{Allow: false},
		},
	}

	got := mergeEgressRules(templateRules, requestRules)
	if len(got) != 4 {
		t.Fatalf("expected 4 merged rules, got %d", len(got))
	}
	if got[0].Name != "shared" || got[1].Name != "request-only" || got[2].Name != "shared" || got[3].Name != "template-only" {
		t.Fatalf("unexpected merged rule order: %#v", []string{got[0].Name, got[1].Name, got[2].Name, got[3].Name})
	}
	if got[0] == requestRules[0] || got[1] == requestRules[1] || got[2] == templateRules[0] || got[3] == templateRules[1] {
		t.Fatal("expected merged rules to be cloned, got shared pointers")
	}
	if got[0].Match == nil || got[0].Match.Host == nil || *got[0].Match.Host != "request.example.com" {
		t.Fatalf("expected request rule to stay first for shared name, got %+v", got[0])
	}
	if got[2].Match == nil || got[2].Match.Host == nil || *got[2].Match.Host != "template.example.com" {
		t.Fatalf("expected template rule with shared name to remain after request rules, got %+v", got[2])
	}
}

func TestMergeEgressRulesPrependsRequestRulesWithoutNameConflict(t *testing.T) {
	templateRules := []*types.EgressRule{
		{Name: "template-a", Action: &types.EgressRuleAction{Allow: true}},
		{Name: "template-b", Action: &types.EgressRuleAction{Allow: false}},
	}
	requestRules := []*types.EgressRule{
		{Name: "request-a", Action: &types.EgressRuleAction{Allow: true}},
		{Name: "request-b", Action: &types.EgressRuleAction{Allow: false}},
	}

	got := mergeEgressRules(templateRules, requestRules)
	if len(got) != 4 {
		t.Fatalf("expected 4 merged rules, got %d", len(got))
	}
	gotNames := []string{got[0].Name, got[1].Name, got[2].Name, got[3].Name}
	wantNames := []string{"request-a", "request-b", "template-a", "template-b"}
	for i := range wantNames {
		if gotNames[i] != wantNames[i] {
			t.Fatalf("unexpected merged rule order: got=%v want=%v", gotNames, wantNames)
		}
	}
	if got[0] == requestRules[0] || got[1] == requestRules[1] || got[2] == templateRules[0] || got[3] == templateRules[1] {
		t.Fatal("expected merged rules to be cloned, got shared pointers")
	}
}

func TestMergeEgressRulesHandlesEmptySides(t *testing.T) {
	templateRules := []*types.EgressRule{
		{Name: "template-a", Match: &types.EgressRuleMatch{Host: strPtr("template.example.com")}},
	}
	requestRules := []*types.EgressRule{
		{Name: "request-a", Match: &types.EgressRuleMatch{Host: strPtr("request.example.com")}},
	}

	gotTemplateOnly := mergeEgressRules(templateRules, nil)
	if len(gotTemplateOnly) != 1 || gotTemplateOnly[0].Name != "template-a" {
		t.Fatalf("unexpected template-only merge result: %+v", gotTemplateOnly)
	}
	if gotTemplateOnly[0] == templateRules[0] {
		t.Fatal("expected template-only merge to clone rules")
	}

	gotRequestOnly := mergeEgressRules(nil, requestRules)
	if len(gotRequestOnly) != 1 || gotRequestOnly[0].Name != "request-a" {
		t.Fatalf("unexpected request-only merge result: %+v", gotRequestOnly)
	}
	if gotRequestOnly[0] == requestRules[0] {
		t.Fatal("expected request-only merge to clone rules")
	}
}

func TestMergeEgressRulesSkipsNilEntries(t *testing.T) {
	templateRules := []*types.EgressRule{
		nil,
		{Name: "template-a", Action: &types.EgressRuleAction{Allow: true}},
	}
	requestRules := []*types.EgressRule{
		nil,
		{Name: "request-a", Action: &types.EgressRuleAction{Allow: false}},
	}

	got := mergeEgressRules(templateRules, requestRules)
	if len(got) != 2 {
		t.Fatalf("expected nil entries to be skipped, got %d merged rules", len(got))
	}
	if got[0].Name != "request-a" || got[1].Name != "template-a" {
		t.Fatalf("unexpected merged rule order with nil entries: %#v", []string{got[0].Name, got[1].Name})
	}
}

func TestApplyTemplateNetworkRulesPreserveIPPolicy(t *testing.T) {
	off, on := false, true
	for _, tt := range []struct {
		name       string
		template   *types.CubeNetworkConfig
		override   *bool
		wantAccess *bool
	}{
		{"no template policy", nil, nil, nil},
		{"open template", &types.CubeNetworkConfig{AllowInternetAccess: &on}, nil, &on},
		{"inherit disabled access", &types.CubeNetworkConfig{AllowInternetAccess: &off}, nil, &off},
		{"override disabled access", &types.CubeNetworkConfig{AllowInternetAccess: &off}, &on, &on},
		{"inherit deny CIDR", &types.CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}}, &on, &on},
	} {
		t.Run(tt.name, func(t *testing.T) {
			template := &types.CreateCubeSandboxReq{CubeNetworkConfig: tt.template}
			request := &types.CreateCubeSandboxReq{CubeNetworkConfig: &types.CubeNetworkConfig{
				AllowInternetAccess: tt.override,
				Rules:               []*types.EgressRule{{Name: "request"}},
			}}
			if err := applyTemplateNetwork(template, request); err != nil {
				t.Fatal(err)
			}
			var wantDeny []string
			if tt.template != nil {
				wantDeny = tt.template.DenyOut
			}
			got := request.CubeNetworkConfig
			if !reflect.DeepEqual(got.AllowInternetAccess, tt.wantAccess) || !reflect.DeepEqual(got.DenyOut, wantDeny) {
				t.Fatalf("unexpected effective IP policy: %+v", got)
			}
		})
	}
}

func TestApplyTemplateNetworkValidatesEffectivePolicy(t *testing.T) {
	off, on, port := false, true, 8443
	template := &types.CreateCubeSandboxReq{CubeNetworkConfig: &types.CubeNetworkConfig{
		AllowInternetAccess: &off,
		AllowOut:            []string{"*.example.com:8443:https"},
		Rules:               []*types.EgressRule{{Name: "template"}},
	}}
	request := &types.CreateCubeSandboxReq{CubeNetworkConfig: &types.CubeNetworkConfig{
		Rules: []*types.EgressRule{{Name: "request", Match: &types.EgressRuleMatch{
			Host: strPtr("api.example.com"), Scheme: strPtr("http"), Port: &port,
		}}},
	}}
	if err := applyTemplateNetwork(template, request); err == nil || !strings.Contains(err.Error(), "conflicting L7 schemes") {
		t.Fatalf("expected inherited port conflict, got %v", err)
	}
	request.CubeNetworkConfig.Rules[0].Match.Scheme = strPtr("https")
	template.CubeNetworkConfig.Rules[0].Match = &types.EgressRuleMatch{
		Host: strPtr("198.51.100.1/32:443"), Scheme: strPtr("https"),
	}
	if err := applyTemplateNetwork(template, request); err == nil || !strings.Contains(err.Error(), "match.host") {
		t.Fatalf("expected inherited HTTPS IP host to be rejected, got %v", err)
	}
	template.CubeNetworkConfig.Rules[0].Match = &types.EgressRuleMatch{SNI: strPtr("*.example.com")}
	request.CubeNetworkConfig.AllowInternetAccess = &on
	if err := applyTemplateNetwork(template, request); err == nil || !strings.Contains(err.Error(), "deny_out") {
		t.Fatalf("expected loss of deny-all to be rejected, got %v", err)
	}
	request.CubeNetworkConfig.AllowInternetAccess = nil
	request.CubeNetworkConfig.Rules[0].Name = "template"
	if err := applyTemplateNetwork(template, request); err == nil || !strings.Contains(err.Error(), "name duplicates") {
		t.Fatalf("expected duplicate name after merge, got %v", err)
	}
	if len(request.CubeNetworkConfig.Rules) != 1 {
		t.Fatal("invalid merge changed the request")
	}
	request.CubeNetworkConfig.Rules[0].Name = "request"
	if err := applyTemplateNetwork(template, request); err != nil {
		t.Fatalf("same-scheme overlap with inherited deny-all: %v", err)
	}
	if rules := request.CubeNetworkConfig.Rules; len(rules) != 2 || rules[0].Name != "request" || rules[1].Name != "template" {
		t.Fatalf("unexpected rule order: %+v", rules)
	}
}

func TestMergeCubeNetworkConfigsMergesRulesWithoutAliasingTemplate(t *testing.T) {
	templateAllow := false
	requestAllow := true
	templateMask := "template.example.com"
	requestMask := "localhost:${PORT}"
	templateCfg := &types.CubeNetworkConfig{
		AllowInternetAccess: &templateAllow,
		MaskRequestHost:     &templateMask,
		AllowOut:            []string{"10.0.0.0/8"},
		DenyOut:             []string{"192.168.0.0/16"},
		Rules: []*types.EgressRule{
			{Name: "template-only", Match: &types.EgressRuleMatch{Host: strPtr("template.example.com")}},
		},
	}
	requestCfg := &types.CubeNetworkConfig{
		AllowInternetAccess: &requestAllow,
		MaskRequestHost:     &requestMask,
		AllowOut:            []string{"172.16.0.0/12"},
		DenyOut:             []string{"100.64.0.0/10"},
		Rules: []*types.EgressRule{
			{Name: "request-only", Match: &types.EgressRuleMatch{Host: strPtr("request.example.com")}},
		},
	}

	got := mergeCubeNetworkConfigs(templateCfg, requestCfg)
	if got == nil {
		t.Fatal("expected merged config, got nil")
	}
	if got.AllowInternetAccess == nil || !*got.AllowInternetAccess {
		t.Fatalf("expected request allowInternetAccess override, got %+v", got.AllowInternetAccess)
	}
	if got.MaskRequestHost == nil || *got.MaskRequestHost != requestMask {
		t.Fatalf("expected request maskRequestHost override, got %+v", got.MaskRequestHost)
	}
	if got.MaskRequestHost == requestCfg.MaskRequestHost {
		t.Fatal("expected maskRequestHost to be cloned, got shared pointer")
	}
	if len(got.AllowOut) != 2 || got.AllowOut[0] != "10.0.0.0/8" || got.AllowOut[1] != "172.16.0.0/12" {
		t.Fatalf("unexpected merged allowOut: %#v", got.AllowOut)
	}
	if len(got.DenyOut) != 2 || got.DenyOut[0] != "192.168.0.0/16" || got.DenyOut[1] != "100.64.0.0/10" {
		t.Fatalf("unexpected merged denyOut: %#v", got.DenyOut)
	}
	if len(got.Rules) != 2 || got.Rules[0].Name != "request-only" || got.Rules[1].Name != "template-only" {
		t.Fatalf("unexpected merged rules: %#v", []string{got.Rules[0].Name, got.Rules[1].Name})
	}
	if got.Rules[0] == requestCfg.Rules[0] || got.Rules[1] == templateCfg.Rules[0] {
		t.Fatal("expected merged rules to be cloned, got shared pointers")
	}
}

func TestMergeCubeNetworkConfigsClonesTemplateRulesWhenRequestRulesEmpty(t *testing.T) {
	templateAllow := false
	requestAllow := true
	templateMask := "localhost:${PORT}"
	templateCfg := &types.CubeNetworkConfig{
		AllowInternetAccess: &templateAllow,
		MaskRequestHost:     &templateMask,
		Rules: []*types.EgressRule{
			{Name: "template-only", Match: &types.EgressRuleMatch{Host: strPtr("template.example.com")}},
		},
	}
	requestCfg := &types.CubeNetworkConfig{
		AllowInternetAccess: &requestAllow,
	}

	got := mergeCubeNetworkConfigs(templateCfg, requestCfg)
	if got == nil {
		t.Fatal("expected merged config, got nil")
	}
	if got.AllowInternetAccess == nil || !*got.AllowInternetAccess {
		t.Fatalf("expected request allowInternetAccess override, got %+v", got.AllowInternetAccess)
	}
	if len(got.Rules) != 1 || got.Rules[0].Name != "template-only" {
		t.Fatalf("unexpected merged rules: %#v", got.Rules)
	}
	if got.Rules[0] == templateCfg.Rules[0] {
		t.Fatal("expected template rules to be cloned when request has no rules")
	}
	if got.MaskRequestHost == nil || *got.MaskRequestHost != templateMask {
		t.Fatalf("expected template maskRequestHost to be inherited, got %+v", got.MaskRequestHost)
	}
	if got.MaskRequestHost == templateCfg.MaskRequestHost {
		t.Fatal("expected inherited maskRequestHost to be cloned")
	}
}

func strPtr(s string) *string {
	return &s
}

func TestApplyTemplateToContainerSecurityContext(t *testing.T) {
	privileged := func() *types.ContainerSecurityContext {
		return &types.ContainerSecurityContext{
			Privileged:   true,
			Capabilities: &types.Capability{AddCapabilities: []string{"SYS_ADMIN"}},
		}
	}
	tests := []struct {
		name     string
		template *types.ContainerSecurityContext
		request  *types.ContainerSecurityContext
		want     *types.ContainerSecurityContext
	}{
		{
			name:     "request omitted inherits template",
			template: privileged(),
			want:     privileged(),
		},
		{
			name:     "full request replaces template",
			template: privileged(),
			request: &types.ContainerSecurityContext{
				NoNewPrivs:     true,
				ReadonlyRootfs: true,
				Capabilities:   &types.Capability{DropCapabilities: []string{"ALL"}},
			},
			want: &types.ContainerSecurityContext{
				NoNewPrivs:     true,
				ReadonlyRootfs: true,
				Capabilities:   &types.Capability{DropCapabilities: []string{"ALL"}},
			},
		},
		{
			name:     "partial request replaces template as a whole",
			template: privileged(),
			request:  &types.ContainerSecurityContext{RunAsUser: &types.Int64Value{Value: 1000}},
			want:     &types.ContainerSecurityContext{RunAsUser: &types.Int64Value{Value: 1000}},
		},
		{
			name:     "empty request replaces template",
			template: privileged(),
			request:  &types.ContainerSecurityContext{},
			want:     &types.ContainerSecurityContext{},
		},
		{
			name:    "template without security context keeps request",
			request: &types.ContainerSecurityContext{NoNewPrivs: true},
			want:    &types.ContainerSecurityContext{NoNewPrivs: true},
		},
		{
			name: "neither side sets security context",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			templateCtr := &types.Container{Name: "cubebox-default", SecurityContext: tt.template}
			ctr := &types.Container{Name: "cubebox-default", SecurityContext: tt.request}
			if err := applyTemplateToContainer(ctr, templateCtr, 0); err != nil {
				t.Fatalf("applyTemplateToContainer: %v", err)
			}
			if !reflect.DeepEqual(ctr.SecurityContext, tt.want) {
				t.Fatalf("security context = %+v, want %+v", ctr.SecurityContext, tt.want)
			}
		})
	}
}

func TestDealCubeboxCreateReqWithTemplateRejectsUnsupportedRootfsSize(t *testing.T) {
	t.Run("non-cubebox instance type", func(t *testing.T) {
		req := &types.CreateCubeSandboxReq{
			InstanceType: "other",
			RootfsSize:   "20Gi",
		}
		err := dealCubeboxCreateReqWithTemplate(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "TemplateCenter") {
			t.Fatalf("expected TemplateCenter rejection error, got %v", err)
		}
	})

	t.Run("EnableAGSColdStartSwitch without templateID", func(t *testing.T) {
		cfg := config.GetConfig()
		orig := cfg.Common.EnableAGSColdStartSwitch
		cfg.Common.EnableAGSColdStartSwitch = true
		defer func() { cfg.Common.EnableAGSColdStartSwitch = orig }()

		req := &types.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			RootfsSize:   "20Gi",
		}
		err := dealCubeboxCreateReqWithTemplate(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "TemplateCenter") {
			t.Fatalf("expected TemplateCenter rejection error, got %v", err)
		}
	})

	t.Run("local config non-v2 path", func(t *testing.T) {
		req := &types.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "legacy-tpl",
				constants.CubeAnnotationAppSnapshotVersion:    "v1",
			},
			RootfsSize: "20Gi",
		}
		err := dealCubeboxCreateReqWithTemplate(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "TemplateCenter") {
			t.Fatalf("expected TemplateCenter rejection error, got %v", err)
		}
	})

	t.Run("v2 path fails fast on invalid rootfsSize before template lookup", func(t *testing.T) {
		req := &types.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "tpl-never-queried",
				constants.CubeAnnotationAppSnapshotVersion:    templatecenter.DefaultTemplateVersion,
			},
			RootfsSize: "2Pi",
		}
		err := dealCubeboxCreateReqWithTemplate(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "1Pi") {
			t.Fatalf("expected fail-fast ParseRootfsSize error (>1Pi), got %v", err)
		}
	})
}
