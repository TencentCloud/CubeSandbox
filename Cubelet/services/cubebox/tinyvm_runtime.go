// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/hashicorp/go-multierror"
	"github.com/opencontainers/runtime-spec/specs-go"
	networktypes "github.com/tencentcloud/CubeSandbox/Cubelet/network/types"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/tinyvm/sandswapclient"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/vishvananda/netlink"
)

// The tinyvm runtime: a Sandswap-backed sandbox. It is to the cube runtime
// what runc is — a runtime the cubebox service handles on its own branch,
// outside the shared create/destroy workflow — but it owns no VM at all.
// A sandbox is a SandFS directory on the node's Sandswap instance; commands
// attach it to a pooled tinyVM for a few milliseconds. What Cubelet does
// here is the control plane: create and destroy the SandFS and its Sandswap
// agent, keep the binding, and give the sandbox an address CubeProxy can
// dial (the node facade listens on it and speaks envd's protocol).
//
// Sandswap is a separate process reached over its documented HTTP API;
// nothing here depends on Sandswap code.

const (
	// tinyvmRuntimeType is the runtime_type of the `tinyvm` entry in the
	// cubebox runtimes map. It deliberately does not start with
	// "io.containerd.cube", so IsCubeRuntime is false and Create/Destroy
	// take the non-cube branch.
	tinyvmRuntimeType = "io.cubelet.tinyvm.v1"

	// AnnotationTinyVMSandswapTemplate carries, on a create request, the
	// Sandswap template ref ("name:version") the sandbox's SandFS is created
	// from. CubeMaster copies it from the template record.
	AnnotationTinyVMSandswapTemplate = "cube.tinyvm.sandswap-template"

	// TinyVMSandboxCIDR is the default address range tinyvm sandboxes are
	// given addresses from. One address per sandbox; nothing routes there,
	// the addresses only make the node's facade reachable under a
	// per-sandbox address (see tinyvmIPPool).
	TinyVMSandboxCIDR = "198.18.0.0/16"

	// TinyVMDevice is the default dummy device those addresses live on.
	TinyVMDevice = "cube-tinyvm0"

	// TinyVMFacadePort is the envd port. The node facade listens on it for
	// every tinyvm sandbox address, which is why CubeProxy needs no change:
	// on the sandbox's own host it dials SandboxIP:49983 as for any sandbox.
	TinyVMFacadePort = 49983
)

// TinyVMConfig is the `[tinyvm]` section of the cubebox runtime config.
type TinyVMConfig struct {
	Enabled     bool   `toml:"enabled"`
	HumanURL    string `toml:"human_url"`
	HumanToken  string `toml:"human_token"`
	SandboxCIDR string `toml:"sandbox_cidr"`
	Device      string `toml:"device"`
}

func (c TinyVMConfig) withDefaults() TinyVMConfig {
	if c.SandboxCIDR == "" {
		c.SandboxCIDR = TinyVMSandboxCIDR
	}
	if c.Device == "" {
		c.Device = TinyVMDevice
	}
	return c
}

// tinyvmNet places a sandbox's address on the node so host processes can
// dial it. It is an interface so the runtime can be tested without
// CAP_NET_ADMIN.
type tinyvmNet interface {
	EnsureDevice() error
	AddAddress(ip string) error
	DelAddress(ip string) error
}

type netlinkTinyvmNet struct {
	device string
}

func (n *netlinkTinyvmNet) EnsureDevice() error {
	link, err := netlink.LinkByName(n.device)
	var notFound netlink.LinkNotFoundError
	if err != nil {
		if !errors.As(err, &notFound) {
			return err
		}
		dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: n.device, MTU: 1500}}
		if err := netlink.LinkAdd(dummy); err != nil {
			return fmt.Errorf("create device %s: %w", n.device, err)
		}
		link = dummy
	}
	attrs := link.Attrs()
	if attrs != nil && attrs.Flags&net.FlagUp != 0 {
		return nil
	}
	return netlink.LinkSetUp(link)
}

