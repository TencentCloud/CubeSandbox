// Package cubevs is a library to manage CubeVS.
package cubevs

import (
	"errors"
	"net"
	"unsafe"

	"github.com/florianl/go-tc"
)

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target $GOARCH localgw ../src/localgw.bpf.c -- -I../vmlinux/$GOARCH
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target $GOARCH mvmtap  ../src/mvmtap.bpf.c  -- -I../vmlinux/$GOARCH
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target $GOARCH nodenic ../src/nodenic.bpf.c -- -I../vmlinux/$GOARCH

// Params is used to initialize CubeVS.
type Params struct {
	// IP and MAC address inside MVMs
	MVMInnerIP net.IP
	MVMMacAddr net.HardwareAddr
	// Gateway IP for MVMs
	MVMGatewayIP net.IP
	// Ifindex, IP and MAC address of the cubegw0 device (a.k.a cubedev)
	Cubegw0Ifindex uint32
	Cubegw0IP      net.IP
	Cubegw0MacAddr net.HardwareAddr
	// Ordinary egress L2 rewrite and redirect behavior.
	EgressSrcMacAddr    net.HardwareAddr
	EgressDstMacAddr    net.HardwareAddr
	EgressRedirectFlags uint64
	EgressIfindex       uint32
	// Ifindex and MAC address of the cube-router device. Ifindex 0 disables
	// cube-router hook attachment.
	CubeRouterIfindex uint32
	// Ifindex, IP and MAC address of Node itself
	NodeIfindex uint32
	NodeIP      net.IP
	NodeIPMask  net.IPMask
	NodeMacAddr net.HardwareAddr
	// MAC address of the Node gateway (next hop)
	NodeGatewayMacAddr net.HardwareAddr
	// L7 skb->mark values stamped by the dataplane and matched by the iptables
	// TPROXY rules. Zero means "use the shipped default"; override from the
	// install-time config shared with the iptables init script.
	L7MarkHTTP  uint32
	L7MarkHTTPS uint32
	L7MarkMask  uint32
}

// TAPDevice contains info about a TAP device.
type TAPDevice struct {
	IP           net.IP
	ID           string
	Ifindex      int
	LastActiveNS uint64
}

// mvmMetadata mirrors struct mvm_meta on the BPF side (128 bytes total).
// PolicyVersion is the per-sandbox network-policy generation; the datapath
// compares it against the copy cached in each nat_session to decide whether an
// established flow needs re-evaluating. Version is a different thing entirely
// (TAP generation, part of session_key) and must not be reused for it.
type mvmMetadata struct {
	Version        uint32
	IP             uint32
	UUID           [64]byte
	DNSPolicyFlags uint8 // Unused; retained for pinned map ABI.
	Reserved0      [3]uint8
	PolicyVersion  uint32
	LastActiveNS   uint64
	Reserved       [40]uint8
}

// TCDirection is used to specified attach point of a TC filter.
type TCDirection uint32

const (
	// TCIngress attaches TC filter to the ingress path.
	TCIngress = TCDirection(tc.HandleMinIngress)
	// TCEgress attaches TC filter to the egress path.
	TCEgress = TCDirection(tc.HandleMinEgress)
	// BPFRedirectFlagIngress redirects packets to the peer device ingress path.
	BPFRedirectFlagIngress uint64 = 1
)

// MVMPort is used to store and retrieve port mapping.
// The struct layout should be exactly the same as BPF side.
type MVMPort struct {
	Ifindex    uint32
	ListenPort uint16
	Reserved   uint16
}

type lpmKey struct {
	Prefixlen uint32
	IP        uint32
}

// l7PortEntry holds a port in the byte order of lpmKeyV3, unlike L7Port.
type l7PortEntry struct {
	Port   uint16 // network byte order
	Scheme uint8
}

// netPolicyValueV2 mirrors struct net_policy_value_v2 on the BPF side. This is
// the legacy 16-byte layout, read only when migrating a pre-v3 allow_out_v2
// map to allow_out_v3; the current dataplane uses netPolicyValueV3.
type netPolicyValueV2 struct {
	ExpiresAtNS uint64
	Flags       uint8
	Reserved    [7]uint8
}

