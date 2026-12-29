package cubevs

import (
	"errors"
	"fmt"
	"log"
	"math/bits"
	"os"
	"strings"
	"sync/atomic"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/rlimit"
)

const (
	typeNameU32           = "__u32"
	typeNameLPMKey        = "lpm_key_v3"
	typeNamePolicyValue   = "net_policy_value_v3"
	typeNameDNSAllowKey   = "dns_allow_key"
	typeNameDNSAllowValue = "dns_allow_value"
)

var (
	btfTypeU32           btf.Type
	btfTypeLPMKey        btf.Type
	btfTypePolicyValue   btf.Type
	btfTypeDNSAllowKey   btf.Type
	btfTypeDNSAllowValue btf.Type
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
	// DefaultProbeMark is reserved for Cubelet's internal probe sockets.
	DefaultProbeMark = 0xCE030000
)

var activeProbeMark atomic.Uint32

// ActiveProbeMark returns the probe SO_MARK resolved by Init so Cubelet stamps
// the same value the dataplane matches. Before Init it reports the default.
func ActiveProbeMark() uint32 {
	if mark := activeProbeMark.Load(); mark != 0 {
		return mark
	}
	return DefaultProbeMark
}

// resolveProbeMark picks a non-zero mark for Cubelet's internal probe sockets
// inside l7Mask that does not collide with either L7 mark under iptables/ip-rule
// masked matching. A zero mask or a mask with fewer than two bits has no room.
func resolveProbeMark(l7HTTP, l7HTTPS, l7Mask uint32) (mark, mask uint32, err error) {
	if bits.OnesCount32(l7Mask) < 2 {
		return 0, 0, fmt.Errorf("l7 mask %#x has no spare bits for internal probe mark", l7Mask) //nolint:err113
	}
	valid := func(cand uint32) bool {
		return cand != 0 && cand&^l7Mask == 0 &&
			cand&l7Mask != l7HTTP&l7Mask &&
			cand&l7Mask != l7HTTPS&l7Mask
	}
	for _, cand := range []uint32{DefaultProbeMark, 0xCE040000, 0xCE050000} {
		if valid(cand) {
			return cand, l7Mask, nil
		}
	}
	b0 := l7Mask & -l7Mask
	rest := l7Mask ^ b0
	b1 := rest & -rest
	for _, cand := range []uint32{b0, b1, b0 | b1} {
		if valid(cand) {
			return cand, l7Mask, nil
		}
	}
	return 0, 0, fmt.Errorf("no spare probe mark inside l7 mask %#x (http=%#x https=%#x)", l7Mask, l7HTTP, l7HTTPS) //nolint:err113
}

// resolveL7Marks returns the effective L7 mark values shared by the dataplane
// and iptables, applying shipped defaults for any field left at zero and
// validating the result: http must differ from https, and both may only set
// bits inside the mask.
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
		return 0, 0, 0, fmt.Errorf("l7 mark http %#x must differ from https %#x", http, https) //nolint:err113
	}
	if http&^mask != 0 || https&^mask != 0 {
		return 0, 0, 0, fmt.Errorf("l7 marks http %#x https %#x must set bits only within mask %#x", http, https, mask) //nolint:err113
	}
	return http, https, mask, nil
}

