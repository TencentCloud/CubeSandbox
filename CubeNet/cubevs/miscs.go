package cubevs

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/rlimit"
)

const (
	typeNameU32         = "__u32"
	typeNameLPMKey      = "lpm_key"
	typeNameLPMKeyV3    = "lpm_key_v3"
	typeNamePolicyValue = "net_policy_value_v3"
)

var (
	btfTypeU32         btf.Type
	btfTypeLPMKey      btf.Type
	btfTypeLPMKeyV3    btf.Type
	btfTypePolicyValue btf.Type
)

func init() {
	_ = rlimit.RemoveMemlock()
}

// Shipped defaults for the L7 skb->mark values. A zero Params field means
// "use the default"; deployments override via the install-time config.
const (
	defaultL7MarkHTTP  = 0xCE010000
	defaultL7MarkHTTPS = 0xCE020000
	defaultL7MarkMask  = 0xFFFF0000
)

// legacyDNSPins are bpffs pins from the retired DNS-learning datapath.
// Init unlinks them best-effort so upgrades leave no orphaned kernel maps or
// tail-call programs behind.
var legacyDNSPins = []string{
	"dns_allow",
	"dns_allow_v2",
	"dns_query_track",
	"dns_track_rl",
	"dns_events",
	"dns_tail_calls",
	"dns_parse_chunk",
	"dns_rev_chunk",
	"dns_finish",
	"dns_handle_response_prog",
	"dns_response_finish_prog",
}

// resolveL7Marks returns the effective L7 mark values shared by the dataplane
// and iptables, applying shipped defaults for any field left at zero and
// validating the result: http and https must be distinct and set
// bits only within mask.
func resolveL7Marks(p Params) (http, https, mask uint32, err error) {
	http, https, mask = p.L7MarkHTTP, p.L7MarkHTTPS, p.L7MarkMask
	if http == 0 {
		http = defaultL7MarkHTTP
	}
	if https == 0 {
		https = defaultL7MarkHTTPS
	}
	if mask == 0 {
		mask = defaultL7MarkMask
	}
	if http == https {
		return 0, 0, 0, fmt.Errorf("l7 marks http %#x and https %#x must be distinct", http, https) //nolint:err113
	}
	if http&^mask != 0 || https&^mask != 0 {
		return 0, 0, 0, fmt.Errorf("l7 marks http %#x and https %#x must set bits only within mask %#x", http, https, mask) //nolint:err113
	}
	return http, https, mask, nil
}

func rewriteConstants(vars map[string]*ebpf.VariableSpec, params Params) error {
	var err error
	l7HTTP, l7HTTPS, l7Mask, l7Err := resolveL7Marks(params)
	if l7Err != nil {
		return l7Err
	}
	if v := vars[globalNameCubeL7MarkHTTP]; v != nil {
		err = errors.Join(err, v.Set(l7HTTP))
	}
	if v := vars[globalNameCubeL7MarkHTTPS]; v != nil {
		err = errors.Join(err, v.Set(l7HTTPS))
	}
	if v := vars[globalNameCubeL7MarkMask]; v != nil {
		err = errors.Join(err, v.Set(l7Mask))
	}
	err = errors.Join(err, vars[globalNameMVMInnerIP].Set(ipToUint32(params.MVMInnerIP)))
	err = errors.Join(err, vars[globalNameMVMMacaddrP1].Set(hardwareAddrToUint32(params.MVMMacAddr)))
	err = errors.Join(err, vars[globalNameMVMMacaddrP2].Set(hardwareAddrToUint16(params.MVMMacAddr)))
	err = errors.Join(err, vars[globalNameMVMGatewayIP].Set(ipToUint32(params.MVMGatewayIP)))
	err = errors.Join(err, vars[globalNameCubegw0IP].Set(ipToUint32(params.Cubegw0IP)))
	err = errors.Join(err, vars[globalNameCubegw0Ifindex].Set(params.Cubegw0Ifindex))
	err = errors.Join(err, vars[globalNameCubegw0MacaddrP1].Set(hardwareAddrToUint32(params.Cubegw0MacAddr)))
	err = errors.Join(err, vars[globalNameCubegw0MacaddrP2].Set(hardwareAddrToUint16(params.Cubegw0MacAddr)))
	if v := vars[globalNameEgressSMacaddrP1]; v != nil {
		err = errors.Join(err, v.Set(hardwareAddrToUint32(params.EgressSrcMacAddr)))
	}
	if v := vars[globalNameEgressSMacaddrP2]; v != nil {
		err = errors.Join(err, v.Set(hardwareAddrToUint16(params.EgressSrcMacAddr)))
	}
	if v := vars[globalNameEgressDMacaddrP1]; v != nil {
		err = errors.Join(err, v.Set(hardwareAddrToUint32(params.EgressDstMacAddr)))
	}
	if v := vars[globalNameEgressDMacaddrP2]; v != nil {
		err = errors.Join(err, v.Set(hardwareAddrToUint16(params.EgressDstMacAddr)))
	}
	if v := vars[globalNameEgressRedirectFlags]; v != nil {
		err = errors.Join(err, v.Set(params.EgressRedirectFlags))
	}
	if v := vars[globalNameEgressIfindex]; v != nil {
		err = errors.Join(err, v.Set(params.EgressIfindex))
	}
	err = errors.Join(err, vars[globalNameNodeIP].Set(ipToUint32(params.NodeIP)))
	err = errors.Join(err, vars[globalNameNodeNetmask].Set(ipMaskToUint32(params.NodeIPMask)))
	err = errors.Join(err, vars[globalNameNodeIfindex].Set(params.NodeIfindex))
	err = errors.Join(err, vars[globalNameNodeMacaddrP1].Set(hardwareAddrToUint32(params.NodeMacAddr)))
	err = errors.Join(err, vars[globalNameNodeMacaddrP2].Set(hardwareAddrToUint16(params.NodeMacAddr)))
	err = errors.Join(err, vars[globalNameNodeGatewayMacaddrP1].Set(hardwareAddrToUint32(params.NodeGatewayMacAddr)))
	err = errors.Join(err, vars[globalNameNodeGatewayMacaddrP2].Set(hardwareAddrToUint16(params.NodeGatewayMacAddr)))
	return err
}

