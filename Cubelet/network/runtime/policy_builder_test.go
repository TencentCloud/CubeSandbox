package runtime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
)

func TestCubeVSTapRegistrationBuildsL3L4AndL7Options(t *testing.T) {
	allowInternet := false
	sni := "API.Example.COM."
	host := "10.1.2.3:80"
	cfg := &CubeNetworkConfig{
		AllowInternetAccess: &allowInternet,
		AllowOut:            []string{"1.1.1.1/32"},
		DenyOut:             []string{"2.2.2.2/32"},
		Rules: []*EgressRule{{
			Name:  "allow-api",
			Match: &EgressRuleMatch{SNI: &sni},
		}, {
			Name:  "allow-host",
			Match: &EgressRuleMatch{Host: &host, Scheme: stringPtr("Http")},
		}},
	}

	opts, err := cubeVSTapRegistration(cfg)
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.AllowInternetAccess == nil || *opts.AllowInternetAccess != false {
		t.Fatalf("AllowInternetAccess = %#v, want false", opts.AllowInternetAccess)
	}
	if opts.AllowOut == nil || len(*opts.AllowOut) != 1 || (*opts.AllowOut)[0] != "1.1.1.1/32" {
		t.Fatalf("AllowOut = %#v", opts.AllowOut)
	}
	if opts.DenyOut == nil || len(*opts.DenyOut) != 1 || (*opts.DenyOut)[0] != "2.2.2.2/32" {
		t.Fatalf("DenyOut = %#v", opts.DenyOut)
	}
	if opts.L7AllowOut == nil || len(*opts.L7AllowOut) != 2 {
		t.Fatalf("L7AllowOut = %#v", opts.L7AllowOut)
	}
	got := *opts.L7AllowOut
	if got[0] != (cubevs.L7Target{Host: "api.example.com"}) ||
		got[1] != (cubevs.L7Target{Host: "10.1.2.3", Port: 80, Scheme: cubevs.L7SchemeHTTP}) {
		t.Fatalf("L7AllowOut = %#v", got)
	}
	if err := preparePolicy(&persistedState{CubeNetworkConfig: cfg}, false); err != nil {
		t.Fatalf("preflight: %v", err)
	}
}

func TestCubeVSTapRegistrationBlockAll(t *testing.T) {
	allowInternet := false
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		AllowInternetAccess: &allowInternet,
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.AllowInternetAccess == nil || *opts.AllowInternetAccess != false {
		t.Fatalf("opts.AllowInternetAccess=%v, want false", opts.AllowInternetAccess)
	}
}

func TestCubeVSTapRegistrationExtractsL7AllowOut(t *testing.T) {
	sni := "API.Example.COM."
	sniWildcard := "*.SNI.Example.COM"
	hostDomain := "Gateway.Example.COM."
	hostWildcard := "*.Gateway.Example.COM"
	duplicateHost := "gateway.example.com"
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		AllowOut: []string{"8.8.8.8"},
		Rules: []*EgressRule{
			{Match: &EgressRuleMatch{SNI: &sni, Host: &hostDomain}},
			{Match: &EgressRuleMatch{SNI: &sni}},
			{Match: &EgressRuleMatch{SNI: &sniWildcard}},
			{Match: &EgressRuleMatch{Host: &hostWildcard}},
			{Match: &EgressRuleMatch{Host: &duplicateHost}},
			{Match: &EgressRuleMatch{Path: stringPtr("/v1/chat")}},
		},
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.AllowOut == nil || len(*opts.AllowOut) != 1 || (*opts.AllowOut)[0] != "8.8.8.8" {
		t.Fatalf("opts.AllowOut=%v, want [8.8.8.8]", opts.AllowOut)
	}
	if opts.L7AllowOut == nil {
		t.Fatal("opts.L7AllowOut=nil, want extracted targets")
	}
	// Project both names (SNI first), then deduplicate later occurrences.
	wantHosts := []string{
		"api.example.com", "gateway.example.com",
		"*.sni.example.com", "*.gateway.example.com",
	}
	gotTargets := *opts.L7AllowOut
	if len(gotTargets) != len(wantHosts) {
		t.Fatalf("opts.L7AllowOut host count=%d, want %d (%+v)",
			len(gotTargets), len(wantHosts), gotTargets)
	}
	for i, w := range wantHosts {
		if gotTargets[i].Host != w {
			t.Fatalf("opts.L7AllowOut[%d].Host=%q, want %q", i, gotTargets[i].Host, w)
		}
		if gotTargets[i].Port != 0 || gotTargets[i].Scheme != cubevs.L7SchemeNone {
			t.Fatalf("opts.L7AllowOut[%d] expected legacy default (0/L7SchemeNone), got Port=%d Scheme=%d",
				i, gotTargets[i].Port, gotTargets[i].Scheme)
		}
	}
}

