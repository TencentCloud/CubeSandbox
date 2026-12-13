// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func TestOperatorAllowlistPortScopedValidation(t *testing.T) {
	valid := []string{
		"10.204.0.10/32",
		"10.20.0.0/24",
		"0.0.0.0/0", // legacy IPv4 CIDR preserved for upgrade compatibility when global egress is off
		"10.96.0.10:53:udp",
		"10.96.0.10/32:53:tcp",
		"10.20.0.5:443:tcp",
		"10.20.0.5:icmp",
	}
	if err := validate(&Config{Common: &CommonConf{OperatorAllowOut: valid}}); err != nil {
		t.Fatalf("expected valid operator_allow_out entries, got error: %v", err)
	}

	invalid := []string{
		"10.0.0.1",
		"api.example.com:443:tcp",
		"10.20.0.0/24:443:tcp",
		"10.20.0.5:0:tcp",
		"10.20.0.5:80:icmp",
	}
	for _, s := range invalid {
		if err := validate(&Config{Common: &CommonConf{OperatorAllowOut: []string{s}}}); err == nil {
			t.Errorf("accepted invalid operator_allow_out %q", s)
		}
	}

	// Legacy large operator_allow_out must not block Cubelet startup while global egress is off.
	large := make([]string, globalegress.MaxKernelEntries+10)
	for i := range large {
		large[i] = "10.0.0.1/32"
	}
	if err := validate(&Config{Common: &CommonConf{OperatorAllowOut: large}}); err != nil {
		t.Fatalf("legacy large operator_allow_out must not fail startup validate: %v", err)
	}
}

func TestGlobalEgressAppliedStatusAndErrorPreservation(t *testing.T) {
	ResetGlobalEgressAppliedStatus()
	t.Cleanup(ResetGlobalEgressAppliedStatus)

	if st := GetGlobalEgressAppliedStatus(); st.Synced || st.AppliedRevision != 0 || st.LastError != "" {
		t.Fatalf("expected zero status initially, got %+v", st)
	}

	SetGlobalEgressAppliedStatus(GlobalEgressAppliedStatus{
		AppliedRevision: 5,
		DenyCount:       16,
		AllowCount:      2,
	})
	RecordGlobalEgressError(errors.New("parse failed"))

	st := GetGlobalEgressAppliedStatus()
	if !st.Synced || st.AppliedRevision != 5 || st.DenyCount != 16 || st.AllowCount != 2 || st.LastError != "parse failed" {
		t.Fatalf("unexpected status after error: %+v", st)
	}

	// Next successful apply clears LastError and updates revision.
	SetGlobalEgressAppliedStatus(GlobalEgressAppliedStatus{
		AppliedRevision: 6,
		DenyCount:       0,
		AllowCount:      0,
	})
	st = GetGlobalEgressAppliedStatus()
	if !st.Synced || st.AppliedRevision != 6 || st.DenyCount != 0 || st.AllowCount != 0 || st.LastError != "" {
		t.Fatalf("unexpected status after recovery: %+v", st)
	}
}

func TestGetGlobalEgressPolicyPath(t *testing.T) {
	cfgMu.Lock()
	prev := dynamicConfPath
	dynamicConfPath = "/etc/cubelet/dynamicconf/conf.yaml"
	cfgMu.Unlock()
	t.Cleanup(func() {
		cfgMu.Lock()
		dynamicConfPath = prev
		cfgMu.Unlock()
	})

	want := filepath.Join("/etc/cubelet/dynamicconf", globalegress.PolicyFileName)
	if got := GetGlobalEgressPolicyPath(); got != want {
		t.Fatalf("GetGlobalEgressPolicyPath() = %q, want %q", got, want)
	}
}