func pinProgs(obj *ebpf.Collection) error {
	for progName, prog := range obj.Programs {
		pinnedPath := pinPath(progName)
		_ = os.Remove(pinnedPath) // NOCC:Path Traversal()
		err := prog.Pin(pinnedPath)
		if err != nil {
			return fmt.Errorf("ebpf.Program.Pin failed: %w, name: %s", err, progName)
		}
	}
	return nil
}

func isPinnedObjectNotExist(err error) bool {
	return err != nil && (errors.Is(err, os.ErrNotExist) || os.IsNotExist(err) || strings.Contains(err.Error(), "no such file or directory"))
}

func loadObject(params Params, loader func() (*ebpf.CollectionSpec, error), name string) error {
	opts := ebpf.CollectionOptions{
		Maps: ebpf.MapOptions{
			PinPath: bpfFSPath,
		},
	}

	spec, err := loader()
	if err != nil {
		return fmt.Errorf("%s failed: %w", name, err)
	}

	btfSpec := spec.Types
	iter := btfSpec.Iterate()
	for iter.Next() {
		if iter.Type.TypeName() == typeNameU32 {
			btfTypeU32 = iter.Type
		}
		if iter.Type.TypeName() == typeNameLPMKey {
			btfTypeLPMKey = iter.Type
		}
		if iter.Type.TypeName() == typeNameLPMKeyV3 {
			btfTypeLPMKeyV3 = iter.Type
		}
		if iter.Type.TypeName() == typeNamePolicyValue {
			btfTypePolicyValue = iter.Type
		}
	}

	err = rewriteConstants(spec.Variables, params)
	if err != nil {
		return fmt.Errorf("%s rewriteConstants failed: %w", name, err)
	}

	obj, err := ebpf.NewCollectionWithOptions(spec, opts)
	if err != nil {
		return fmt.Errorf("ebpf.NewCollectionWithOptions: %w", err)
	}
	defer obj.Close()

	return pinProgs(obj)
}

func attachTCFilter(progName string, ifindex uint32, direction TCDirection) error {
	prog, err := ebpf.LoadPinnedProgram(pinPath(progName), nil)
	if err != nil {
		return fmt.Errorf("ebpf.LoadPinnedProgram failed: %w, name: %s", err, progName)
	}
	defer prog.Close()

	err = createQdisc(ifindex)
	if err != nil {
		return err
	}

	err = attachFilter(ifindex, uint32(prog.FD()), progName, direction)
	if err != nil {
		return err
	}
	return nil
}

// persistentPolicyGenerationExists reports whether the current-generation
// policy map (allow_out_v3) is already pinned on bpffs.
func persistentPolicyGenerationExists() (bool, error) {
	return pinnedMapExists(MapNameAllowOutV3)
}

func cleanupLegacyDNSPins() {
	for _, name := range legacyDNSPins {
		if err := os.Remove(pinPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("cubevs: best-effort unlink of legacy DNS pin %s failed: %v", name, err)
		}
	}
}

// Init should be called once before invoking any other CubeVS APIs.
func Init(params Params) (retErr error) {
	generationExists, err := persistentPolicyGenerationExists()
	if err != nil {
		return err
	}
	if !generationExists {
		defer func() {
			if retErr != nil {
				_ = os.Remove(pinPath(MapNameAllowOutV3)) // NOCC:Path Traversal()
			}
		}()
	}

	err = loadObject(params, loadLocalgw, "loadLocalgw")
	if err != nil {
		return err
	}

	err = loadObject(params, loadMvmtap, "loadMvmtap")
	if err != nil {
		return err
	}

	err = loadObject(params, loadNodenic, "loadNodenic")
	if err != nil {
		return err
	}

	if !generationExists {
		if err := migratePersistentPolicyMaps(); err != nil {
			// The deferred cleanup above removes the new pin on error;
			// the legacy source pins are intentionally left for retry.
			return err
		}
	}

	// Best-effort cleanup of retired DNS-learning bpffs pins from older releases.
	cleanupLegacyDNSPins()

	// attach TC filter to cube-dev
	err = attachTCFilter(programNameFromEnvoy, params.Cubegw0Ifindex, TCEgress)
	if err != nil {
		return err
	}

	if params.CubeRouterIfindex != 0 {
		// attach TC filter to cube-router
		err = attachTCFilter(programNameFromWorld, params.CubeRouterIfindex, TCEgress)
		if err != nil {
			return err
		}
	}

	// attach TC filter to eth0
	err = attachTCFilter(programNameFromWorld, params.NodeIfindex, TCIngress)
	if err != nil {
		return err
	}

	return nil
}

// AttachFilter attaches a BPF TC filter to the ingress path of the TAP device specified by ifindex.
func AttachFilter(ifindex uint32) error {
	prog, err := ebpf.LoadPinnedProgram(pinPath(programNameFromCube), nil)
	if err != nil {
		return fmt.Errorf("ebpf.LoadPinnedProgram failed: %w, name: %s", err, programNameFromCube)
	}
	defer prog.Close()

	err = createQdisc(ifindex)
	if err != nil {
		return err
	}

	err = attachFilter(ifindex, uint32(prog.FD()), programNameFromCube, TCIngress)
	if err != nil {
		return err
	}

	return initNetPolicy(ifindex)
}