// TestExtractL7PortScheme covers the four accepted rule shapes plus the
// error paths. Rules missing one of {Port, Scheme}, using an unknown scheme
// string, or an out-of-range port must be dropped rather than silently
// promoted to the legacy default set — that would let a typo like "htps" fall
// back to port 443 instead of surfacing.
func TestExtractL7PortScheme(t *testing.T) {
	intPtr := func(i int) *int { return &i }

	tests := []struct {
		name       string
		match      EgressRuleMatch
		wantPort   uint16
		wantScheme uint8
		wantErr    bool
	}{
		{"both nil (legacy)", EgressRuleMatch{}, 0, cubevs.L7SchemeNone, false},
		{"port only rejected",
			EgressRuleMatch{Port: intPtr(8080)}, 0, 0, true},
		{"http alone fills default port 80",
			EgressRuleMatch{Scheme: stringPtr("http")}, 80, cubevs.L7SchemeHTTP, false},
		{"https alone fills default port 443",
			EgressRuleMatch{Scheme: stringPtr("https")}, 443, cubevs.L7SchemeHTTPS, false},
		{"https mixed case alone fills 443",
			EgressRuleMatch{Scheme: stringPtr("HTTPS")}, 443, cubevs.L7SchemeHTTPS, false},
		{"http lowercase",
			EgressRuleMatch{Port: intPtr(8080), Scheme: stringPtr("http")},
			8080, cubevs.L7SchemeHTTP, false},
		{"https mixed case",
			EgressRuleMatch{Port: intPtr(8443), Scheme: stringPtr("HTTPS")},
			8443, cubevs.L7SchemeHTTPS, false},
		{"scheme with whitespace",
			EgressRuleMatch{Port: intPtr(80), Scheme: stringPtr("  http  ")},
			80, cubevs.L7SchemeHTTP, false},
		{"unknown scheme rejected",
			EgressRuleMatch{Port: intPtr(80), Scheme: stringPtr("gopher")},
			0, 0, true},
		{"unknown scheme alone rejected",
			EgressRuleMatch{Scheme: stringPtr("gopher")}, 0, 0, true},
		{"port too low rejected",
			EgressRuleMatch{Port: intPtr(0), Scheme: stringPtr("http")},
			0, 0, true},
		{"port too high rejected",
			EgressRuleMatch{Port: intPtr(65536), Scheme: stringPtr("http")},
			0, 0, true},
		{"port negative rejected",
			EgressRuleMatch{Port: intPtr(-1), Scheme: stringPtr("http")},
			0, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port, scheme, err := extractL7PortScheme(&tt.match)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if port != tt.wantPort {
				t.Fatalf("port=%d, want %d", port, tt.wantPort)
			}
			if scheme != tt.wantScheme {
				t.Fatalf("scheme=%d, want %d", scheme, tt.wantScheme)
			}
		})
	}
}

