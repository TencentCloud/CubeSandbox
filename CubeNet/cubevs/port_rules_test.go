package cubevs

import (
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParseAllowOutDomainTarget(t *testing.T) {
	maxDomain := strings.Repeat(strings.Repeat("a", 62)+".", 3) + strings.Repeat("b", 62)
	tests := []struct {
		raw        string
		wantDomain string
		wantPort   uint16
		wantScheme uint8
		wantIsDom  bool
		wantErr    bool
	}{
		// Plain IP / CIDR / IP port-scoped -> not domain
		{raw: "8.8.8.8", wantIsDom: false},
		{raw: "1.2.3.0/24", wantIsDom: false},
		{raw: "8.8.8.8:53:udp", wantIsDom: false},
		{raw: "1.2.3.4/32:993:tcp", wantIsDom: false},
		{raw: "8.8.8.8:icmp", wantIsDom: false},

		// Bare domains -> default {80/http, 443/https} (port=0, scheme=none)
		{raw: "example.com", wantDomain: "example.com", wantPort: 0, wantScheme: L7SchemeNone, wantIsDom: true},
		{raw: "*.example.com", wantDomain: "*.example.com", wantPort: 0, wantScheme: L7SchemeNone, wantIsDom: true},
		{raw: "API.Example.COM.", wantDomain: "api.example.com", wantPort: 0, wantScheme: L7SchemeNone, wantIsDom: true},
		{raw: "123.Example.", wantDomain: "123.example", wantIsDom: true},
		{raw: "*." + maxDomain + ".", wantDomain: "*." + maxDomain, wantIsDom: true},
		{raw: "*." + maxDomain + "x", wantErr: true},
		{raw: "*", wantErr: true},
		{raw: "12345", wantErr: true},
		{raw: "1.2.3:443:https", wantErr: true},
		{raw: "*.1.2.3.4", wantErr: true},
		{raw: "example.com..:80:http", wantErr: true},
		{raw: "\u212a.example", wantErr: true},

		// Port-scoped domains -> http | https
		{raw: "api.example.com:8080:http", wantDomain: "api.example.com", wantPort: 8080, wantScheme: L7SchemeHTTP, wantIsDom: true},
		{raw: "api.example.com:8443:https", wantDomain: "api.example.com", wantPort: 8443, wantScheme: L7SchemeHTTPS, wantIsDom: true},
		{raw: "*.example.com:9443:HTTPS", wantDomain: "*.example.com", wantPort: 9443, wantScheme: L7SchemeHTTPS, wantIsDom: true},

		// Rejected domain L4 protocols (DNS IP learning removed)
		{raw: "example.com:993:tcp", wantErr: true},
		{raw: "example.com:53:udp", wantErr: true},
		{raw: "example.com:icmp", wantErr: true},
		{raw: "example.com:443", wantErr: true},
		{raw: "example.com:0:https", wantErr: true},
		{raw: "example.com:65536:https", wantErr: true},

		// Rejected IP L7 schemes in allow_out
		{raw: "1.2.3.4:80:http", wantErr: true},
		{raw: "1.2.3.4:443:https", wantErr: true},
		{raw: "1.2.3.0/24:80:tcp", wantErr: true},
		{raw: "1.2.3.4:53:icmp", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			dom, port, scheme, isDom, err := ParseAllowOutDomainTarget(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseAllowOutDomainTarget(%q) succeeded (%q, %d, %d, %v), want error",
						tt.raw, dom, port, scheme, isDom)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseAllowOutDomainTarget(%q) error = %v", tt.raw, err)
			}
			if dom != tt.wantDomain || port != tt.wantPort || scheme != tt.wantScheme || isDom != tt.wantIsDom {
				t.Fatalf("got (%q, %d, %d, %v), want (%q, %d, %d, %v)",
					dom, port, scheme, isDom, tt.wantDomain, tt.wantPort, tt.wantScheme, tt.wantIsDom)
			}
		})
	}
}

