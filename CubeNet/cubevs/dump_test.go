package cubevs

import (
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSessionClassificationStrings(t *testing.T) {
	for _, tt := range []struct {
		value uint8
		want  string
	}{
		{packetClassSNAT, "snat"},
		{packetClassL7Proxy, "l7_proxy"},
		{packetClassPortMapping, "port_mapping"},
		{9, "unknown(9)"},
	} {
		if got := packetClassToString(tt.value); got != tt.want {
			t.Fatalf("packetClassToString(%d)=%q, want %q", tt.value, got, tt.want)
		}
	}

	for _, tt := range []struct {
		value uint8
		want  string
	}{
		{L7SchemeNone, "none"},
		{L7SchemeHTTP, "http"},
		{L7SchemeHTTPS, "https"},
		{9, "unknown(9)"},
	} {
		if got := l7SchemeToString(tt.value); got != tt.want {
			t.Fatalf("l7SchemeToString(%d)=%q, want %q", tt.value, got, tt.want)
		}
	}
}

func TestBusinessMapNamesReturnsCopy(t *testing.T) {
	names := BusinessMapNames()
	if len(names) == 0 {
		t.Fatal("BusinessMapNames returned empty list")
	}

	names[0] = "mutated"
	if got := BusinessMapNames()[0]; got == "mutated" {
		t.Fatal("BusinessMapNames returned shared backing array")
	}
}

func TestNormalizeBusinessMapNames(t *testing.T) {
	got, err := normalizeBusinessMapNames([]string{
		MapNameDenyOut,
		MapNameDenyOut,
		MapNameAllowOutV3,
	})
	if err != nil {
		t.Fatalf("normalizeBusinessMapNames returned error: %v", err)
	}

	want := []string{MapNameDenyOut, MapNameAllowOutV3}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeBusinessMapNames()=%v, want %v", got, want)
	}
}

func TestNormalizeBusinessMapNamesAll(t *testing.T) {
	got, err := normalizeBusinessMapNames([]string{"all"})
	if err != nil {
		t.Fatalf("normalizeBusinessMapNames returned error: %v", err)
	}
	if !reflect.DeepEqual(got, BusinessMapNames()) {
		t.Fatalf("normalizeBusinessMapNames(all)=%v, want all business maps", got)
	}
}

func TestDumpSessionKey(t *testing.T) {
	key := sessionKey{
		SourceIP:   ipToUint32([]byte{10, 0, 0, 2}),
		TargetIP:   ipToUint32([]byte{8, 8, 8, 8}),
		SourcePort: htons(12345),
		TargetPort: htons(443),
		Version:    7,
		Protocol:   unix.IPPROTO_TCP,
	}

	got := dumpSessionKey(key)
	if got.SourceIP != "10.0.0.2" || got.TargetIP != "8.8.8.8" {
		t.Fatalf("dumpSessionKey IPs=%s->%s, want 10.0.0.2->8.8.8.8", got.SourceIP, got.TargetIP)
	}
	if got.SourcePort != 12345 || got.TargetPort != 443 {
		t.Fatalf("dumpSessionKey ports=%d->%d, want 12345->443", got.SourcePort, got.TargetPort)
	}
	if got.ProtocolName != "tcp" {
		t.Fatalf("ProtocolName=%q, want tcp", got.ProtocolName)
	}
}

func TestDumpL7SentinelAndIPRules(t *testing.T) {
	const ifindex = 432
	pinPolicyMaps(t, ifindex)
	allow := []string{"0.0.0.0/0", "api.example.com:9080:http"}
	l7 := []L7Target{{Host: "192.0.2.55", Port: 8443, Scheme: L7SchemeHTTPS}}
	if err := applyNetPolicy(ifindex, MVMOptions{AllowOut: &allow, L7AllowOut: &l7}); err != nil {
		t.Fatal(err)
	}
	info, err := mustInner(t, MapNameAllowOutV3, ifindex).Info()
	if err != nil {
		t.Fatal(err)
	}
	id, _ := info.ID()
	entries, err := dumpPolicyInnerMap(uint32(id), 1)
	if err != nil || len(entries) != 3 {
		t.Fatalf("entries=%+v err=%v", entries, err)
	}
	for _, e := range entries {
		switch e.CIDR {
		case "0.0.0.0/56:9080:tcp":
			if !e.L7Sentinel || !e.L7Required || !e.Static || len(e.Ports) != 1 || e.Ports[0] != (L7PortEntryDump{Port: 9080, Scheme: "http"}) {
				t.Errorf("invalid sentinel dump: %+v", e)
			}
		case "192.0.2.55/56:8443:tcp":
			if e.L7Sentinel || !e.L7Required || len(e.Ports) != 1 || e.Ports[0] != (L7PortEntryDump{Port: 8443, Scheme: "https"}) {
				t.Errorf("invalid IP-specific dump: %+v", e)
			}
		case "0.0.0.0/0":
			if e.L7Sentinel || e.L7Required {
				t.Errorf("invalid /0 dump: %+v", e)
			}
		default:
			t.Errorf("unexpected entry: %+v", e)
		}
	}
}