func TestCubeVSTapRegistrationCatchAllSkipsNameExtraction(t *testing.T) {
	star := "*"
	specific := "api.example.com"
	httpScheme := "http"
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		Rules: []*EgressRule{
			{Name: "all-http", Match: &EgressRuleMatch{Host: &star, Scheme: &httpScheme}},
			{Name: "all-https", Match: &EgressRuleMatch{SNI: &star, Host: &specific}},
			{Name: "exact", Match: &EgressRuleMatch{Host: &specific}},
		},
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != 2 ||
		(*opts.L7SteerPorts)[0] != (cubevs.L7Port{Port: 80, Scheme: cubevs.L7SchemeHTTP}) ||
		(*opts.L7SteerPorts)[1] != (cubevs.L7Port{Port: 443, Scheme: cubevs.L7SchemeHTTPS}) {
		t.Fatalf("L7SteerPorts=%+v, want 80/http and 443/https", opts.L7SteerPorts)
	}
	if opts.L7AllowOut == nil || len(*opts.L7AllowOut) != 1 || (*opts.L7AllowOut)[0].Host != specific {
		t.Fatalf("L7AllowOut=%v, want only %s", opts.L7AllowOut, specific)
	}
}

func TestCubeVSTapRegistrationCatchAllHTTPOnly(t *testing.T) {
	star := "*"
	httpScheme := "http"
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		Rules: []*EgressRule{{
			Name:  "all-http",
			Match: &EgressRuleMatch{Host: &star, Scheme: &httpScheme},
		}},
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != 1 ||
		(*opts.L7SteerPorts)[0] != (cubevs.L7Port{Port: 80, Scheme: cubevs.L7SchemeHTTP}) {
		t.Fatalf("L7SteerPorts=%+v, want port 80/http", opts.L7SteerPorts)
	}
	if opts.L7AllowOut != nil {
		t.Fatalf("L7AllowOut=%v, want none", opts.L7AllowOut)
	}
}

func TestCubeVSTapRegistrationCatchAllDefaultSet(t *testing.T) {
	star := "*"
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		Rules: []*EgressRule{{
			Name:  "all",
			Match: &EgressRuleMatch{Host: &star},
		}},
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != 2 ||
		(*opts.L7SteerPorts)[0] != (cubevs.L7Port{Port: 80, Scheme: cubevs.L7SchemeHTTP}) ||
		(*opts.L7SteerPorts)[1] != (cubevs.L7Port{Port: 443, Scheme: cubevs.L7SchemeHTTPS}) {
		t.Fatalf("L7SteerPorts=%+v, want default {80/http, 443/https}", opts.L7SteerPorts)
	}
}

func TestCubeVSTapRegistrationCatchAllCustomPort(t *testing.T) {
	star := "*"
	https := "https"
	port := 8443
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		Rules: []*EgressRule{{
			Name:  "wide",
			Match: &EgressRuleMatch{Host: &star, Scheme: &https, Port: &port},
		}},
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != 1 ||
		(*opts.L7SteerPorts)[0] != (cubevs.L7Port{Port: 8443, Scheme: cubevs.L7SchemeHTTPS}) {
		t.Fatalf("L7SteerPorts=%+v, want port 8443/https", opts.L7SteerPorts)
	}
}

func TestCubeVSTapRegistrationCatchAllMergesSchemeDefaultAndCustomPort(t *testing.T) {
	star := "*"
	httpScheme := "http"
	https := "https"
	port := 8443
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		Rules: []*EgressRule{
			{Name: "all-http", Match: &EgressRuleMatch{Host: &star, Scheme: &httpScheme}},
			{Name: "wide", Match: &EgressRuleMatch{SNI: &star, Scheme: &https, Port: &port}},
		},
	})
	if err != nil {
		t.Fatalf("cubeVSTapRegistration error=%v", err)
	}
	if opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != 2 ||
		(*opts.L7SteerPorts)[0] != (cubevs.L7Port{Port: 80, Scheme: cubevs.L7SchemeHTTP}) ||
		(*opts.L7SteerPorts)[1] != (cubevs.L7Port{Port: 8443, Scheme: cubevs.L7SchemeHTTPS}) {
		t.Fatalf("L7SteerPorts=%+v, want 80/http and 8443/https", opts.L7SteerPorts)
	}
}

