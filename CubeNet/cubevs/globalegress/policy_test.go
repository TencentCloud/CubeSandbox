// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package globalegress

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestValidateTargets(t *testing.T) {
	goodDeny := map[string]string{
		"10.0.0.1/8":       "10.0.0.0/8",
		" 192.168.1.5/32 ": "192.168.1.5/32",
		"0.0.0.0/0":        "0.0.0.0/0",
		"0.0.0.0/32":       "0.0.0.0/32",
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

func TestNormalizeSpecDedupAndSort(t *testing.T) {
	norm, err := NormalizeSpec(Spec{
		DenyOut: []string{"192.168.0.1/16", "10.0.0.1/8", "10.0.0.0/8"},
	})
	if err != nil {
		t.Fatalf("NormalizeSpec: %v", err)
	}
	if got := strings.Join(norm.DenyOut, ","); got != "10.0.0.0/8,192.168.0.0/16" {
		t.Fatalf("unexpected deny_out: %s", got)
	}
}

func TestPolicyDenyListLimit(t *testing.T) {
	rules := make([]string, MaxUserEntries+1)
	for i := range rules {
		rules[i] = fmt.Sprintf("10.0.%d.%d/32", i/256, i%256)
	}
	full := rules[:MaxUserEntries]
	if _, err := NormalizeSpec(Spec{DenyOut: full}); err != nil {
		t.Fatal(err)
	}
	if _, err := NormalizeSpec(Spec{DenyOut: rules}); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected oversized list to fail, got %v", err)
	}
}

func TestNormalizeOperatorAllowOutReservesSteeringIP(t *testing.T) {
	for _, target := range []string{"0.0.0.0/32", "0.0.0.0:443:tcp", "0.0.0.0/32:53:udp", "0.0.0.0:icmp"} {
		if _, err := NormalizeOperatorAllowOut([]string{target}); !errors.Is(err, ErrValidation) {
			t.Errorf("operator grant %q: expected validation error, got %v", target, err)
		}
	}
	if _, err := NormalizeOperatorAllowOut([]string{"0.0.0.0/0", "0.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeOperatorAllowOutLimit(t *testing.T) {
	rules := make([]string, MaxUserEntries)
	for i := range rules {
		rules[i] = fmt.Sprintf("10.0.0.1:%d:tcp", i+1)
	}
	got, err := NormalizeOperatorAllowOut(append(rules, "10.0.0.1/32:1:TCP"))
	if err != nil || len(got) != MaxUserEntries || got[0] != rules[0] {
		t.Fatalf("equivalent targets must count once and preserve order: %v, %v", got, err)
	}
	if _, err := NormalizeOperatorAllowOut(append(rules, "10.0.0.1:icmp")); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected oversized allowlist to fail, got %v", err)
	}
}
