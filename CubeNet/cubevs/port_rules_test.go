package cubevs

import (
	"encoding/json"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParsePortScopedTarget(t *testing.T) {
	valid := []struct {
		in     string
		ip     string
		domain string
		rule   portRule
	}{
		{"203.0.113.10:993:tcp", "203.0.113.10", "", portRule{993, unix.IPPROTO_TCP}},
		{"8.8.8.8:53:UDP", "8.8.8.8", "", portRule{53, unix.IPPROTO_UDP}},
		{"8.8.8.8:icmp", "8.8.8.8", "", portRule{0, unix.IPPROTO_ICMP}},
		{"8.8.8.8:ICMP", "8.8.8.8", "", portRule{0, unix.IPPROTO_ICMP}},
		{"imap.qq.com:993:tcp", "", "imap.qq.com", portRule{993, unix.IPPROTO_TCP}},
		{"IMAP.QQ.com.:65535:tcp", "", "imap.qq.com", portRule{65535, unix.IPPROTO_TCP}},
		{"*.qq.com:465:tcp", "", "*.qq.com", portRule{465, unix.IPPROTO_TCP}},
		{"*.qq.com:icmp", "", "*.qq.com", portRule{0, unix.IPPROTO_ICMP}},
		{"example.com:icmp", "", "example.com", portRule{0, unix.IPPROTO_ICMP}},
		{"10.0.0.56/32:3000:tcp", "10.0.0.56", "", portRule{3000, unix.IPPROTO_TCP}},
		{"10.0.0.56/32:icmp", "10.0.0.56", "", portRule{0, unix.IPPROTO_ICMP}},
	}
	for _, tc := range valid {
		t.Run(tc.in, func(t *testing.T) {
			if !isPortScopedTarget(tc.in) {
				t.Fatal("not recognised as port-scoped")
			}
			cidrs, domains, ports, err := splitAllowOutTargets([]string{tc.in})
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if len(cidrs) != 0 || len(domains) != 0 || len(ports) != 1 {
				t.Fatalf("expected one port target, got cidrs=%v domains=%v ports=%v", cidrs, domains, ports)
			}
			got := ports[0]
			if got.rule != tc.rule || got.domain != tc.domain {
				t.Fatalf("got %+v, want rule %+v domain %q", got, tc.rule, tc.domain)
			}
			if tc.ip != "" && uint32ToIP(got.ip).String() != tc.ip {
				t.Fatalf("ip=%s, want %s", uint32ToIP(got.ip), tc.ip)
			}
		})
	}

	invalid := []string{
		"1.2.3.4:993",         // port without protocol
		"imap.qq.com:993",     // domain port without protocol
		"1.2.3.4:tcp",         // protocol without port
		"1.2.3.4:0:tcp",       // port out of range
		"1.2.3.4:65536:tcp",   // port out of range
		"1.2.3.4:099:tcp",     // leading zero
		"1.2.3.4:+99:tcp",     // sign
		"1.2.3.4: 99:tcp",     // space
		"1.2.3.4:0:icmp",      // icmp takes no port
		"1.2.3.4:993:icmp",    // icmp takes no port
		"1.2.3.4:icmp:8",      // icmp takes no port
		"1.2.3.4:993:sctp",    // unknown protocol
		"1.2.3.4:993:tcp:x",   // too many fields
		"10.0.0.0/24:993:tcp", // subnet
		"10.0.0.0/24:icmp",    // subnet
		"1.2.3.4/31:993:tcp",  // wider than a single address
		"/32:993:tcp",         // empty address
		"foo.com/32:53:udp",   // prefix on a domain
		"1.2.3.4/032:icmp",    // non-canonical prefix
		":993:tcp",            // empty host
		"999.1.1.1:53:udp",    // dotted-decimal non-IP
		"a b.com:53:udp",      // invalid domain
		"api.*.example.com:53:udp",
		"10.0.0.56/32/24:3000:tcp",
		"10.0.0.56/32/:3000:tcp",
	}
	for _, in := range invalid {
		t.Run("invalid "+in, func(t *testing.T) {
			if _, err := parsePortScopedTarget(in); err == nil {
				t.Fatalf("parsePortScopedTarget(%q) accepted", in)
			}
			if _, _, _, err := splitAllowOutTargets([]string{in}); err == nil {
				t.Fatalf("splitAllowOutTargets(%q) accepted", in)
			}
		})
	}
	if !isPortScopedTarget("1.2.3.4/32:icmp") {
		t.Fatal("an IPv4 /32 with a port suffix must be parsed as port-scoped")
	}
	for _, v6 := range []string{"2001:db8::1", "2001:db8::/32"} {
		if isPortScopedTarget(v6) {
			t.Fatalf("IPv6 %q must not be treated as port-scoped", v6)
		}
		if _, _, _, err := splitAllowOutTargets([]string{v6}); err == nil {
			t.Fatalf("splitAllowOutTargets(%q) accepted IPv6", v6)
		}
	}
}

func TestIsAllowOutDomainTargetPortScoped(t *testing.T) {
	cases := map[string]bool{
		"imap.qq.com:993:tcp": true,
		"*.qq.com:icmp":       true,
		"1.2.3.4:993:tcp":     false,
		"imap.qq.com:993":     false,
		"2001:db8::1":         false,
	}
	for in, want := range cases {
		if got := IsAllowOutDomainTarget(in); got != want {
			t.Errorf("IsAllowOutDomainTarget(%q)=%v, want %v", in, got, want)
		}
	}
}

func TestBuildNetPolicyPlanPortRules(t *testing.T) {
	allow := []string{
		"203.0.113.10:993:tcp",
		"203.0.113.10:993:tcp",    // duplicate
		"203.0.113.10/32:993:tcp", // same address in /32 form
		"203.0.113.10:53:udp",
		"203.0.113.10:icmp",
		"imap.example.com:993:tcp",
		"*.example.com:465:tcp",
	}
	plan, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	if len(plan.allowOutEntries) != 0 {
		t.Fatalf("allowOutEntries=%+v, want none: a port rule must not install a plain row", plan.allowOutEntries)
	}
	if len(plan.dnsAllowRules) != 0 {
		t.Fatalf("dnsAllowRules=%+v, want none: a port-ruled domain is not a plain domain", plan.dnsAllowRules)
	}
	if len(plan.allowOutPortEntries) != 1 || len(plan.allowOutPortEntries[0].rules) != 3 {
		t.Fatalf("allowOutPortEntries=%+v, want one host with 3 rules", plan.allowOutPortEntries)
	}
	if len(plan.dnsPortRules) != 2 {
		t.Fatalf("dnsPortRules=%+v", plan.dnsPortRules)
	}
	if !dnsPolicyLearningEnabled(plan.dnsPolicyFlags) {
		t.Fatal("DNS learning not enabled for port-ruled domains")
	}
	if got := dnsAllowEntryCount(plan); got != 2 {
		t.Fatalf("dnsAllowEntryCount=%d, want 2 tracking entries", got)
	}

	ip := plan.allowOutPortEntries[0].ip
	rows := rowKeys(portRuleRows(ip, plan.allowOutPortEntries[0].rules, 0))
	for _, want := range []lpmKeyV3{
		{Prefixlen: 56, IP: ip, Port: htonsPort(993), Proto: ipprotoTCP},
		{Prefixlen: 56, IP: ip, Port: htonsPort(53), Proto: ipprotoUDP},
		{Prefixlen: 56, IP: ip, Port: 0, Proto: ipprotoICMP},
	} {
		val, ok := rows[want]
		if !ok {
			t.Fatalf("missing row %+v in %+v", want, rows)
		}
		if val.Flags != 0 || val.Scheme != L7SchemeNone || val.KeyPrefixlen != 56 {
			t.Fatalf("row %+v value=%+v, want a plain /56 passthrough row", want, val)
		}
	}
}

func rowKeys(rows []allowOutRow) map[lpmKeyV3]netPolicyValueV3 {
	out := make(map[lpmKeyV3]netPolicyValueV3, len(rows))
	for _, r := range rows {
		out[r.key] = r.val
	}
	return out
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

	var domains []string
	var l7 []L7Target
	for p := 1; p <= 9; p++ {
		domains = append(domains, "api.example.com:"+strconv.Itoa(p)+":tcp")
		l7 = append(l7, L7Target{Host: "203.0.113.10", Port: uint16(p), Scheme: L7SchemeHTTP})
	}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &domains}); err == nil {
		t.Fatal("nine domain port rules accepted")
	}
	if _, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7}); err == nil {
		t.Fatal("nine static IP L7 ports accepted")
	}
}