func TestCubeVSTapRegistrationCatchAllRejectsSchemeConflict(t *testing.T) {
	star := "*"
	httpScheme := "http"
	https := "https"
	port := 8443
	_, err := cubeVSTapRegistration(&CubeNetworkConfig{
		Rules: []*EgressRule{
			{Name: "http", Match: &EgressRuleMatch{Host: &star, Scheme: &httpScheme, Port: &port}},
			{Name: "https", Match: &EgressRuleMatch{Host: &star, Scheme: &https, Port: &port}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "conflicting L7 scheme") {
		t.Fatalf("error=%v, want conflicting L7 scheme", err)
	}
}

func TestCubeVSTapRegistrationSteeringAndOverlap(t *testing.T) {
	https := "https"
	sni := "grpc.example.com"
	p9443 := 9443
	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		AllowOut: []string{"1.2.3.4", "example.com", "alt.example.com:8443:https"},
		Rules: []*EgressRule{
			{Name: "grpc", Match: &EgressRuleMatch{SNI: &sni, Scheme: &https, Port: &p9443}, Action: &EgressRuleAction{Allow: true}},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.AllowOut == nil || len(*opts.AllowOut) != 1 || (*opts.AllowOut)[0] != "1.2.3.4" {
		t.Fatalf("AllowOut=%v, want only IP [1.2.3.4]", opts.AllowOut)
	}
	wantSteer := []cubevs.L7Port{
		{Port: 80, Scheme: cubevs.L7SchemeHTTP},
		{Port: 443, Scheme: cubevs.L7SchemeHTTPS},
		{Port: 8443, Scheme: cubevs.L7SchemeHTTPS},
		{Port: 9443, Scheme: cubevs.L7SchemeHTTPS},
	}
	if opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != len(wantSteer) {
		t.Fatalf("L7SteerPorts=%+v, want %+v", opts.L7SteerPorts, wantSteer)
	}
	for i := range wantSteer {
		if (*opts.L7SteerPorts)[i] != wantSteer[i] {
			t.Fatalf("L7SteerPorts[%d]=%+v, want %+v", i, (*opts.L7SteerPorts)[i], wantSteer[i])
		}
	}

	// A wildcard grant and a more specific ordered rule can share a port.
	p443 := 443
	sub := "api.example.com"
	_, err = cubeVSTapRegistration(&CubeNetworkConfig{
		AllowOut: []string{"*.example.com"},
		Rules: []*EgressRule{
			{Name: "sub-rule", Match: &EgressRuleMatch{SNI: &sub, Scheme: &https, Port: &p443}},
		},
	})
	if err != nil {
		t.Fatalf("overlap on the same scheme should be allowed: %v", err)
	}

	// Disjoint port on same domain is allowed.
	p8443 := 8443
	if _, err := cubeVSTapRegistration(&CubeNetworkConfig{
		AllowOut: []string{"*.example.com"},
		Rules: []*EgressRule{
			{Name: "sub-8443", Match: &EgressRuleMatch{SNI: &sub, Scheme: &https, Port: &p8443}},
		},
	}); err != nil {
		t.Fatalf("disjoint port should be allowed, got %v", err)
	}
}

func TestCubeVSTapRegistrationRejectsEntireInvalidL7Policy(t *testing.T) {
	host := "api.example.com"
	https := "https"
	validPort := 8443
	invalidPort := 8080

	opts, err := cubeVSTapRegistration(&CubeNetworkConfig{
		AllowOut: []string{"8.8.8.8"},
		Rules: []*EgressRule{
			{
				Name: "valid-rule",
				Match: &EgressRuleMatch{
					Host: &host, Port: &validPort, Scheme: &https,
				},
			},
			{
				Name:  "invalid-rule",
				Match: &EgressRuleMatch{Host: &host, Port: &invalidPort},
			},
		},
	})
	if err == nil {
		t.Fatal("cubeVSTapRegistration error=nil, want invalid policy error")
	}
	if !strings.Contains(err.Error(), `network.rules[1] "invalid-rule"`) ||
		!strings.Contains(err.Error(), "port requires scheme") {
		t.Fatalf("error=%q, want rule location and reason", err)
	}
	if opts.AllowOut != nil || opts.L7AllowOut != nil || opts.DenyOut != nil {
		t.Fatalf("opts=%+v, want empty options on whole-policy rejection", opts)
	}
}

func TestToEgressInputTranslatesL7Rules(t *testing.T) {
	host := "api.example.com"
	method := []string{"GET", "POST"}
	audit := "security"
	format := "bearer"
	cfg := &CubeNetworkConfig{Rules: []*EgressRule{{
		Name: "inject-token",
		Match: &EgressRuleMatch{
			Host:   &host,
			Method: method,
			Path:   stringPtr("/v1"),
		},
		Action: &EgressRuleAction{
			Allow: true,
			Audit: &audit,
			Inject: []*EgressRuleInject{{
				Header: "Authorization",
				Secret: "secret-key",
				Format: &format,
			}},
		},
	}}}

	input, err := toEgressInput(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if input == nil || len(input.Rules) != 1 {
		t.Fatalf("input = %#v", input)
	}
	rule := input.Rules[0]
	if rule.Name != "inject-token" || rule.Match == nil || rule.Match.Host == nil || *rule.Match.Host != host {
		t.Fatalf("rule match = %#v", rule)
	}
	if len(rule.Match.Method) != 2 || rule.Match.Method[1] != "POST" {
		t.Fatalf("methods = %#v", rule.Match.Method)
	}
	if rule.Action == nil || !rule.Action.Allow || rule.Action.Audit == nil || *rule.Action.Audit != audit {
		t.Fatalf("action = %#v", rule.Action)
	}
	if len(rule.Action.Inject) != 1 || rule.Action.Inject[0].Header != "Authorization" {
		t.Fatalf("inject = %#v", rule.Action.Inject)
	}
}

func stringPtr(value string) *string {
	return &value
}

func TestIPOnlyL7UsesSpecificSteeringAndChecksSchemes(t *testing.T) {
	port := 8443
	cfg := &CubeNetworkConfig{DenyOut: []string{"0.0.0.0/0"}, Rules: []*EgressRule{{Name: "ip", Match: &EgressRuleMatch{
		Host: stringPtr("192.0.2.1/32:8443"), Scheme: stringPtr("hTtP"), Port: &port,
	}}}}
	if err := preparePolicy(&persistedState{CubeNetworkConfig: cfg}, false); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	opts, err := cubeVSTapRegistration(cfg)
	if err != nil || opts.L7SteerPorts != nil || opts.L7AllowOut == nil || len(*opts.L7AllowOut) != 1 ||
		(*opts.L7AllowOut)[0] != (cubevs.L7Target{Host: "192.0.2.1/32", Scheme: cubevs.L7SchemeHTTP, Port: 8443}) {
		t.Fatalf("specific L7 policy: %+v, %v", opts, err)
	}
	cfg.AllowOut = []string{"example.com:8443:https"}
	if _, err := cubeVSTapRegistration(cfg); err == nil {
		t.Fatal("IP-only rule did not participate in scheme validation")
	}
	cfg.AllowOut = nil
	for i := range 12 {
		cfg.AllowOut = append(cfg.AllowOut, fmt.Sprintf("example.com:%d:http", 8443+i))
	}
	opts, err = cubeVSTapRegistration(cfg)
	if err != nil || opts.L7SteerPorts == nil || len(*opts.L7SteerPorts) != 12 {
		t.Fatalf("steering >8 ports: %+v, %v", opts, err)
	}
}

func TestReservedWildcardIPAndDenyAll(t *testing.T) {
	for _, target := range []string{"0.0.0.0", "0.0.0.0/32", "0.0.0.0:443:tcp", "0.0.0.0/32:53:udp", "0.0.0.0:icmp"} {
		if _, err := cubeVSTapRegistration(&CubeNetworkConfig{AllowOut: []string{target}}); err == nil {
			t.Errorf("accepted reserved target %s", target)
		}
		if _, err := cubeVSTapRegistration(&CubeNetworkConfig{Rules: []*EgressRule{{Match: &EgressRuleMatch{Host: &target, Scheme: stringPtr("http")}}}}); err == nil {
			t.Errorf("accepted reserved L7 host %s", target)
		}
	}
	for _, target := range []string{"0.0.0.0", "0.0.0.0/32"} {
		st := &persistedState{CubeNetworkConfig: &CubeNetworkConfig{DenyOut: []string{target}}}
		if err := preparePolicy(st, false); err != nil {
			t.Errorf("deny_out uses a separate map; rejected %s: %v", target, err)
		}
	}
	if _, err := cubeVSTapRegistration(&CubeNetworkConfig{AllowOut: []string{"0.0.0.0/0"}}); err != nil {
		t.Fatal(err)
	}
	cfg := &CubeNetworkConfig{Rules: []*EgressRule{{Name: "all"}}}
	if err := preparePolicy(&persistedState{CubeNetworkConfig: cfg}, false); err != nil {
		t.Fatalf("rules alone must not require deny-all: %v", err)
	}
	for _, target := range []string{"example.com", "example.com:8443:https"} {
		cfg := &CubeNetworkConfig{AllowOut: []string{target}, Rules: cfg.Rules}
		st := &persistedState{CubeNetworkConfig: cfg}
		if err := preparePolicy(st, false); err == nil {
			t.Fatalf("accepted domain %q without deny-all", target)
		}
		cfg.DenyOut = []string{"0.0.0.0/0"}
		if err := preparePolicy(st, false); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCloneEgressRulesDeepCopiesMatchPointers guards against the shallow-copy
// regression: cloneEgressRules must not alias the caller's match pointers, so
// mutating the request after the clone must not leak into the stored copy.
func TestCloneEgressRulesDeepCopiesMatchPointers(t *testing.T) {
	port := 8443
	original := &EgressRule{
		Name: "rule",
		Match: &EgressRuleMatch{
			SNI:    stringPtr("api.example.com"),
			Host:   stringPtr("api.example.com"),
			Path:   stringPtr("/v1/chat"),
			Scheme: stringPtr("https"),
			Port:   &port,
			Method: []string{"GET"},
		},
		Action: &EgressRuleAction{Allow: true},
	}

	cloned := cloneEgressRules([]*EgressRule{original})
	if len(cloned) != 1 || cloned[0].Match == nil {
		t.Fatalf("cloneEgressRules returned %#v", cloned)
	}

	// Mutate every pointer field on the original; the clone must be unaffected.
	*original.Match.SNI = "mutated.example.com"
	*original.Match.Host = "mutated.example.com"
	*original.Match.Path = "/mutated"
	*original.Match.Scheme = "http"
	*original.Match.Port = 9999

	cm := cloned[0].Match
	if *cm.SNI != "api.example.com" || *cm.Host != "api.example.com" ||
		*cm.Path != "/v1/chat" || *cm.Scheme != "https" || *cm.Port != 8443 {
		t.Fatalf("clone aliased caller pointers: SNI=%q Host=%q Path=%q Scheme=%q Port=%d",
			*cm.SNI, *cm.Host, *cm.Path, *cm.Scheme, *cm.Port)
	}
}
