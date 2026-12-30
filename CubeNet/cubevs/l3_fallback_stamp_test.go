package cubevs

import (
	"net"
	"testing"

	"github.com/cilium/ebpf"
)

const l3FallbackAllow = uint8(1)

type l3FallbackStampTestEnv struct {
	fromCube       *ebpf.Program
	mvmMetadata    *ebpf.Map
	allowOut       *ebpf.Map
	denyOut        *ebpf.Map
	ingress        *ebpf.Map
	allowInnerSpec *ebpf.MapSpec
	denyInnerSpec  *ebpf.MapSpec
}

func loadL3FallbackStampTestEnv(t *testing.T) *l3FallbackStampTestEnv {
	t.Helper()

	spec, err := loadMvmtap()
	if err != nil {
		t.Fatalf("load mvmtap spec: %v", err)
	}
	allowSpec := spec.Maps["allow_out_v3"]
	denySpec := spec.Maps["deny_out"]
	if allowSpec == nil || allowSpec.InnerMap == nil || denySpec == nil || denySpec.InnerMap == nil {
		t.Fatal("allow_out_v3 or deny_out map specs missing")
	}
	allowInnerSpec := allowSpec.InnerMap.Copy()
	denyInnerSpec := denySpec.InnerMap.Copy()

	for name := range spec.Programs {
		if name != "from_cube" {
			delete(spec.Programs, name)
		}
	}
	for _, mapSpec := range spec.Maps {
		mapSpec.Pinning = ebpf.PinNone
		switch mapSpec.Type {
		case ebpf.Hash, ebpf.LRUHash, ebpf.PerCPUHash:
			mapSpec.MaxEntries = 64
		}
	}

	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF L3 fallback stamp test unavailable: %v", err)
		}
		t.Fatalf("load mvmtap stamp test collection: %v", err)
	}
	t.Cleanup(coll.Close)

	env := &l3FallbackStampTestEnv{
		fromCube:       coll.Programs["from_cube"],
		mvmMetadata:    coll.Maps["ifindex_to_mvmmeta"],
		allowOut:       coll.Maps["allow_out_v3"],
		denyOut:        coll.Maps["deny_out"],
		ingress:        coll.Maps["ingress_sessions"],
		allowInnerSpec: allowInnerSpec,
		denyInnerSpec:  denyInnerSpec,
	}
	if env.fromCube == nil || env.mvmMetadata == nil || env.allowOut == nil ||
		env.denyOut == nil || env.ingress == nil {
		t.Fatal("mvmtap stamp test program or maps missing")
	}
	return env
}

func (env *l3FallbackStampTestEnv) newInner(t *testing.T, spec *ebpf.MapSpec, name string) *ebpf.Map {
	t.Helper()
	innerSpec := spec.Copy()
	innerSpec.Name = name
	innerSpec.Pinning = ebpf.PinNone
	inner, err := ebpf.NewMap(innerSpec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF policy map unavailable: %v", err)
		}
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	return inner
}

func (env *l3FallbackStampTestEnv) attachPolicy(t *testing.T, allow, deny bool) (*ebpf.Map, *ebpf.Map) {
	t.Helper()
	ifindex := uint32(0)
	var allowInner, denyInner *ebpf.Map
	if allow {
		allowInner = env.newInner(t, env.allowInnerSpec, "stamp_allow")
		if err := env.allowOut.Put(&ifindex, allowInner); err != nil {
			t.Fatalf("attach allow map: %v", err)
		}
	}
	if deny {
		denyInner = env.newInner(t, env.denyInnerSpec, "stamp_deny")
		if err := env.denyOut.Put(&ifindex, denyInner); err != nil {
			t.Fatalf("attach deny map: %v", err)
		}
	}
	return allowInner, denyInner
}

// TestMvmtapCreateStampsL3Fallback checks the first L7 SYN: from_cube creates
// the ingress session and writes l3_fallback from the /56 L3 lookup.
func TestMvmtapCreateStampsL3Fallback(t *testing.T) {
	sandboxIP := ipToUint32(net.ParseIP("192.168.4.12"))
	targetIP := ipToUint32(net.ParseIP("198.51.100.20"))
	targetPort := htons(443)
	sourcePort := htons(12345)

	tests := []struct {
		name         string
		companion32  bool
		denyAll      bool
		wantFallback uint8
	}{
		{name: "shared IP with /32 companion", companion32: true, wantFallback: l3FallbackAllow},
		{name: "default allow", wantFallback: l3FallbackAllow},
		{name: "L7 only under deny-all", denyAll: true, wantFallback: 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := loadL3FallbackStampTestEnv(t)
			ifindex := uint32(0)
			meta := mvmMetadata{IP: sandboxIP}
			if err := env.mvmMetadata.Put(&ifindex, &meta); err != nil {
				t.Fatalf("register sandbox metadata: %v", err)
			}

			allowInner, denyInner := env.attachPolicy(t, true, test.denyAll)
			if err := allowInner.Put(&lpmKeyV3{
				Prefixlen: 58, IP: targetIP, Port: targetPort, Proto: ipprotoTCP,
			}, &netPolicyValueV3{
				Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS, KeyPrefixlen: 58,
			}); err != nil {
				t.Fatalf("insert L7 row: %v", err)
			}
			if test.companion32 {
				if err := allowInner.Put(&lpmKeyV3{Prefixlen: 32, IP: targetIP}, &netPolicyValueV3{
					KeyPrefixlen: 32,
				}); err != nil {
					t.Fatalf("insert /32 companion: %v", err)
				}
			}
			if test.denyAll {
				denyKey := lpmKey{Prefixlen: 0, IP: 0}
				denyValue := uint32(1)
				if err := denyInner.Put(&denyKey, &denyValue); err != nil {
					t.Fatalf("insert deny-all: %v", err)
				}
			}

			packet := ipv4TCPPacket(
				net.ParseIP("192.168.4.12"),
				net.ParseIP("198.51.100.20"),
				12345,
				443,
				0x02,
			)
			ret, _, err := env.fromCube.Test(packet)
			if err != nil {
				if bpfTestUnavailable(err) {
					t.Skipf("kernel BPF mvmtap test-run unavailable: %v", err)
				}
				t.Fatalf("run from_cube: %v", err)
			}
			if ret != tcActRedirect {
				t.Fatalf("from_cube returned %d, want TC_ACT_REDIRECT", ret)
			}

			key := sessionKey{
				SourceIP:   targetIP,
				TargetIP:   sandboxIP,
				SourcePort: targetPort,
				TargetPort: sourcePort,
				Protocol:   ipprotoTCP,
			}
			var got ingressSessionValue
			if err := env.ingress.Lookup(&key, &got); err != nil {
				t.Fatalf("lookup ingress session: %v", err)
			}
			if got.L3Fallback != test.wantFallback {
				t.Fatalf("l3_fallback=%d, want %d", got.L3Fallback, test.wantFallback)
			}
		})
	}
}