func TestBuildNetPolicyPlanPortRuleL7Conflicts(t *testing.T) {
	conflicts := []struct {
		name  string
		allow []string
		l7    []L7Target
	}{
		{"static ip same port", []string{"198.51.100.1:8443:tcp"},
			[]L7Target{{Host: "198.51.100.1", Port: 8443, Scheme: L7SchemeHTTPS}}},
		{"static ip default port", []string{"198.51.100.1:443:tcp"},
			[]L7Target{{Host: "198.51.100.1"}}},
		{"domain same port", []string{"api.example.com:443:tcp"},
			[]L7Target{{Host: "api.example.com", Port: 443, Scheme: L7SchemeHTTPS}}},
		{"domain default port", []string{"API.example.com:80:tcp"},
			[]L7Target{{Host: "api.example.com"}}},
	}
	for _, tc := range conflicts {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildNetPolicyPlan(MVMOptions{AllowOut: &tc.allow, L7AllowOut: &tc.l7})
			if err == nil || !strings.Contains(err.Error(), "conflicts with an L7 rule") {
				t.Fatalf("err=%v, want an L7 conflict", err)
			}
		})
	}

	ok := []struct {
		name  string
		allow []string
		l7    []L7Target
	}{
		{"udp on an L7 port", []string{"198.51.100.1:443:udp", "api.example.com:443:udp"},
			[]L7Target{{Host: "198.51.100.1"}, {Host: "api.example.com"}}},
		{"tcp on another port", []string{"198.51.100.1:22:tcp", "api.example.com:8443:tcp"},
			[]L7Target{{Host: "198.51.100.1"}, {Host: "api.example.com"}}},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &tc.allow, L7AllowOut: &tc.l7}); err != nil {
				t.Fatalf("buildNetPolicyPlan: %v", err)
			}
		})
	}
}

