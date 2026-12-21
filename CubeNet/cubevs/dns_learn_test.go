package cubevs

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target $GOARCH dnslearn ../src/dns_learn_test.bpf.c -- -I../vmlinux/$GOARCH

import (
	"encoding/binary"
	"net"
	"testing"

	"github.com/cilium/ebpf"
)

const dnsLearnTestCaseLen = 16

type dnsLearnTestEnv struct {
	program        *ebpf.Program
	allowOut       *ebpf.Map
	switchMap      *ebpf.Map
	allowInnerSpec *ebpf.MapSpec
}

func loadDNSLearnTestEnv(t *testing.T) *dnsLearnTestEnv {
	t.Helper()

	spec, err := loadDnslearn()
	if err != nil {
		t.Fatalf("load dns learn test spec: %v", err)
	}
	allowSpec := spec.Maps["allow_out_v3"]
	if allowSpec == nil || allowSpec.InnerMap == nil {
		t.Fatal("allow_out_v3 map spec or inner template missing")
	}
	allowInnerSpec := allowSpec.InnerMap.Copy()

	for name, mapSpec := range spec.Maps {
		switch name {
		case ".rodata", "allow_out_v3", "dns_learn_ipchk":
			mapSpec.Pinning = ebpf.PinNone
		default:
			delete(spec.Maps, name)
		}
	}

	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF dns learn test unavailable: %v", err)
		}
		t.Fatalf("load dns learn test collection: %v", err)
	}
	t.Cleanup(coll.Close)

	env := &dnsLearnTestEnv{
		program:        coll.Programs["test_dns_learn_query_allowed"],
		allowOut:       coll.Maps["allow_out_v3"],
		switchMap:      coll.Maps["dns_learn_ipchk"],
		allowInnerSpec: allowInnerSpec,
	}
	if env.program == nil || env.allowOut == nil || env.switchMap == nil {
		t.Fatal("loaded dns learn program or maps missing")
	}
	return env
}

func (env *dnsLearnTestEnv) setSwitch(t *testing.T, enabled bool) {
	t.Helper()
	key := uint32(0)
	value := uint8(0)
	if enabled {
		value = 1
	}
	if err := env.switchMap.Put(&key, &value); err != nil {
		t.Fatalf("set dns_learn_ipchk: %v", err)
	}
}

func (env *dnsLearnTestEnv) attachAllowInner(t *testing.T, ifindex uint32) *ebpf.Map {
	t.Helper()
	innerSpec := env.allowInnerSpec.Copy()
	innerSpec.Name = "allow_dns"
	innerSpec.Pinning = ebpf.PinNone
	inner, err := ebpf.NewMap(innerSpec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF LPM trie unavailable: %v", err)
		}
		t.Fatalf("create allow inner map: %v", err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	if err := env.allowOut.Put(&ifindex, inner); err != nil {
		t.Fatalf("attach allow inner map: %v", err)
	}
	return inner
}

func (env *dnsLearnTestEnv) allowed(t *testing.T, ifindex, daddr uint32) bool {
	t.Helper()
	buf := make([]byte, dnsLearnTestCaseLen)
	binary.LittleEndian.PutUint32(buf[0:4], ifindex)
	binary.LittleEndian.PutUint32(buf[4:8], daddr)
	ret, out, err := env.program.Test(buf)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF dns learn test-run unavailable: %v", err)
		}
		t.Fatalf("run dns learn helper: %v", err)
	}
	if int(int32(ret)) != 0 {
		t.Fatalf("helper returned %d, want TC_ACT_OK", int32(ret))
	}
	if len(out) < 9 {
		t.Fatalf("helper output too short: %d", len(out))
	}
	return out[8] != 0
}

func TestDNSLearnQueryAllowedHelper(t *testing.T) {
	env := loadDNSLearnTestEnv(t)
	ifindex := uint32(42)
	daddr := ipToUint32(net.ParseIP("203.0.113.53"))
	udp56 := lpmKeyV3{Prefixlen: 56, IP: daddr, Port: htons(53), Proto: ipprotoUDP}
	tcp56 := lpmKeyV3{Prefixlen: 56, IP: daddr, Port: htons(53), Proto: ipprotoTCP}
	cidr32 := lpmKeyV3{Prefixlen: 32, IP: daddr}
	legacy48 := lpmKeyV3{Prefixlen: 48, IP: daddr, Port: htons(53)}

	t.Run("switch off keeps legacy learning", func(t *testing.T) {
		env.setSwitch(t, false)
		if !env.allowed(t, ifindex, daddr) {
			t.Fatal("switch off must allow learning without a /56 row")
		}
	})

	env.setSwitch(t, true)

	t.Run("no inner map", func(t *testing.T) {
		if env.allowed(t, ifindex, daddr) {
			t.Fatal("switch on without allow_out_v3 must skip learning")
		}
	})

	inner := env.attachAllowInner(t, ifindex)

	t.Run("static /56 udp", func(t *testing.T) {
		if err := inner.Put(&udp56, &netPolicyValueV3{KeyPrefixlen: 56}); err != nil {
			t.Fatal(err)
		}
		if !env.allowed(t, ifindex, daddr) {
			t.Fatal("static /56 (resolver, 53, UDP) must authorize learning")
		}
	})

	t.Run("/32 fallback", func(t *testing.T) {
		if err := inner.Delete(&udp56); err != nil {
			t.Fatal(err)
		}
		if err := inner.Put(&cidr32, &netPolicyValueV3{KeyPrefixlen: 32}); err != nil {
			t.Fatal(err)
		}
		if env.allowed(t, ifindex, daddr) {
			t.Fatal("/32 fallback must not authorize learning")
		}
	})

	t.Run("/48 fallback", func(t *testing.T) {
		if err := inner.Delete(&cidr32); err != nil {
			t.Fatal(err)
		}
		if err := inner.Put(&legacy48, &netPolicyValueV3{KeyPrefixlen: 48}); err != nil {
			t.Fatal(err)
		}
		if env.allowed(t, ifindex, daddr) {
			t.Fatal("/48 fallback must not authorize learning")
		}
	})

	t.Run("learned row", func(t *testing.T) {
		if err := inner.Delete(&legacy48); err != nil {
			t.Fatal(err)
		}
		if err := inner.Put(&udp56, &netPolicyValueV3{KeyPrefixlen: 56, ExpiresAtNS: 1 << 62}); err != nil {
			t.Fatal(err)
		}
		if env.allowed(t, ifindex, daddr) {
			t.Fatal("DNS-learned /56 row must not authorize learning")
		}
	})

	t.Run("tcp/53 only", func(t *testing.T) {
		if err := inner.Delete(&udp56); err != nil {
			t.Fatal(err)
		}
		if err := inner.Put(&tcp56, &netPolicyValueV3{KeyPrefixlen: 56}); err != nil {
			t.Fatal(err)
		}
		if env.allowed(t, ifindex, daddr) {
			t.Fatal("TCP/53 /56 row must not authorize UDP DNS learning")
		}
	})
}
