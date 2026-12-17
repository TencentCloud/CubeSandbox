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
		DenyCount:       16,
		AllowCount:      2,
	})
	RecordGlobalEgressError(errors.New("parse failed"))

	st := GetGlobalEgressAppliedStatus()
	if GlobalEgressReadiness("policy.json") != nil || st.AppliedRevision != 5 || st.DenyCount != 16 || st.AllowCount != 2 || st.LastError != "parse failed" {
		t.Fatalf("unexpected status after error: %+v", st)
	}

	// Next successful apply clears LastError and updates revision.
	SetGlobalEgressAppliedStatus(GlobalEgressAppliedStatus{
		AppliedRevision: 6,
		DenyCount:       0,
		AllowCount:      0,
	})
	st = GetGlobalEgressAppliedStatus()
	if st.AppliedRevision != 6 || st.DenyCount != 0 || st.AllowCount != 0 || st.LastError != "" {
		t.Fatalf("unexpected status after recovery: %+v", st)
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