// lpmKeyV3 mirrors struct lpm_key_v3 on the BPF side. IP and port are
// in network byte order; the datapath looks up at /56, so a single
// longest-prefix lookup resolves exact (ip, port, proto) (prefixlen 56; L7
// and port-scoped rows), legacy exact (ip, port) (prefixlen 48; L7 rows from
// older releases), ip-only (prefixlen 32), or ip/mask
// (prefixlen < 32) rules. Proto is an IPPROTO_* value and is 0 for rows
// shorter than /56. Pad keeps the LPM data payload 4-byte aligned.
type lpmKeyV3 struct {
	Prefixlen uint32
	IP        uint32
	Port      uint16
	Proto     uint8
	Pad       uint8
}

// netPolicyValueV3 mirrors struct net_policy_value_v3 on the BPF side.
// Unlike netPolicyValueV2, the port lives in the key, so the scheme is
// resolved at insert time and stored directly here. KeyPrefixlen records
// the prefixlen of the key this value was written under: LPM lookups are
// longest-prefix, so writers merging with an existing entry for the EXACT
// same key must compare it against their key's prefixlen first.
type netPolicyValueV3 struct {
	ExpiresAtNS  uint64
	Flags        uint8
	Scheme       uint8
	KeyPrefixlen uint8
	Reserved     [5]uint8
}

const (
	// max length of MVM ID.
	maxIDLength = 64
	// Maximum domain length (RFC 1035 wire form). Kept for domain name validation.
	maxDNSNameLen = 256
	// Network policy flags. Must match src/cubevs.h.
	netPolicyFlagL7Required = 1 << 0
	// netPolicyFlagL3Allowed marks an IP host present in both plain allow_out
	// and an L7 rule, so expandAllowOutEntry emits the plain /32 any-port entry
	// alongside the L7 /56 entries. Must match src/cubevs.h.
	netPolicyFlagL3Allowed = 1 << 1
	// netPolicyFlagL7Sentinel distinguishes wildcard TCP steering from IP rules.
	netPolicyFlagL7Sentinel = 1 << 2
	// L7 scheme values in net_policy_value_v3.
	// Must match L7_SCHEME_* in src/cubevs.h.
	L7SchemeNone  uint8 = 0
	L7SchemeHTTP  uint8 = 1
	L7SchemeHTTPS uint8 = 2
	// Network policy value marker. Must match src/cubevs.h.
	netPolicyValueStatic = 1
	// Session packet classes. Must match enum packet_class in src/session.h.
	packetClassSNAT        = uint8(0)
	packetClassL7Proxy     = uint8(1)
	packetClassPortMapping = uint8(2)
	packetClassHairpin     = uint8(3)
	// programs that power CubeVS.
	programNameFromEnvoy = "from_envoy"
	programNameFromCube  = "from_cube"
	programNameFromWorld = "from_world"

	// MapNameIfindexToMVMMetadata and the following are maps created by CubeVS.
	MapNameIfindexToMVMMetadata = "ifindex_to_mvmmeta"
	MapNameMVMIPToIfindex       = "mvmip_to_ifindex"
	MapNameRemotePortMapping    = "remote_port_mapping"
	MapNameLocalPortMapping     = "local_port_mapping"
	MapNameSandboxMetrics       = "sandbox_metrics"
	// MapNameAllowOut is the cube-v0.2.0 legacy migration source.
	MapNameAllowOut   = "allow_out"
	MapNameAllowOutV2 = "allow_out_v2" // legacy 16-byte policy value
	MapNameAllowOutV3 = "allow_out_v3" // current 16-byte policy value
	MapNameDenyOut    = "deny_out"

	MapNameGlobalDenyOut = "global_deny_out"
	MapNameDirectNeigh   = "direct_neigh" // direct-mode on-link neighbor trigger/cache
	// constants referenced by BPF programs.
	globalNameMVMInnerIP           = "mvm_inner_ip"
	globalNameMVMMacaddrP1         = "mvm_macaddr_p1"
	globalNameMVMMacaddrP2         = "mvm_macaddr_p2"
	globalNameMVMGatewayIP         = "mvm_gateway_ip"
	globalNameCubegw0IP            = "cubegw0_ip"
	globalNameCubegw0Ifindex       = "cubegw0_ifindex"
	globalNameCubegw0MacaddrP1     = "cubegw0_macaddr_p1"
	globalNameCubegw0MacaddrP2     = "cubegw0_macaddr_p2"
	globalNameEgressSMacaddrP1     = "egress_smacaddr_p1"
	globalNameEgressSMacaddrP2     = "egress_smacaddr_p2"
	globalNameEgressDMacaddrP1     = "egress_dmacaddr_p1"
	globalNameEgressDMacaddrP2     = "egress_dmacaddr_p2"
	globalNameEgressRedirectFlags  = "egress_redirect_flags"
	globalNameEgressIfindex        = "egress_ifindex"
	globalNameNodeIP               = "nodenic_ip"
	globalNameNodeNetmask          = "nodenic_netmask"
	globalNameNodeIfindex          = "nodenic_ifindex"
	globalNameNodeMacaddrP1        = "nodenic_macaddr_p1"
	globalNameNodeMacaddrP2        = "nodenic_macaddr_p2"
	globalNameNodeGatewayMacaddrP1 = "nodegw_macaddr_p1"
	globalNameNodeGatewayMacaddrP2 = "nodegw_macaddr_p2"
	globalNameCubeL7MarkHTTP       = "cube_l7_mark_http"
	globalNameCubeL7MarkHTTPS      = "cube_l7_mark_https"
	globalNameCubeL7MarkMask       = "cube_l7_mark_mask"
	// for TC.
	tcFlagDirectAction        = 1
	tcFilterHandle            = 1
	tcFilterPriority          = 1
	tcHandleClsact            = tc.HandleIngress
	tcHandleMajMask    uint32 = 0xFFFF0000
	tcHandleMinMask    uint32 = 0x0000FFFF
	tcAttrKindBPF             = "bpf"
	tcAttrKindClsact          = "clsact"
)