func (n *netlinkTinyvmNet) link() (netlink.Link, error) {
	link, err := netlink.LinkByName(n.device)
	if err != nil {
		return nil, fmt.Errorf("device %s: %w", n.device, err)
	}
	return link, nil
}

func (n *netlinkTinyvmNet) AddAddress(ip string) error {
	link, err := n.link()
	if err != nil {
		return err
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		return fmt.Errorf("tinyvm address %q is not an IPv4 address", ip)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if a.IP != nil && a.IP.Equal(parsed) {
			return nil
		}
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: parsed, Mask: net.CIDRMask(32, 32)}}
	if err := netlink.AddrAdd(link, addr); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("add %s to %s: %w", ip, n.device, err)
	}
	return nil
}

func (n *netlinkTinyvmNet) DelAddress(ip string) error {
	link, err := n.link()
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return err
	}
	parsed := net.ParseIP(ip)
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if a.IP != nil && a.IP.Equal(parsed) {
			return netlink.AddrDel(link, &a)
		}
	}
	return nil
}

// tinyvmIPPool hands out one address per sandbox from the configured CIDR.
//
// Every sandbox needs an address of its own because CubeProxy's route table
// keys each sandbox's dial address by owner, and CubeMaster evicts the
// previous owner when a later sandbox claims the same address; so a shared
// "node address" would make each new sandbox unreachable the previous one.
type tinyvmIPPool struct {
	mu   sync.Mutex
	base uint32 // network address
	last uint32 // last usable host (broadcast - 1)
	used map[uint32]struct{}
	next uint32 // next candidate
}

func newTinyvmIPPool(cidr string) (*tinyvmIPPool, error) {
	_, ipnet, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		return nil, fmt.Errorf("tinyvm sandbox_cidr %q: %w", cidr, err)
	}
	ip4 := ipnet.IP.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("tinyvm sandbox_cidr %q is not an IPv4 CIDR", cidr)
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 || ones > 30 {
		return nil, fmt.Errorf("tinyvm sandbox_cidr %q must be an IPv4 prefix of /30 or shorter", cidr)
	}
	size := uint32(1) << (32 - ones)
	base := ipToUint32(ip4) &^ (size - 1)
	return &tinyvmIPPool{
		base: base,
		last: base + size - 2,
		used: map[uint32]struct{}{},
		next: base + 1,
	}, nil
}

func ipToUint32(ip net.IP) uint32 {
	v := ip.To4()
	if v == nil {
		return 0
	}
	return binary.BigEndian.Uint32(v)
}

func uint32ToIP(v uint32) net.IP {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return net.IP(b)
}

// Allocate returns a free address, scanning the whole range once before
// reporting exhaustion.
func (p *tinyvmIPPool) Allocate() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	capacity := p.last - p.base // usable hosts
	for i := uint32(0); i < capacity; i++ {
		cand := p.next
		if cand > p.last {
			cand = p.base + 1
		}
		p.next = cand + 1
		if _, taken := p.used[cand]; !taken {
			p.used[cand] = struct{}{}
			return uint32ToIP(cand).String(), nil
		}
	}
	return "", errors.New("tinyvm sandbox addresses exhausted")
}

// Release returns an address to the pool.
func (p *tinyvmIPPool) Release(ip string) {
	v := ipToUint32(net.ParseIP(ip))
	if v == 0 {
		return
	}
	p.mu.Lock()
	delete(p.used, v)
	p.mu.Unlock()
}

// Mark records an address as taken without allocating it: recovery uses it
// for the addresses of sandboxes that already exist. It reports whether the
// address is inside the pool's range.
func (p *tinyvmIPPool) Mark(ip string) bool {
	v := ipToUint32(net.ParseIP(ip))
	if v == 0 || v <= p.base || v > p.last {
		return false
	}
	p.mu.Lock()
	p.used[v] = struct{}{}
	p.mu.Unlock()
	return true
}

