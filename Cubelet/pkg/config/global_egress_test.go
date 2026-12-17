// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func TestGlobalEgressAppliedStatusAndErrorPreservation(t *testing.T) {
	ResetGlobalEgressAppliedStatus()
	t.Cleanup(ResetGlobalEgressAppliedStatus)

	if st := GetGlobalEgressAppliedStatus(); st.AppliedRevision != 0 || st.LastError != "" {
		t.Fatalf("expected zero status initially, got %+v", st)
	}
	if GlobalEgressReadiness("") != nil || !errors.Is(GlobalEgressReadiness("policy.json"), ErrGlobalEgressNotReady) {
		t.Fatal("only nodes configured to load a policy should wait at startup")
	}

	SetGlobalEgressAppliedStatus(GlobalEgressAppliedStatus{
		AppliedRevision: 5,
		DenyEnabled:     true,
		DenyCount:       16,
		AllowCount:      2,
	})
	RecordGlobalEgressError(errors.New("parse failed"))

	st := GetGlobalEgressAppliedStatus()
	if GlobalEgressReadiness("policy.json") != nil || st.AppliedRevision != 5 || !st.DenyEnabled || st.DenyCount != 16 || st.AllowCount != 2 || st.LastError != "parse failed" {
		t.Fatalf("unexpected status after error: %+v", st)
	}

	// Next successful apply clears LastError and updates revision.
	SetGlobalEgressAppliedStatus(GlobalEgressAppliedStatus{
		AppliedRevision: 6,
		DenyEnabled:     false,
		DenyCount:       0,
		AllowCount:      0,
	})
	st = GetGlobalEgressAppliedStatus()
	if st.AppliedRevision != 6 || st.DenyEnabled || st.DenyCount != 0 || st.AllowCount != 0 || st.LastError != "" {
		t.Fatalf("unexpected status after recovery: %+v", st)
	}
}

func TestGlobalEgressDenyEnabledReload(t *testing.T) {
	prev := cfg.Swap(nil)
	t.Cleanup(func() { cfg.Store(prev) })

	if GetGlobalEgressDenyEnabled() {
		t.Fatal("expected false when config is nil")
	}
	l := &listener{}
	l.OnEvent(&Config{Common: &CommonConf{GlobalEgressDenyEnabled: true}})
	if !GetGlobalEgressDenyEnabled() {
		t.Fatal("expected true when configured")
	}
	l.OnEvent(&Config{Common: &CommonConf{DefaultDNSServers: []string{"invalid"}}})
	if !GetGlobalEgressDenyEnabled() {
		t.Fatal("invalid reload must preserve the last valid switch")
	}
	l.OnEvent(&Config{})
	if GetGlobalEgressDenyEnabled() {
		t.Fatal("removing the switch must restore the false default")
	}
}

func TestGetGlobalEgressPolicyPath(t *testing.T) {
	prev := dynamicConfPath
	dynamicConfPath = "/etc/cubelet/dynamicconf/conf.yaml"
	t.Cleanup(func() {
		dynamicConfPath = prev
	})

	want := filepath.Join("/etc/cubelet/dynamicconf", globalegress.PolicyFileName)
	if got := GetGlobalEgressPolicyPath(); got != want {
		t.Fatalf("GetGlobalEgressPolicyPath() = %q, want %q", got, want)
	}
}

func TestOperatorAllowlistValidation(t *testing.T) {
	for _, s := range []string{"invalid", "api.example.com", "10.0.0.1", "::1/128", "::ffff:10.0.0.0/104", "10.0.0.0/99"} {
		if validate(&Config{Common: &CommonConf{OperatorAllowOut: []string{s}}}) == nil {
			t.Errorf("accepted %q", s)
		}
	}
	c, err := preHandle(&Config{Common: &CommonConf{OperatorAllowOut: []string{" 10.204.0.10/32 ", "", "10.20.0.0/24"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = validate(c); err != nil {
		t.Fatal(err)
	}
	if len(c.Common.OperatorAllowOut) != 2 {
		t.Fatal(c.Common.OperatorAllowOut)
	}
}
