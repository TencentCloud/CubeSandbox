// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package globalegress

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestDefaultSpec(t *testing.T) {
	s := DefaultSpec()
	if s.DenyEnabled {
		t.Fatalf("unexpected default flags (deny_enabled must default to false): %+v", s)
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
		"10.0.0.1/0":           "0.0.0.0/0",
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
}

func TestPolicyListLimitsAreIndependent(t *testing.T) {
	rules := make([]string, MaxUserEntries+1)
	for i := range rules {
		rules[i] = fmt.Sprintf("10.0.%d.%d/32", i/256, i%256)
	}
	full := rules[:MaxUserEntries]
	if _, err := NormalizeSpec(Spec{AllowOut: full, DenyOut: full}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []Spec{{AllowOut: rules}, {DenyOut: rules}} {
		if _, err := NormalizeSpec(spec); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected oversized list to fail, got %v", err)
		}
	}
}

func TestPolicyFileRoundTripAndStrictDecode(t *testing.T) {
	pf := PolicyFile{
		Revision: 7,
		Spec: Spec{
			DenyEnabled: false,
			DenyOut:     []string{"192.168.0.1/16", "10.0.0.1/8", "10.0.0.0/8"},
			AllowOut:    []string{"10.96.0.10/32:53:UDP", "10.20.0.5/24"},
		},
	}

	normalized, err := NormalizePolicyFile(pf)
	if err != nil {
		t.Fatal(err)
	}
	data, err := EncodePolicyFile(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "updated_at") {
		t.Fatalf("EncodePolicyFile unexpectedly serialized updated_at in spec:\n%s", data)
	}
	parsed, err := ParsePolicyFile(data)
	if err != nil {
		t.Fatalf("ParsePolicyFile: %v", err)
	}
	if parsed.Revision != 7 || parsed.Spec.DenyEnabled {
		t.Fatalf("unexpected parsed file: %+v", parsed)
	}
	if strings.Join(parsed.Spec.DenyOut, ",") != "10.0.0.0/8,192.168.0.0/16" {
		t.Fatalf("unexpected deny_out: %v", parsed.Spec.DenyOut)
	}
	if strings.Join(parsed.Spec.AllowOut, ",") != "10.20.0.0/24,10.96.0.10:53:udp" {
		t.Fatalf("unexpected allow_out: %v", parsed.Spec.AllowOut)
	}
	if !EqualPolicyFile(parsed, normalized) {
		t.Fatalf("round trip: got %+v, want %+v", parsed, normalized)
	}

	// Missing required fields must fail closed rather than defaulting DenyEnabled=false.
	badInputs := []string{
		`{}`,
		string(data) + `{}`,
		`{"revision":0,"spec":{"deny_enabled":false,"deny_out":[],"allow_out":[]}}`,
		`{"revision":1}`,
		`{"revision":1,"spec":{}}`,
		`{"revision":1,"spec":{"deny_out":[],"allow_out":[]}}`,
		`{"revision":-1,"spec":{"deny_enabled":true,"deny_out":[],"allow_out":[]}}`,
		`{"revision":1,"spec":{"deny_enabled":true,"deny_out":[],"allow_out":[],"unknown":1}}`,
	}
	for _, raw := range badInputs {
		if _, err := ParsePolicyFile([]byte(raw)); !errors.Is(err, ErrValidation) {
			t.Errorf("ParsePolicyFile(%s) err=%v, want ErrValidation", raw, err)
		}
	}
}