// tinyvmRuntime is the non-cube runtime handler for runtime handler "tinyvm".
type tinyvmRuntime struct {
	mgr    *local
	cfg    TinyVMConfig
	client *sandswapclient.Client
	pool   *tinyvmIPPool
	net    tinyvmNet
	now    func() time.Time
}

// newTinyvmRuntime builds the handler. A nil pool means tinyvm is not
// configured on this node; Create then refuses the request.
func newTinyvmRuntime(mgr *local, cfg TinyVMConfig) (*tinyvmRuntime, error) {
	cfg = cfg.withDefaults()
	rt := &tinyvmRuntime{
		mgr: mgr,
		cfg: cfg,
		now: time.Now,
	}
	if !cfg.Enabled {
		return rt, nil
	}
	if cfg.HumanURL == "" {
		return nil, errors.New("tinyvm.enabled needs tinyvm.human_url (the node's Sandswap human API)")
	}
	pool, err := newTinyvmIPPool(cfg.SandboxCIDR)
	if err != nil {
		return nil, err
	}
	rt.pool = pool
	rt.client = sandswapclient.New(cfg.HumanURL, cfg.HumanToken)
	rt.net = &netlinkTinyvmNet{device: cfg.Device}
	return rt, nil
}

// enabled reports whether this node offers the runtime.
func (t *tinyvmRuntime) enabled() bool {
	return t != nil && t.pool != nil
}

// recover re-adopts the tinyvm sandboxes already in the store: their
// addresses are marked used and put back on the device when missing (a host
// reboot drops them; a Cubelet restart does not).
func (t *tinyvmRuntime) recover(ctx context.Context, boxes []*cubeboxstore.CubeBox) {
	if !t.enabled() {
		return
	}
	for _, cb := range boxes {
		if cb == nil || !cb.IsTinyVM() {
			continue
		}
		if !t.pool.Mark(cb.IP) {
			log.G(ctx).Warnf("tinyvm sandbox %s has address %s outside %s; leaving it",
				cb.ID, cb.IP, t.cfg.SandboxCIDR)
		}
		if err := t.net.EnsureDevice(); err != nil {
			log.G(ctx).Warnf("tinyvm device %s: %v", t.cfg.Device, err)
			continue
		}
		if err := t.net.AddAddress(cb.IP); err != nil {
			log.G(ctx).Warnf("tinyvm sandbox %s: restore address %s: %v", cb.ID, cb.IP, err)
		}
	}
}

