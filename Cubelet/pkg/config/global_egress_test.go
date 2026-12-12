package config

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
)

func TestOperatorAllowlistPortScopedValidation(t *testing.T) {
	valid := []string{
		"10.204.0.10/32",
		"10.20.0.0/24",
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
}

func TestGlobalEgressPolicyValidationAndHash(t *testing.T) {
	// Nil policy hash equals explicit DefaultGlobalDenyOutCIDRs + auto flags true.
	explicitDefaults := append([]string(nil), cubevs.DefaultGlobalDenyOutCIDRs...)
	yes := true
	hNil, err := ComputeGlobalEgressSpecHash(nil)
	if err != nil {
		t.Fatalf("ComputeGlobalEgressSpecHash(nil): %v", err)
	}
	hExplicit, err := ComputeGlobalEgressSpecHash(&GlobalEgressPolicyConf{
		DenyOut:             &explicitDefaults,
		AllowOut:            []string{},
		AutoAllowDefaultDNS: &yes,
		AutoDenyNodeLocal:   &yes,
	})
	if err != nil {
		t.Fatalf("ComputeGlobalEgressSpecHash(explicit): %v", err)
	}
	if hNil == "" || hNil != hExplicit {
		t.Fatalf("spec hash mismatch: nil=%q explicit=%q", hNil, hExplicit)
	}

	// Order & non-canonical CIDR representation produce identical hash.
	d1 := []string{"10.0.0.1/8", "169.254.0.0/16"}
	d2 := []string{"169.254.0.0/16", "10.0.0.0/8"}
	h1, err := ComputeGlobalEgressSpecHash(&GlobalEgressPolicyConf{
		DenyOut:  &d1,
		AllowOut: []string{"10.96.0.10/32:53:UDP", "10.20.0.5:443:tcp"},
	})
	if err != nil {
		t.Fatalf("h1 error: %v", err)
	}
	h2, err := ComputeGlobalEgressSpecHash(&GlobalEgressPolicyConf{
		DenyOut:  &d2,
		AllowOut: []string{"10.20.0.5:443:tcp", "10.96.0.10:53:udp"},
	})
	if err != nil {
		t.Fatalf("h2 error: %v", err)
	}
	if h1 != h2 {
		t.Fatalf("canonical spec hash mismatch: %q vs %q", h1, h2)
	}
	// Golden cross-module SHA-256 vector (must match CubeOps ComputeGlobalEgressSpecHash).
	const wantGolden = "a77ca2b12c81f411ac7d02536d5a1b8d9301db2e56cc71182b0b916f05b3c273"
	if h1 != wantGolden {
		t.Fatalf("golden hash = %q, want %q", h1, wantGolden)
	}

	// Explicit empty deny_out is valid and produces a distinct hash from defaults.
	empty := []string{}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{DenyOut: &empty}}}); err != nil {
		t.Fatalf("empty deny_out rejected: %v", err)
	}
	hEmpty, err := ComputeGlobalEgressSpecHash(&GlobalEgressPolicyConf{DenyOut: &empty})
	if err != nil || hEmpty == hNil {
		t.Fatalf("empty deny_out hash err=%v hEmpty=%q hNil=%q", err, hEmpty, hNil)
	}

	// Invalid entries fail validation and hashing (fail closed).
	badDeny := []string{"10.0.0.1"}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{DenyOut: &badDeny}}}); err == nil {
		t.Fatal("expected bare IP in global deny_out to be rejected")
	}
	if _, err := ComputeGlobalEgressSpecHash(&GlobalEgressPolicyConf{DenyOut: &badDeny}); err == nil {
		t.Fatal("expected ComputeGlobalEgressSpecHash to reject bare IP in deny_out")
	}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{AllowOut: []string{"example.com:443:tcp"}}}}); err == nil {
		t.Fatal("expected domain in global allow_out to be rejected")
	}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{AllowOut: []string{"0.0.0.0/0"}}}}); err == nil {
		t.Fatal("expected 0.0.0.0/0 in global allow_out to be rejected")
	}
	ipv4Mapped := []string{"::ffff:10.0.0.0/104"}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{DenyOut: &ipv4Mapped}}}); err == nil {
		t.Fatal("expected IPv4-mapped IPv6 CIDR in global deny_out to be rejected")
	}

	// Enforce 512 user limit.
	tooMany := make([]string, cubevs.MaxGlobalUserPolicyEntries+1)
	for i := range tooMany {
		tooMany[i] = "10.0.0.0/24"
	}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{DenyOut: &tooMany}}}); err == nil {
		t.Fatalf("expected deny_out > %d to be rejected", cubevs.MaxGlobalUserPolicyEntries)
	}
	if err := validate(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{AllowOut: tooMany}}}); err == nil {
		t.Fatalf("expected allow_out > %d to be rejected", cubevs.MaxGlobalUserPolicyEntries)
	}
}

func TestNormalizeGlobalEgressPolicyAndReloadErrorRecording(t *testing.T) {
	rawDeny := []string{" 10.0.0.0/8 ", "", "169.254.0.0/16"}
	p := &GlobalEgressPolicyConf{
		DenyOut:  &rawDeny,
		AllowOut: []string{" 10.20.0.5:443:tcp ", " "},
	}
	normalizeGlobalEgressPolicy(p)
	if len(*p.DenyOut) != 2 || (*p.DenyOut)[0] != "10.0.0.0/8" {
		t.Fatalf("unexpected normalized DenyOut: %v", *p.DenyOut)
	}
	if len(p.AllowOut) != 1 || p.AllowOut[0] != "10.20.0.5:443:tcp" {
		t.Fatalf("unexpected normalized AllowOut: %v", p.AllowOut)
	}

	// Invalid reload config must return false (so hotswap retries) and record LastError.
	SetGlobalEgressAppliedStatus(GlobalEgressAppliedStatus{SpecHash: "prev-hash", DenyCount: 14})
	badDeny := []string{"invalid"}
	l := &listener{}
	if ok := l.OnEventResult(&Config{Common: &CommonConf{GlobalEgressPolicy: &GlobalEgressPolicyConf{DenyOut: &badDeny}}}); ok {
		t.Fatal("expected OnEventResult to return false for invalid config")
	}
	st := GetGlobalEgressAppliedStatus()
	if st.SpecHash != "prev-hash" || st.LastError == "" {
		t.Fatalf("expected prev SpecHash preserved and LastError recorded, got %+v", st)
	}
}
