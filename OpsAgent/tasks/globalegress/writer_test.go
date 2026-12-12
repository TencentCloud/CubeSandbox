package globalegress

import (
	"strings"
	"testing"
)

const sampleDynamicConf = `common:
  # Operator comment preserved
  operator_allow_out: []
  default_dns_servers:
    - 119.29.29.29

host:
  scheduler_label: "default-cluster"
  quota:
    mcpu_limit: 0
    mem_limit: ""
`

func TestMergeInsertAndReplacePreservesOtherSections(t *testing.T) {
	spec := &Spec{
		DenyOut:             []string{"10.0.0.0/8", "169.254.0.0/16"},
		AllowOut:            []string{"10.96.0.10:53:udp", "10.20.0.5:icmp"},
		AutoAllowDefaultDNS: true,
		AutoDenyNodeLocal:   true,
	}

	merged, err := Merge(sampleDynamicConf, spec)
	if err != nil {
		t.Fatalf("Merge insert failed: %v", err)
	}
	if !strings.Contains(merged, "# Operator comment preserved") {
		t.Fatal("comment was lost")
	}
	if !strings.Contains(merged, `scheduler_label: "default-cluster"`) {
		t.Fatal("host section was lost")
	}
	if ok, err := Matches(merged, spec); err != nil || !ok {
		t.Fatalf("Matches after insert = %v, %v", ok, err)
	}

	// Replace with updated spec (empty allow_out, auto flags false).
	spec2 := &Spec{
		DenyOut:             []string{},
		AllowOut:            []string{},
		AutoAllowDefaultDNS: false,
		AutoDenyNodeLocal:   false,
	}
	merged2, err := Merge(merged, spec2)
	if err != nil {
		t.Fatalf("Merge replace failed: %v", err)
	}
	if ok, err := Matches(merged2, spec2); err != nil || !ok {
		t.Fatalf("Matches after replace = %v, %v", ok, err)
	}
	if strings.Count(merged2, "global_egress_policy:") != 1 {
		t.Fatalf("duplicate global_egress_policy blocks:\n%s", merged2)
	}
	if !strings.Contains(merged2, `mcpu_limit: 0`) {
		t.Fatal("host.quota was lost after replace")
	}
}

func TestSpecValidation(t *testing.T) {
	valid := &Spec{
		DenyOut:  []string{"10.0.0.0/8", "169.254.0.0/16"},
		AllowOut: []string{"10.20.0.0/24", "10.96.0.10:53:udp", "10.96.0.10/32:53:TCP", "10.20.0.5:icmp"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}

	for _, bad := range []*Spec{
		{DenyOut: []string{"10.0.0.1"}},
		{DenyOut: []string{"::1/128"}},
		{DenyOut: []string{"::ffff:10.0.0.0/104"}},
		{AllowOut: []string{"0.0.0.0/0"}},
		{AllowOut: []string{"::ffff:10.0.0.0/104"}},
		{AllowOut: []string{"api.example.com:443:tcp"}},
		{AllowOut: []string{"10.0.0.0/24:80:tcp"}},
		{AllowOut: []string{"10.0.0.1:0:tcp"}},
		{AllowOut: []string{"10.0.0.1:080:tcp"}},
		{AllowOut: []string{"10.0.0.1:+80:tcp"}},
		{AllowOut: []string{"10.0.0.1: 80 :tcp"}},
		{AllowOut: []string{"10.0.0.1:80:icmp"}},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected invalid spec %+v to fail validation", bad)
		}
	}

	tooMany := make([]string, maxPolicyEntries+1)
	for i := range tooMany {
		tooMany[i] = "10.0.0.0/24"
	}
	if err := (&Spec{DenyOut: tooMany}).Validate(); err == nil {
		t.Fatalf("expected >%d deny_out to fail", maxPolicyEntries)
	}
	if err := (&Spec{AllowOut: tooMany}).Validate(); err == nil {
		t.Fatalf("expected >%d allow_out to fail", maxPolicyEntries)
	}
}

func TestMergePreservesAdjacentCommentsAndHandlesEmptyCommonAndIndent(t *testing.T) {
	spec := &Spec{
		DenyOut:             []string{"10.0.0.0/8"},
		AllowOut:            []string{"10.96.0.10:53:udp"},
		AutoAllowDefaultDNS: true,
		AutoDenyNodeLocal:   true,
	}

	// 1) Adjacent comment before sibling key & section comment before host:
	withComments := `common:
  # commented example
  # global_egress_policy:
  #   deny_out: []
  global_egress_policy:
    deny_out:
      - "169.254.0.0/16"
    allow_out: []
    auto_allow_default_dns: true
    auto_deny_node_local: true
  # DNS comment must survive replace
  default_dns_servers:
    - 119.29.29.29

# Host section header must stay above host:
host:
  scheduler_label: "default-cluster"
`
	merged, err := Merge(withComments, spec)
	if err != nil {
		t.Fatalf("Merge with comments failed: %v", err)
	}
	if !strings.Contains(merged, "# DNS comment must survive replace") {
		t.Fatalf("adjacent sibling comment lost:\n%s", merged)
	}
	if !strings.Contains(merged, "# Host section header must stay above host:\nhost:") {
		t.Fatalf("host section header detached:\n%s", merged)
	}

	// 2) Insert before host: section comment keeps header attached to host:.
	insertWithHeader := `common:
  operator_allow_out: []

# Host header
host:
  scheduler_label: "default-cluster"
`
	mergedInsert, err := Merge(insertWithHeader, spec)
	if err != nil {
		t.Fatalf("Merge insert with header failed: %v", err)
	}
	if !strings.Contains(mergedInsert, "# Host header\nhost:") {
		t.Fatalf("host section header detached on insert:\n%s", mergedInsert)
	}

	// 3) Inline empty common: {} expands cleanly.
	emptyCommon := "common: {}\n\nhost:\n  scheduler_label: \"default-cluster\"\n"
	mergedEmpty, err := Merge(emptyCommon, spec)
	if err != nil {
		t.Fatalf("Merge common: {} failed: %v", err)
	}
	if ok, err := Matches(mergedEmpty, spec); err != nil || !ok {
		t.Fatalf("Matches on expanded common: {} = %v, %v\n%s", ok, err, mergedEmpty)
	}

	// 4) 4-space indented common: preserves 4-space indent.
	fourSpace := "common:\n    operator_allow_out: []\nhost:\n    scheduler_label: \"default-cluster\"\n"
	mergedFour, err := Merge(fourSpace, spec)
	if err != nil {
		t.Fatalf("Merge 4-space failed: %v", err)
	}
	if !strings.Contains(mergedFour, "\n    global_egress_policy:\n") {
		t.Fatalf("expected 4-space indent preserved:\n%s", mergedFour)
	}
	if ok, err := Matches(mergedFour, spec); err != nil || !ok {
		t.Fatalf("Matches on 4-space = %v, %v", ok, err)
	}
}