// Create makes the sandbox's SandFS through the node's Sandswap gateway and
// records the sandbox. There is no VM to start: an existing SandFS is a
// running sandbox as far as this runtime is concerned.
func (t *tinyvmRuntime) Create(ctx context.Context, flowOpts *workflow.CreateContext) error {
	l := t.mgr
	realReq := flowOpts.ReqInfo
	if !t.enabled() {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat,
			"the tinyvm runtime is not configured on this node")
	}
	rt, err := l.getSandboxRuntime(realReq)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}
	if flowOpts.SandboxID == "" {
		flowOpts.SandboxID = utils.GenerateID()
	}
	sandswapTemplate := strings.TrimSpace(realReq.GetAnnotations()[AnnotationTinyVMSandswapTemplate])
	if sandswapTemplate == "" {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat,
			"tinyvm needs the "+AnnotationTinyVMSandswapTemplate+" annotation (the Sandswap template ref)")
	}

	sandboxID := flowOpts.SandboxID
	sandboxLog := log.G(ctx).WithFields(CubeLog.Fields{"sandboxID": sandboxID, "runtime": cubeboxstore.TinyVMRuntimeHandler})

	// Everything created below is undone if a later step fails, newest first.
	var undo []func()
	rollback := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}

	agent, err := t.client.CreateAgent(ctx, "cubelet-"+sandboxID)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_CreateContainerFailed,
			"tinyvm: create Sandswap agent: "+err.Error())
	}
	undo = append(undo, func() {
		if err := t.client.DeleteAgent(context.Background(), agent.AgentID); err != nil {
			sandboxLog.Warnf("tinyvm rollback: delete agent %s: %v", agent.AgentID, err)
		}
	})

	sandfs, err := t.client.CreateSandfs(ctx, sandswapclient.CreateSandfs{
		AgentID:  agent.AgentID,
		Name:     sandboxID,
		Template: sandswapTemplate,
		Mode:     "overlay",
	})
	if err != nil {
		rollback()
		return ret.Err(errorcode.ErrorCode_CreateContainerFailed,
			"tinyvm: create SandFS: "+err.Error())
	}
	undo = append(undo, func() {
		if err := t.client.DeleteSandfs(context.Background(), sandfs.SandfsID); err != nil {
			sandboxLog.Warnf("tinyvm rollback: delete sandfs %s: %v", sandfs.SandfsID, err)
		}
	})

	ip, err := t.pool.Allocate()
	if err != nil {
		rollback()
		return ret.Err(errorcode.ErrorCode_NoSpaceLeftOnDevice, "tinyvm: "+err.Error())
	}
	undo = append(undo, func() { t.pool.Release(ip) })
	if err := t.net.EnsureDevice(); err != nil {
		rollback()
		return ret.Err(errorcode.ErrorCode_Unknown, "tinyvm: "+err.Error())
	}
	if err := t.net.AddAddress(ip); err != nil {
		rollback()
		return ret.Err(errorcode.ErrorCode_Unknown, "tinyvm: "+err.Error())
	}
	undo = append(undo, func() {
		if err := t.net.DelAddress(ip); err != nil {
			sandboxLog.Warnf("tinyvm rollback: remove address %s: %v", ip, err)
		}
	})

	ns := realReq.Namespace
	if ns == "" {
		ns = "default"
	}
	now := t.now().UnixNano()
	sb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID:           sandboxID,
			SandboxID:    sandboxID,
			Labels:       deepCopyStringMap(realReq.GetLabels()),
			Annotations:  realReq.GetAnnotations(),
			CreatedAt:    now,
			InstanceType: flowOpts.GetInstanceType(),
		},
		Namespace:      ns,
		IP:             ip,
		OciRuntime:     &rt,
		RuntimeHandler: cubeboxstore.TinyVMRuntimeHandler,
		RequestSource:  getUserAgent(ctx),
		Version:        cubeboxstore.CurrentCubeboxVersion,
		TinyVM: &cubeboxstore.TinyVMBinding{
			SandfsID:         sandfs.SandfsID,
			AgentID:          agent.AgentID,
			APIKey:           agent.APIKey,
			SandswapTemplate: sandswapTemplate,
			TemplateID:       templateIDFromAnnotations(realReq.GetAnnotations()),
		},
	}
	// One placeholder container, marked started: its stored status is what
	// List reports, so the sandbox reads as running without any task behind
	// it.
	sb.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{
			ID:           sandboxID,
			Name:         "tinyvm",
			SandboxID:    sandboxID,
			CreatedAt:    now,
			Namespace:    ns,
			InstanceType: flowOpts.GetInstanceType(),
		},
		IP:              ip,
		IsPod:           true,
		RequestIndex:    0,
		RequestIndexSet: true,
		Status:          cubeboxstore.StoreStatus(cubeboxstore.Status{CreatedAt: now, StartedAt: now}),
	})

	if err := l.cubeboxManger.Save(ctx, sb); err != nil {
		rollback()
		return ret.Err(errorcode.ErrorCode_UpdateLocalMetaDataFailed,
			"tinyvm: persist sandbox: "+err.Error())
	}

	// CubeMaster reads the address from here for the proxy map; the facade
	// port is fixed, so there is no port mapping to report (one shared host
	// port for every sandbox would also collide in route ownership).
	flowOpts.NetworkInfo = &tinyvmNetwork{ip: ip}
	sandboxLog.Infof("tinyvm sandbox created: sandfs=%s template=%s ip=%s", sandfs.SandfsID, sandswapTemplate, ip)
	return nil
}