func TestBuildPortRulePlanIPOnly(t *testing.T) {
	_, _, pts, err := splitAllowOutTargets([]string{
		"8.8.8.8:53:udp",
		"8.8.8.8:53:tcp",
		"8.8.8.8:53:udp", // duplicate
		"8.8.8.8:icmp",
	})
	if err != nil {
		t.Fatalf("splitAllowOutTargets: %v", err)
	}
	entries, err := buildPortRulePlan(pts)
	if err != nil {
		t.Fatalf("buildPortRulePlan: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d, want 1", len(entries))
	}
	if len(entries[0].rules) != 3 {
		t.Fatalf("len(rules) = %d, want 3 (icmp, tcp:53, udp:53)", len(entries[0].rules))
	}
	if entries[0].rules[0].proto != unix.IPPROTO_ICMP ||
		entries[0].rules[1].proto != unix.IPPROTO_TCP ||
		entries[0].rules[2].proto != unix.IPPROTO_UDP {
		t.Fatalf("unexpected rule order: %+v", entries[0].rules)
	}
}

func TestCheckPortRuleL7ConflictsIP(t *testing.T) {
	allow := []string{"1.2.3.4:443:tcp"}
	l7 := []L7Target{{Host: "1.2.3.4", Port: 443, Scheme: L7SchemeHTTPS}}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow, L7AllowOut: &l7}); err == nil {
		t.Fatal("expected conflict between IP tcp:443 port rule and IP L7 rule on port 443")
	}
	steer := []L7Port{{Port: 443, Scheme: L7SchemeHTTPS}}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow, L7SteerPorts: &steer}); err != nil {
		t.Fatalf("port sentinel and exact TCP grant use different keys: %v", err)
	}
	cidr := []string{"1.2.3.0/24", "1.2.3.4/32"}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &cidr, L7AllowOut: &l7}); err != nil {
		t.Fatalf("IP grants without a port can coexist with targeted steering: %v", err)
	}

	// UDP on 443 does not conflict with TCP L7 on 443.
	allowUDP := []string{"1.2.3.4:443:udp"}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allowUDP, L7AllowOut: &l7}); err != nil {
		t.Fatalf("unexpected error for UDP vs TCP L7: %v", err)
	}
}

func TestBuildNetPolicyPlanPortRuleLimit(t *testing.T) {
	var allow []string
	for p := 1; p <= maxNetPolicyEntries; p++ {
		allow = append(allow, "203.0.113.10:"+strconv.Itoa(p)+":tcp")
	}
	plan, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow})
	if err != nil {
		t.Fatalf("static IP rules within the map budget: %v", err)
	}
	if got := portRuleRowCount(plan.allowOutPortEntries); got != maxNetPolicyEntries {
		t.Fatalf("got %d static IP rows, want %d", got, maxNetPolicyEntries)
	}
	allow = append(allow, "203.0.113.10:53:udp")
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow}); err == nil || !strings.Contains(err.Error(), "allow_out_v3 exceeds maximum entries") {
		t.Fatalf("expected map budget error, got %v", err)
	}

	allow = allow[:maxNetPolicyEntries-1]
	allow = append(allow, "api.example.com:8443:https", "other.example.com:8443:https")
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow}); err != nil {
		t.Fatalf("duplicate wildcard ports should consume one row: %v", err)
	}
	allow = append(allow, "api.example.com:9443:http")
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow}); err == nil || !strings.Contains(err.Error(), "allow_out_v3 exceeds maximum entries") {
		t.Fatalf("expected combined map budget error, got %v", err)
	}

	var l7 []L7Target
	for p := 1; p <= 12; p++ {
		l7 = append(l7, L7Target{Host: "203.0.113.10", Port: uint16(p), Scheme: L7SchemeHTTP})
	}
	plan, err = buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7})
	if err != nil || len(plan.l7SteerPorts) != 0 || expandedAllowOutEntryCount(plan.allowOutEntries) != len(l7) {
		t.Fatalf("expected only twelve IP-specific rows: plan=%+v, err=%v", plan, err)
	}
}