// Errors that will be returned to upper layer.
var (
	// ErrTooLong is returned when the provided MVM ID is too long.
	ErrTooLong = errors.New("MVM ID is too long")
)

func _() {
	{
		// static assert, make sure MVMIdentity is of size 128
		var arr [128]struct{}
		var obj mvmMetadata
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]   // error if size > 128
		_ = arr[size-128] // error if size < 128
	}

	{
		// static assert, make sure MVMPort is of size 8
		var arr [8]struct{}
		var obj MVMPort
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1] // error if size > 8
		_ = arr[size-8] // error if size < 8
	}

	{
		// static assert, make sure snatIP is of size 16
		var arr [16]struct{}
		var obj snatIP
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]  // error if size > 16
		_ = arr[size-16] // error if size < 16
	}

	{
		// static assert, make sure SessionKey is of size 20
		var arr [20]struct{}
		var obj sessionKey
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]  // error if size > 20
		_ = arr[size-20] // error if size < 20
	}

	{
		// static assert, make sure NATSession is of size 64
		var arr [64]struct{}
		var obj natSession
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]  // error if size > 64
		_ = arr[size-64] // error if size < 64
	}

	{
		// static assert, make sure IngressSession is of size 16
		var arr [16]struct{}
		var obj ingressSessionValue
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]  // error if size > 16
		_ = arr[size-16] // error if size < 16
	}

	{
		// static assert, make sure LpmKey is of size 8
		var arr [8]struct{}
		var obj lpmKey
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1] // error if size > 8
		_ = arr[size-8] // error if size < 8
	}

	{
		// static assert, make sure LpmKeyV3 is of size 12
		var arr [12]struct{}
		var obj lpmKeyV3
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]  // error if size > 12
		_ = arr[size-12] // error if size < 12
	}

	{
		// static assert, make sure netPolicyValueV3 is of size 16
		var arr [16]struct{}
		var obj netPolicyValueV3
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]
		_ = arr[size-16]
	}

	{
		// static assert, make sure netPolicyValueV2 is of size 16
		var arr [16]struct{}
		var obj netPolicyValueV2
		const size = unsafe.Sizeof(obj)
		_ = arr[size-1]  // error if size > 16
		_ = arr[size-16] // error if size < 16
	}
}