func rewriteConstants(vars map[string]*ebpf.VariableSpec, params Params) (uint32, error) {
	var err error
	l7HTTP, l7HTTPS, l7Mask, l7Err := resolveL7Marks(params)
	if l7Err != nil {
		return 0, l7Err
	}
	probeMark, probeMask, probeErr := resolveProbeMark(l7HTTP, l7HTTPS, l7Mask)
	if probeErr != nil {
		return 0, probeErr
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
	if v := vars[globalNameCubeProbeMark]; v != nil {
		err = errors.Join(err, v.Set(probeMark))
	}
	if v := vars[globalNameCubeProbeMarkMask]; v != nil {
		err = errors.Join(err, v.Set(probeMask))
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
	return probeMark, err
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

type dnsTailCallBinding struct {
	slot        uint32
	programName string
}

func dnsTailCallBindings() []dnsTailCallBinding {
	return []dnsTailCallBinding{
		{dnsTailCallParse, programNameDNSParseChunk},
		{dnsTailCallReverse, programNameDNSRevChunk},
		{dnsTailCallFinish, programNameDNSFinish},
		{dnsTailCallResponse, programNameDNSHandleResponse},
		{dnsTailCallResponseFinish, programNameDNSResponseFinish},
	}
}

// populateDNSTailCalls binds DNS tail-call slots to their BPF programs.
//
// map.h is shared by multiple BPF objects, so the dns_tail_calls jump table
// shows up in every spec. Each object only owns a subset of the tail-called
// programs (mvmtap owns the query pipeline, nodenic owns the response
// handler), so we register only the bindings the current spec can satisfy.
// The remaining slots get populated at runtime via refreshDNSTailCalls once
// the other objects have been loaded and pinned.
func populateDNSTailCalls(spec *ebpf.CollectionSpec) error {
	jumpTable, ok := spec.Maps[mapNameDNSTailCalls]
	if !ok {
		return nil
	}

	// Rebuild static contents so the object loads with a deterministic jump table.
	jumpTable.Contents = jumpTable.Contents[:0]
	for _, binding := range dnsTailCallBindings() {
		if _, ok := spec.Programs[binding.programName]; !ok {
			continue
		}
		jumpTable.Contents = append(jumpTable.Contents, ebpf.MapKV{
			Key:   binding.slot,
			Value: binding.programName,
		})
	}
	return nil
}

func isPinnedObjectNotExist(err error) bool {
	return err != nil && (errors.Is(err, os.ErrNotExist) || os.IsNotExist(err) || strings.Contains(err.Error(), "no such file or directory"))
}

func refreshDNSTailCalls() error {
	jumpTable, err := loadPinnedMap(mapNameDNSTailCalls)
	if err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) || isPinnedObjectNotExist(err) {
			return nil
		}
		return err
	}
	defer jumpTable.Close()

	for _, binding := range dnsTailCallBindings() {
		prog, err := ebpf.LoadPinnedProgram(pinPath(binding.programName), nil)
		if err != nil {
			// Programs are pinned by different objects (mvmtap owns the
			// query pipeline, nodenic owns the response handler), so a
			// missing pin just means the owning object hasn't been
			// loaded yet. A later refresh will fill the slot in.
			if isPinnedObjectNotExist(err) {
				continue
			}
			return fmt.Errorf("ebpf.LoadPinnedProgram failed: %w, name: %s", err, binding.programName)
		}

		if err := jumpTable.Update(&binding.slot, prog, ebpf.UpdateAny); err != nil {
			prog.Close()
			return fmt.Errorf("map.Update failed: %w, name: %s, slot: %d, program: %s", err, mapNameDNSTailCalls, binding.slot, binding.programName)
		}
		prog.Close()
	}
	return nil
}

func loadObject(params Params, loader func() (*ebpf.CollectionSpec, error), name string) (uint32, error) {
	opts := ebpf.CollectionOptions{
		Maps: ebpf.MapOptions{
			PinPath: bpfFSPath,
		},
	}

	spec, err := loader()
	if err != nil {
		return 0, fmt.Errorf("%s failed: %w", name, err)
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
		if iter.Type.TypeName() == typeNamePolicyValue {
			btfTypePolicyValue = iter.Type
		}
		if iter.Type.TypeName() == typeNameDNSAllowKey {
			btfTypeDNSAllowKey = iter.Type
		}
		if iter.Type.TypeName() == typeNameDNSAllowValue {
			btfTypeDNSAllowValue = iter.Type
		}
	}

	err = populateDNSTailCalls(spec)
	if err != nil {
		return 0, fmt.Errorf("%s populateDNSTailCalls failed: %w", name, err)
	}

	probeMark, err := rewriteConstants(spec.Variables, params)
	if err != nil {
		return 0, fmt.Errorf("%s rewriteConstants failed: %w", name, err)
	}

	obj, err := ebpf.NewCollectionWithOptions(spec, opts)
	if err != nil {
		return 0, fmt.Errorf("ebpf.NewCollectionWithOptions: %w", err)
	}
	defer obj.Close()

	if err := pinProgs(obj); err != nil {
		return 0, err
	}
	return probeMark, nil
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

// persistentPolicyGenerationExists reports whether a complete current-generation
// policy map set (both allow_out_v3 and dns_allow_v2) is pinned on bpffs.
//
// A half-pinned set (exactly one of the two) means a previous boot died between
// pinning the two maps. That orphan is an empty, not-yet-migrated map, so we
// remove it and report "no generation": Init then rebuilds a consistent pair
// and re-migrates from the legacy pins (which are still present in this
// scenario). Returning an error here instead would permanently brick startup —
// Init's recovery defer is only registered on the generationExists==false path,
// which an early error return skips, so the orphan would survive every restart.
func persistentPolicyGenerationExists() (bool, error) {
	allowExists, err := pinnedMapExists(MapNameAllowOutV3)
	if err != nil {
		return false, err
	}
	dnsExists, err := pinnedMapExists(MapNameDNSAllowV2)
	if err != nil {
		return false, err
	}
	if allowExists == dnsExists {
		return allowExists, nil
	}

	log.Printf("cubevs: incomplete policy map generation (%s exists=%t, %s exists=%t); removing orphaned pin and rebuilding",
		MapNameAllowOutV3, allowExists, MapNameDNSAllowV2, dnsExists)
	if allowExists {
		_ = os.Remove(pinPath(MapNameAllowOutV3)) // NOCC:Path Traversal()
	}
	if dnsExists {
		_ = os.Remove(pinPath(MapNameDNSAllowV2)) // NOCC:Path Traversal()
	}
	return false, nil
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
				_ = os.Remove(pinPath(MapNameDNSAllowV2)) // NOCC:Path Traversal()
			}
		}()
	}

	probeMark, err := loadObject(params, loadLocalgw, "loadLocalgw")
	if err != nil {
		return err
	}

	_, err = loadObject(params, loadMvmtap, "loadMvmtap")
	if err != nil {
		return err
	}
	if err := refreshDNSTailCalls(); err != nil {
		return err
	}

	_, err = loadObject(params, loadNodenic, "loadNodenic")
	if err != nil {
		return err
	}
	// Re-run refresh now that nodenic's response handler is pinned, so the
	// DNS_TAIL_CALL_RESPONSE slot owned by nodenic gets wired up at runtime.
	if err := refreshDNSTailCalls(); err != nil {
		return err
	}

	if err := pinIngressSessionsForCubeEgress(); err != nil {
		return fmt.Errorf("CubeEgress export pin failed: %w", err)
	}

	if !generationExists {
		if err := migratePersistentPolicyMaps(); err != nil {
			// The deferred cleanup above removes the new pins on error;
			// the legacy source pins are intentionally left for retry.
			return err
		}
	}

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

	activeProbeMark.Store(probeMark)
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