// TestPortRulesDoNotTriggerL3Allowed: only a plain any-port allow_out entry
// may mark an L7 host L3_ALLOWED; a port rule on the same host (or a wildcard
// port rule covering it) must not, or the companion /32 would open every port.
func TestPortRulesDoNotTriggerL3Allowed(t *testing.T) {
	allow := []string{"198.51.100.1:22:tcp", "api.example.com:8443:tcp", "*.example.com:53:udp"}
	l7 := []L7Target{{Host: "198.51.100.1"}, {Host: "api.example.com"}}
	plan, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow, L7AllowOut: &l7})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	for _, e := range plan.allowOutEntries {
		if e.flags&netPolicyFlagL3Allowed != 0 {
			t.Fatalf("static entry %+v marked L3_ALLOWED by a port rule", e)
		}
		for _, row := range expandAllowOutEntry(e) {
			if row.key.Prefixlen == 32 {
				t.Fatalf("any-port /32 row %+v emitted for an L7 host with only port rules", row.key)
			}
		}
	}
	for _, r := range plan.dnsAllowRules {
		if r.value.Flags&netPolicyFlagL3Allowed != 0 {
			t.Fatalf("domain rule %q marked L3_ALLOWED by a port rule", r.domain)
		}
	}
}

func TestDomainPortRuleSetUnionsWildcards(t *testing.T) {
	s := buildDomainPortRuleSet([]DomainPortRule{
		{Domain: "imap.qq.com", Ports: []PortRule{{Port: 993, Proto: unix.IPPROTO_TCP}}},
		{Domain: "*.qq.com", Ports: []PortRule{{Port: 465, Proto: unix.IPPROTO_TCP}}},
		{Domain: "*.mail.qq.com", Ports: []PortRule{{Proto: unix.IPPROTO_ICMP}}},
	})
	if got := s.lookup("IMAP.qq.com."); len(got) != 2 {
		t.Fatalf("imap.qq.com rules=%+v, want 993/tcp and 465/tcp", got)
	}
	if got := s.lookup("a.mail.qq.com"); len(got) != 2 {
		t.Fatalf("a.mail.qq.com rules=%+v, want 465/tcp and icmp", got)
	}
	if got := s.lookup("qq.com"); len(got) != 0 {
		t.Fatalf("apex rules=%+v, want none", got)
	}
}

