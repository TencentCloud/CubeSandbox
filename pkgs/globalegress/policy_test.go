// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package globalegress

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDefaultSpec(t *testing.T) {
	s := DefaultSpec()
	if !s.Enabled || !s.AutoAllowDefaultDNS || !s.AutoDenyNodeLocal {
		t.Fatalf("unexpected default flags: %+v", s)
	}
	if len(s.DenyOut) != 14 {
		t.Fatalf("expected 14 RFC 6890 CIDRs, got %d", len(s.DenyOut))
	}
	if len(s.AllowOut) != 0 {
		t.Fatalf("expected empty default allow_out, got %v", s.AllowOut)
	}
	norm, err := NormalizeSpec(s)
	if err != nil {
		t.Fatalf("NormalizeSpec(DefaultSpec()): %v", err)
	}
	if !EqualSpec(s, norm) {
		t.Fatalf("DefaultSpec is not already normalized: got %+v want %+v", s, norm)
	}
}

func TestValidateTargets(t *testing.T) {
	goodDeny := map[string]string{
		"10.0.0.1/8":       "10.0.0.0/8",
		" 192.168.1.5/32 ": "192.168.1.5/32",
		"0.0.0.0/0":        "0.0.0.0/0",
	}
	for raw, want := range goodDeny {
		got, err := ValidateDenyTarget(raw)
		if err != nil || got != want {
			t.Errorf("ValidateDenyTarget(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}

	badDeny := []string{"", "  ", "10.0.0.1", "10.0.0.1:80:tcp", "::1/128", "not-a-cidr"}
	for _, raw := range badDeny {
		if _, err := ValidateDenyTarget(raw); !errors.Is(err, ErrValidation) {
			t.Errorf("ValidateDenyTarget(%q) err=%v, want ErrValidation", raw, err)
		}
	}

	goodAllow := map[string]string{
		"10.20.0.5/24":         "10.20.0.0/24",
		"10.96.0.10:53:UDP":    "10.96.0.10:53:udp",
		"10.96.0.10/32:53:tcp": "10.96.0.10:53:tcp",
		"10.0.0.1:ICMP":        "10.0.0.1:icmp",
		"10.0.0.1/32:icmp":     "10.0.0.1:icmp",
	}
	for raw, want := range goodAllow {
		got, err := ValidateAllowTarget(raw)
		if err != nil || got != want {
			t.Errorf("ValidateAllowTarget(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}

	badAllow := []string{
		"",
		"0.0.0.0/0",
		"10.0.0.1",
		"10.0.0.0/24:80:tcp",
		"10.0.0.1:0:tcp",
		"10.0.0.1:080:tcp",
		"10.0.0.1:65536:tcp",
		"10.0.0.1:80:sctp",
		"10.0.0.1:tcp",
		"example.com:443:tcp",
		"::1/128",
	}
	for _, raw := range badAllow {
		if _, err := ValidateAllowTarget(raw); !errors.Is(err, ErrValidation) {
			t.Errorf("ValidateAllowTarget(%q) err=%v, want ErrValidation", raw, err)
		}
	}

	ip, port, ok := ParseAllowTCPPort("10.96.0.10/32:443:TCP")
	if !ok || ip != "10.96.0.10" || port != 443 {
		t.Fatalf("ParseAllowTCPPort got (%q, %d, %v)", ip, port, ok)
	}
	if _, _, ok := ParseAllowTCPPort("10.96.0.10:53:udp"); ok {
		t.Fatal("expected UDP target to return ok=false from ParseAllowTCPPort")
	}
}

func TestPolicyFileRoundTripAndStrictDecode(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	pf := PolicyFile{
		Revision: 7,
		Spec: Spec{
			Enabled:             false,
			DenyOut:             []string{"192.168.0.1/16", "10.0.0.1/8", "10.0.0.0/8"},
			AllowOut:            []string{"10.96.0.10/32:53:UDP", "10.20.0.5/24"},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   false,
			UpdatedAt:           now,
		},
	}

	data, err := MarshalPolicyFile(pf)
	if err != nil {
		t.Fatalf("MarshalPolicyFile: %v", err)
	}
	parsed, err := ParsePolicyFile(data)
	if err != nil {
		t.Fatalf("ParsePolicyFile: %v", err)
	}
	if parsed.Revision != 7 || parsed.Spec.Enabled != false {
		t.Fatalf("unexpected parsed file: %+v", parsed)
	}
	if strings.Join(parsed.Spec.DenyOut, ",") != "10.0.0.0/8,192.168.0.0/16" {
		t.Fatalf("unexpected deny_out: %v", parsed.Spec.DenyOut)
	}
	if strings.Join(parsed.Spec.AllowOut, ",") != "10.20.0.0/24,10.96.0.10:53:udp" {
		t.Fatalf("unexpected allow_out: %v", parsed.Spec.AllowOut)
	}
	if !EqualPolicyFile(parsed, PolicyFile{
		Revision: 7,
		Spec: Spec{
			Enabled:             false,
			DenyOut:             []string{"10.0.0.0/8", "192.168.0.0/16"},
			AllowOut:            []string{"10.20.0.0/24", "10.96.0.10:53:udp"},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   false,
		},
	}) {
		t.Fatalf("EqualPolicyFile mismatch: %+v", parsed)
	}

	// Missing required fields must fail closed rather than defaulting Enabled=false.
	badInputs := []string{
		`{}`,
		`{"revision":1}`,
		`{"revision":1,"spec":{}}`,
		`{"revision":1,"spec":{"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`,
		`{"revision":-1,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}}`,
		`{"revision":1,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true,"unknown":1}}`,
		`{"revision":1,"spec":{"enabled":true,"deny_out":[],"allow_out":[],"auto_allow_default_dns":true,"auto_deny_node_local":true}} trailing`,
	}
	for _, raw := range badInputs {
		if _, err := ParsePolicyFile([]byte(raw)); !errors.Is(err, ErrValidation) {
			t.Errorf("ParsePolicyFile(%s) err=%v, want ErrValidation", raw, err)
		}
	}
}