// Destroy removes the SandFS and its agent and drops the record. Both
// gateway deletes are idempotent, so a retried destroy succeeds.
func (t *tinyvmRuntime) Destroy(ctx context.Context, opts *workflow.DestroyContext) error {
	l := t.mgr
	sandboxID := opts.SandboxID
	sb, err := l.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) {
			return nil
		}
		return err
	}
	if sb == nil {
		return nil
	}
	var result *multierror.Error
	if b := sb.TinyVM; b != nil && t.client != nil {
		if b.SandfsID != "" {
			if err := t.client.DeleteSandfs(ctx, b.SandfsID); err != nil {
				result = multierror.Append(result, fmt.Errorf("delete sandfs %s: %w", b.SandfsID, err))
			}
		}
		if b.AgentID != "" {
			if err := t.client.DeleteAgent(ctx, b.AgentID); err != nil {
				result = multierror.Append(result, fmt.Errorf("delete agent %s: %w", b.AgentID, err))
			}
		}
	}
	if sb.IP != "" {
		if t.pool != nil {
			t.pool.Release(sb.IP)
		}
		if t.net != nil {
			if err := t.net.DelAddress(sb.IP); err != nil {
				result = multierror.Append(result, fmt.Errorf("remove address %s: %w", sb.IP, err))
			}
		}
	}
	if err := l.cubeboxManger.Delete(ctx, &cubes.DeleteOption{CubeboxID: sandboxID}); err != nil {
		result = multierror.Append(result, fmt.Errorf("delete sandbox record: %w", err))
	}
	if err := result.ErrorOrNil(); err != nil {
		log.G(ctx).WithError(err).Errorf("tinyvm destroy sandbox %s failed", sandboxID)
		return ret.Errorf(errorcode.ErrorCode_RemoveContainerFailed, "%s", err.Error())
	}
	return nil
}

// ServeBinding answers GET /tinyvm/binding/{sandboxID} on Cubelet's
// operation socket: the only place the Sandswap agent API key is handed
// out, and only to a local caller.
func (t *tinyvmRuntime) ServeBinding(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" || !t.enabled() {
		http.Error(w, "sandbox not found", http.StatusNotFound)
		return
	}
	sb, err := t.mgr.cubeboxManger.Get(r.Context(), sandboxID)
	if err != nil || sb == nil || sb.TinyVM == nil {
		http.Error(w, "sandbox not found", http.StatusNotFound)
		return
	}
	b := sb.TinyVM
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"sandbox_id":        sandboxID,
		"sandfs_id":         b.SandfsID,
		"agent_id":          b.AgentID,
		"api_key":           b.APIKey,
		"sandswap_template": b.SandswapTemplate,
		"template_id":       b.TemplateID,
		"sandbox_ip":        sb.IP,
		"facade_port":       fmt.Sprint(TinyVMFacadePort),
	})
}

// tinyvmNetwork is the NetworkProvider of a tinyvm sandbox: CubeMaster
// takes the sandbox address from it. There is no port mapping and no OCI
// network options; the sandbox has no VM to configure.
type tinyvmNetwork struct {
	ip string
}

func (n *tinyvmNetwork) SandboxIP() string                          { return n.ip }
func (n *tinyvmNetwork) AllocatedPorts() []networktypes.PortMapping { return nil }

func (n *tinyvmNetwork) OCISpecOpts() oci.SpecOpts {
	return func(context.Context, oci.Client, *containers.Container, *specs.Spec) error { return nil }
}
func (n *tinyvmNetwork) GetPersistMetadata() []byte {
	raw, _ := json.Marshal(networktypes.ShimNetReqPersistMetadata{SandboxIP: n.ip})
	return raw
}

// templateIDFromAnnotations is the CubeSandbox template the sandbox was
// created from, recorded on the binding for operators.
func templateIDFromAnnotations(annotations map[string]string) string {
	return strings.TrimSpace(annotations[constants.MasterAnnotationAppSnapshotTemplateID])
}