func liveAllowRows(t *testing.T, ifindex uint32) map[lpmKeyV3]netPolicyValueV3 {
	t.Helper()
	live, err := dumpAllowOutMirror(ifindex)
	if err != nil {
		t.Fatalf("dump allow_out_v3: %v", err)
	}
	out := map[lpmKeyV3]netPolicyValueV3{}
	for _, e := range live {
		k, v, err := e.row()
		if err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

func TestPortRulesInstallAndLearn(t *testing.T) {
	const ifindex = uint32(94)
	newPolicyManagerTest(t, ifindex)

	allow := []string{"203.0.113.10/32:993:tcp", "imap.example.com:993:tcp", "*.example.com:465:tcp"}
	if err := applyPolicyPlan(ifindex, MVMOptions{AllowOut: &allow}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}
	static := ipToUint32(net.IPv4(203, 0, 113, 10))
	rows := liveAllowRows(t, ifindex)
	if len(rows) != 1 {
		t.Fatalf("rows=%+v, want only the static port row", rows)
	}
	if _, ok := rows[lpmKeyV3{Prefixlen: 56, IP: static, Port: htonsPort(993), Proto: ipprotoTCP}]; !ok {
		t.Fatalf("static port row missing: %+v", rows)
	}

	dns, err := dumpDNSAllowMirror(ifindex)
	if err != nil {
		t.Fatalf("dump dns_allow_v2: %v", err)
	}
	if len(dns) != 2 {
		t.Fatalf("dns_allow_v2=%+v, want a tracking entry per port-ruled domain", dns)
	}
	for _, e := range dns {
		if e.Flags != netPolicyFlagPortRule {
			t.Fatalf("tracking entry %+v, want flags=port-rule only", e)
		}
	}

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	if err := mgr.LearnDNS("imap.example.com", []DNSAnswer{{IP: net.ParseIP("198.51.100.20"), TTLSeconds: 600}}); err != nil {
		t.Fatalf("LearnDNS: %v", err)
	}
	learned := ipToUint32(net.IPv4(198, 51, 100, 20))
	rows = liveAllowRows(t, ifindex)
	for _, port := range []uint16{993, 465} {
		val, ok := rows[lpmKeyV3{Prefixlen: 56, IP: learned, Port: htonsPort(port), Proto: ipprotoTCP}]
		if !ok || val.ExpiresAtNS == 0 || val.Flags != 0 {
			t.Fatalf("learned port %d row=%+v ok=%v, want a TTL'd passthrough row", port, val, ok)
		}
	}
	if _, ok := rows[lpmKeyV3{Prefixlen: 32, IP: learned}]; ok {
		t.Fatal("a port-ruled domain installed an any-port /32 row")
	}
	if err := mgr.LearnDNS("other.test", []DNSAnswer{{IP: net.ParseIP("198.51.100.21"), TTLSeconds: 600}}); err == nil {
		t.Fatal("learned a name no rule covers")
	}

	// Removing the rules removes the rows, including learned ones.
	if err := applyPolicyPlan(ifindex, MVMOptions{}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}
	if rows := liveAllowRows(t, ifindex); len(rows) != 0 {
		t.Fatalf("rows=%+v left after the port rules were removed", rows)
	}
}

// TestPortRuleMeetsL7AtRuntime: an L7 domain resolving to an IP that also has
// a static tcp port rule on the L7 port writes both a /58 L7 row and a /56
// port row. The /58 lookup still sends TCP through CubeEgress, and the /56
// lookup can recover the L3 grant for fallback.
func TestPortRuleMeetsL7AtRuntime(t *testing.T) {
	const ifindex = uint32(95)
	newPolicyManagerTest(t, ifindex)

	allow := []string{"198.51.100.7:443:tcp"}
	l7 := []L7Target{{Host: "api.example.com", Port: 443, Scheme: L7SchemeHTTPS}}
	if err := applyPolicyPlan(ifindex, MVMOptions{AllowOut: &allow, L7AllowOut: &l7}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	if err := mgr.LearnDNS("api.example.com", []DNSAnswer{{IP: net.ParseIP("198.51.100.7"), TTLSeconds: 600}}); err != nil {
		t.Fatalf("LearnDNS: %v", err)
	}
	rows := liveAllowRows(t, ifindex)
	ip := ipToUint32(net.IPv4(198, 51, 100, 7))
	l7Key := lpmKeyV3{Prefixlen: 58, IP: ip, Port: htonsPort(443), Proto: ipprotoTCP}
	l7Val, ok := rows[l7Key]
	if !ok || l7Val.Flags&netPolicyFlagL7Required == 0 || l7Val.Scheme != L7SchemeHTTPS {
		t.Fatalf("L7 row=%+v ok=%v, want the L7 flag and https scheme", l7Val, ok)
	}
	portKey := lpmKeyV3{Prefixlen: 56, IP: ip, Port: htonsPort(443), Proto: ipprotoTCP}
	portVal, ok := rows[portKey]
	if !ok || portVal.Flags&netPolicyFlagL7Required != 0 {
		t.Fatalf("port row=%+v ok=%v, want a plain /56 passthrough row", portVal, ok)
	}
}

func TestPortRulesSnapshotRoundTripAndStaleDrop(t *testing.T) {
	const ifindex = uint32(96)
	newPolicyManagerTest(t, ifindex)

	allow := []string{"8.8.8.8", "203.0.113.10:993:tcp", "imap.example.com:993:tcp"}
	if err := applyPolicyPlan(ifindex, MVMOptions{AllowOut: &allow}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}
	portKey := lpmKeyV3{Prefixlen: 56, IP: ipToUint32(net.IPv4(203, 0, 113, 10)), Port: htonsPort(993), Proto: ipprotoTCP}

	// A restart keeps the port rules.
	restartProcess(t)
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	nPorts, nDomains := len(mgr.snap.AllowOutPorts), len(mgr.snap.DomainPortRules)
	mgr.mu.Unlock()
	if nPorts != 1 || nDomains != 1 {
		t.Fatalf("after restart AllowOutPorts=%d DomainPortRules=%d, want 1 and 1", nPorts, nDomains)
	}
	if _, ok := liveAllowRows(t, ifindex)[portKey]; !ok {
		t.Fatal("port row lost across a restart")
	}

	// Simulate an older binary having converged in between: it kept the
	// fields in Extra but bumped Generation. The port rules are dropped.
	path := policySnapshotPath(ifindex)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["generation"] = json.RawMessage("999")
	data, _ = json.Marshal(raw)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	restartProcess(t)
	mgr, err = GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	nPorts, nDomains = len(mgr.snap.AllowOutPorts), len(mgr.snap.DomainPortRules)
	mgr.mu.Unlock()
	if nPorts != 0 || nDomains != 0 {
		t.Fatalf("stale port rules kept: AllowOutPorts=%d DomainPortRules=%d", nPorts, nDomains)
	}
	rows := liveAllowRows(t, ifindex)
	if _, ok := rows[portKey]; ok {
		t.Fatal("stale port row still installed")
	}
	if _, ok := rows[lpmKeyV3{Prefixlen: 32, IP: ipToUint32(net.IPv4(8, 8, 8, 8))}]; !ok {
		t.Fatal("plain rule lost along with the stale port rules")
	}
}

func TestPortRulesAdoptFromLiveMaps(t *testing.T) {
	const ifindex = uint32(97)
	newPolicyManagerTest(t, ifindex)

	allow := []string{"203.0.113.10:993:tcp", "imap.example.com:993:tcp", "plain.example.com"}
	deny := []string{"0.0.0.0/0"}
	if err := applyPolicyPlan(ifindex, MVMOptions{AllowOut: &allow, DenyOut: &deny}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}
	if err := os.Remove(policySnapshotPath(ifindex)); err != nil {
		t.Fatal(err)
	}
	restartProcess(t)
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	ports := append([]AllowOutPortRule(nil), mgr.snap.AllowOutPorts...)
	domains := append([]DomainRule(nil), mgr.snap.DomainRules...)
	adopted := len(mgr.snap.AdoptedDynamic)
	mgr.mu.Unlock()
	if len(ports) != 1 || ports[0].IP != "203.0.113.10" || len(ports[0].Ports) != 1 ||
		ports[0].Ports[0] != (PortRule{Port: 993, Proto: unix.IPPROTO_TCP}) {
		t.Fatalf("adopted AllowOutPorts=%+v", ports)
	}
	if adopted != 0 {
		t.Fatalf("port row adopted as a dynamic leftover (%d)", adopted)
	}
	for _, d := range domains {
		if d.Domain == "imap.example.com" {
			t.Fatalf("port-rule tracking entry adopted as a plain domain rule: %+v", d)
		}
	}
	if len(domains) != 1 || domains[0].Domain != "plain.example.com" {
		t.Fatalf("adopted DomainRules=%+v", domains)
	}
}
