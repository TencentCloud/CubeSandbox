// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package restoreplace implements the CubeMaster §3.1 restore placement tree
// shared by Pause Resume and from-snapshot Create: origin node first; leave
// the origin only when staying would fail and the shared-backend snapshot is
// remote_ready. Cross-node memory restore requires the origin cpuid_hash; when
// a source machine type is recorded (live while the origin is in the node view,
// frozen at capture once it is gone) the target must share it and the
// host_kernel_release comparison is skipped, otherwise both cpuid_hash and
// host_kernel_release must match.
package restoreplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/affinity"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

// Kind selects the restore semantics. It changes which candidates are
// eligible, never whether a snapshot may leave its origin: both kinds obey the
// same backend / remote_status rule.
type Kind int

const (
	// MemoryRestore restores guest memory. Cross-node candidates must match
	// the origin CPU and host kernel.
	MemoryRestore Kind = iota
	// FilesystemColdBoot boots a new guest from the snapshot rootfs. There is
	// no memory ABI to match, so any healthy node in scope with the package may
	// be chosen.
	FilesystemColdBoot
)

// Input is the snapshot／pause-snap identity needed to run §3.1.
type Input struct {
	SnapshotID          string
	Backend             string
	RemoteStatus        string
	OriginNodeID        string
	OriginNodeIP        string
	OriginHostFactsJSON string
	InstanceType        string
	ReqRes              *selctx.RequestResource
	RequestedScope      []string
	// PinToOrigin forbids cross-node restore even when the shared-backend
	// snapshot is remote_ready (e.g. host-mount is bound to the origin host path).
	PinToOrigin bool
	// Kind is MemoryRestore for pause/rollback/from-full-snapshot and
	// FilesystemColdBoot for a create from a filesystem-only snapshot.
	Kind Kind
	// SourceMachineType is the recorded machine-type label of the restore source:
	// the live value while the origin is in the node view and non-empty,
	// otherwise the value frozen at capture. When set, candidates must share
	// this label and the source cpuid_hash; the host_kernel_release comparison
	// is skipped.
	SourceMachineType string
	// Nodes already rejected for this restore.
	ExcludeNodes []string
	// RootfsFormat is the rootfs format of the artifact the snapshot was taken
	// on, from the pause binding's or snapshot row's rootfs_artifact_id. It
	// overrides the format in ReqRes, which may be unknown when the create
	// spec is missing; empty means ext4.
	RootfsFormat string
	// RootfsFormatUnknown reports that the snapshot's artifact format could
	// not be read and the create spec does not name one either. A peer might
	// not be able to run that rootfs, so the restore may not leave the
	// origin; when the origin cannot take it Decide returns
	// ErrRootfsFormatUnknown.
	RootfsFormatUnknown bool
}

// ErrRootfsFormatUnknown reports a restore held on its origin because the
// rootfs format of its artifact is unknown, while the origin cannot take it
// now. Retrying later can succeed.
var ErrRootfsFormatUnknown = errors.New("rootfs format of the snapshot's artifact is unknown")

// Placement is the chosen host. CrossNode is true only after origin failed
// and a compatible peer passed scheduler.Select.
type Placement struct {
	NodeID    string
	NodeIP    string
	CrossNode bool
}

type compatibleCandidate struct {
	NodeID string
	NodeIP string
}

// ErrScopeUnsatisfiable indicates that the caller's requested distribution_scope
// cannot be satisfied given the snapshot's placement constraints or compatible
// node set (client-visible conflict rather than an internal scheduler failure).
var ErrScopeUnsatisfiable = errors.New("requested distribution_scope cannot be satisfied")

var (
	lookupNodeFn                = defaultLookupNode
	selectNodeFn                = defaultSelectNode
	selectPinnedFn              = scheduler.SelectPinned
	listCompatibleFn            = defaultListCompatible
	listColdBootFn              = defaultListColdBootCandidates
	listMachineTypeCandidatesFn = defaultListMachineTypeCandidates
	queryHostFactCandidatesFn   = nodemeta.QueryHostFactCandidates
)

// CrossNodeBlockedReason returns a human-readable reason why in cannot restore
// cross-node, or "" when cross-node restore is permitted.
func CrossNodeBlockedReason(in Input) string {
	if in.PinToOrigin {
		return "host-mount"
	}
	if !CanCrossNode(in.Backend, in.RemoteStatus) {
		return fmt.Sprintf("backend=%s remote_status=%s",
			strings.TrimSpace(in.Backend), strings.TrimSpace(in.RemoteStatus))
	}
	return ""
}

// CanCrossNode is §3.1 steps 1–3: only jfs / cubestor snapshots whose
// sync finished (remote_status=ready) may leave the origin.
func CanCrossNode(backend, remoteStatus string) bool {
	if !constants.IsRemoteTrackedBackend(backend) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(remoteStatus), constants.RemoteStatusReady)
}

// MachineTypeLabelKey aliases constants.LabelMachineType for readable call
// sites inside the restore code.
const MachineTypeLabelKey = constants.LabelMachineType

// MachineTypeLabel returns the machine-type label value from a node label set.
func MachineTypeLabel(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	return strings.TrimSpace(labels[MachineTypeLabelKey])
}

// Decide runs the §3.1 tree. Origin is returned whenever it can still take
// the job (including when cross-node is allowed). Cross-node Select runs only
// when origin cannot, PinToOrigin is false, and CanCrossNode is true.
func Decide(ctx context.Context, in Input) (*Placement, error) {
	in.ReqRes = withRootfsFormat(in.ReqRes, in.RootfsFormat)
	origin := lookupNodeFn(in.OriginNodeID, in.OriginNodeIP)
	if origin != nil && !nodeExcluded(origin.ID(), origin.HostIP(), in.ExcludeNodes) &&
		nodeInRequestedScope(origin, in.RequestedScope) && originSchedulable(ctx, origin, in) {
		return placementFromNode(origin, false), nil
	}

	originDesc := strings.TrimSpace(in.OriginNodeID)
	if originDesc == "" {
		originDesc = strings.TrimSpace(in.OriginNodeIP)
	}
	if originDesc == "" {
		originDesc = "unknown"
	}

	if in.RootfsFormatUnknown {
		return nil, fmt.Errorf("%w: origin node %s cannot schedule %s, and the restore cannot leave it",
			ErrRootfsFormatUnknown, originDesc, strings.TrimSpace(in.SnapshotID))
	}
	if reason := CrossNodeBlockedReason(in); reason != "" {
		if origin == nil {
			return nil, fmt.Errorf("origin node unavailable for %s and snapshot cannot restore cross-node (%s)",
				strings.TrimSpace(in.SnapshotID), reason)
		}
		if len(in.RequestedScope) > 0 && !nodeInRequestedScope(origin, in.RequestedScope) {
			return nil, fmt.Errorf("%w: origin node %s is excluded by distribution_scope and snapshot cannot restore cross-node (%s)",
				ErrScopeUnsatisfiable, originDesc, reason)
		}
		return nil, fmt.Errorf("origin node %s cannot schedule %s and snapshot cannot restore cross-node (%s)",
			originDesc, strings.TrimSpace(in.SnapshotID), reason)
	}

	var candidates []compatibleCandidate
	var err error
	if in.Kind == FilesystemColdBoot {
		// No guest memory to match; the target needs the package only.
		candidates, err = listColdBootFn(ctx, in.InstanceType)
		if err != nil {
			return nil, fmt.Errorf("list cold-boot nodes for %s: %w", strings.TrimSpace(in.SnapshotID), err)
		}
	} else {
		facts := parseOriginHostFacts(in.OriginHostFactsJSON)
		machineType := strings.TrimSpace(in.SourceMachineType)
		if machineType == "" {
			// Historical path, unchanged: both facts are required.
			if facts == nil || strings.TrimSpace(facts.CPUIDHash) == "" || strings.TrimSpace(facts.HostKernelRelease) == "" {
				return nil, fmt.Errorf("cannot cross-node restore %s: origin cpuid_hash/host_kernel_release unknown",
					strings.TrimSpace(in.SnapshotID))
			}
			candidates, err = listCompatibleFn(ctx, facts)
			if err != nil {
				return nil, fmt.Errorf("list compatible nodes for %s: %w", strings.TrimSpace(in.SnapshotID), err)
			}
		} else {
			// Operator-declared machine type: same label plus same CPU. The
			// host kernel release is intentionally not compared here; the
			// node-side snapshot checks still run.
			if facts == nil || strings.TrimSpace(facts.CPUIDHash) == "" {
				return nil, fmt.Errorf("cannot cross-node restore %s: origin cpuid_hash unknown",
					strings.TrimSpace(in.SnapshotID))
			}
			candidates, err = listMachineTypeCandidatesFn(ctx, facts.CPUIDHash, machineType)
			if err != nil {
				return nil, fmt.Errorf("list %s candidates for %s: %w", MachineTypeLabelKey, strings.TrimSpace(in.SnapshotID), err)
			}
		}
	}

	excludeID := ""
	excludeIP := ""
	if origin != nil {
		excludeID = origin.ID()
		excludeIP = origin.HostIP()
	} else {
		excludeID = strings.TrimSpace(in.OriginNodeID)
		excludeIP = strings.TrimSpace(in.OriginNodeIP)
	}

	scope := make([]string, 0, len(candidates)*2)
	seen := map[string]struct{}{}
	for _, c := range candidates {
		if c.NodeID == "" && c.NodeIP == "" {
			continue
		}
		if sameNode(c.NodeID, c.NodeIP, excludeID, excludeIP) || nodeExcluded(c.NodeID, c.NodeIP, in.ExcludeNodes) {
			continue
		}
		if !scopeAllows(c.NodeID, c.NodeIP, in.RequestedScope) {
			continue
		}
		for _, key := range []string{c.NodeID, c.NodeIP} {
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			scope = append(scope, key)
		}
	}
	if len(scope) == 0 {
		var msg string
		if in.Kind == FilesystemColdBoot {
			msg = fmt.Sprintf("no healthy node for cross-node cold boot of %s",
				strings.TrimSpace(in.SnapshotID))
		} else if strings.TrimSpace(in.SourceMachineType) != "" {
			msg = fmt.Sprintf("no compatible node for cross-node restore of %s (machine type %q and cpuid match)",
				strings.TrimSpace(in.SnapshotID), in.SourceMachineType)
		} else {
			msg = fmt.Sprintf("no compatible node for cross-node restore of %s (cpuid_hash/kernel match)",
				strings.TrimSpace(in.SnapshotID))
		}
		if len(in.RequestedScope) > 0 {
			return nil, fmt.Errorf("%w: %s", ErrScopeUnsatisfiable, msg)
		}
		return nil, errors.New(msg)
	}

	selected, err := selectNodeFn(ctx, in.InstanceType, cloneReqResForCrossNode(in.ReqRes, scope), scope)
	if err != nil {
		return nil, fmt.Errorf("cross-node schedule failed for %s: %w", strings.TrimSpace(in.SnapshotID), err)
	}
	if selected == nil {
		return nil, fmt.Errorf("cross-node schedule failed for %s: no node selected", strings.TrimSpace(in.SnapshotID))
	}
	if !scopeAllows(selected.ID(), selected.HostIP(), scope) {
		return nil, fmt.Errorf("cross-node schedule picked %s/%s outside compatible scope for %s",
			selected.ID(), selected.HostIP(), strings.TrimSpace(in.SnapshotID))
	}
	log.G(ctx).Infof("restoreplace: cross-node snapshot=%s origin=%s target=%s/%s",
		strings.TrimSpace(in.SnapshotID), originDesc, selected.ID(), selected.HostIP())
	return placementFromNode(selected, true), nil
}

func originSchedulable(ctx context.Context, origin *node.Node, in Input) bool {
	if origin == nil {
		return false
	}
	if !origin.Healthy || !origin.SchedulingAllowed() {
		return false
	}
	scope := []string{origin.ID()}
	if ip := strings.TrimSpace(origin.HostIP()); ip != "" {
		scope = append(scope, ip)
	}
	sel := newSelector(ctx, in.InstanceType, cloneReqResForOrigin(in.ReqRes, scope))
	selected, err := selectPinnedFn(sel, node.NodeList{origin})
	if err != nil || selected == nil {
		return false
	}
	return selected.ID() == origin.ID() || (origin.HostIP() != "" && selected.HostIP() == origin.HostIP())
}

func cloneReqResForOrigin(src *selctx.RequestResource, scope []string) *selctx.RequestResource {
	out := emptyReqRes()
	if src != nil {
		copied := *src
		out = &copied
	}
	// Origin health is load／cordon／cpu／mem — not locality cache presence.
	out.TemplateID = ""
	out.AllowNonLocalTemplate = true
	out.EnforceSnapshotStorage = false
	out.TemplateNodeScope = append([]string(nil), scope...)
	return out
}

func cloneReqResForCrossNode(src *selctx.RequestResource, scope []string) *selctx.RequestResource {
	out := emptyReqRes()
	if src != nil {
		copied := *src
		out = &copied
	}
	out.TemplateID = ""
	out.AllowNonLocalTemplate = true
	out.EnforceSnapshotStorage = false
	out.TemplateNodeScope = append([]string(nil), scope...)
	return out
}

func emptyReqRes() *selctx.RequestResource {
	return &selctx.RequestResource{}
}

// withRootfsFormat returns reqRes with its rootfs format set to format, as a
// copy so the caller's request stays untouched. An empty format keeps reqRes.
func withRootfsFormat(reqRes *selctx.RequestResource, format string) *selctx.RequestResource {
	format = strings.TrimSpace(format)
	if format == "" {
		return reqRes
	}
	out := emptyReqRes()
	if reqRes != nil {
		copied := *reqRes
		out = &copied
	}
	out.RootfsFormat = format
	return out
}

func placementFromNode(n *node.Node, cross bool) *Placement {
	if n == nil {
		return &Placement{CrossNode: cross}
	}
	return &Placement{NodeID: n.ID(), NodeIP: n.HostIP(), CrossNode: cross}
}

func defaultLookupNode(nodeID, nodeIP string) *node.Node {
	nodeID = strings.TrimSpace(nodeID)
	nodeIP = strings.TrimSpace(nodeIP)
	if nodeID != "" {
		if n, ok := localcache.GetNode(nodeID); ok && n != nil {
			return n
		}
	}
	if nodeIP != "" {
		if n, ok := localcache.GetNodesByIp(nodeIP); ok && n != nil {
			return n
		}
	}
	return nil
}

func newSelector(ctx context.Context, instanceType string, reqRes *selctx.RequestResource) *selctx.SelectorCtx {
	name := "random"
	if cfg := config.GetConfig(); cfg != nil && cfg.Scheduler != nil {
		name = cfg.Scheduler.LeastSelectName
	}
	sel := selctx.New(name)
	sel.Ctx = ctx
	sel.InstanceType = instanceType
	if reqRes == nil {
		reqRes = emptyReqRes()
	}
	sel.ReqRes = reqRes
	if v := constants.GetNodeSelector(ctx); v != nil {
		if ns, ok := v.(affinity.NodeSelector); ok {
			sel.Affinity.NodeSelector = ns
		}
	}
	if v := constants.GetPreferredSchedulingTerms(ctx); v != nil {
		if np, ok := v.(affinity.PreferredSchedulingTerms); ok {
			sel.Affinity.NodePrefererd = np
		}
	}
	return sel
}

func defaultSelectNode(ctx context.Context, instanceType string, reqRes *selctx.RequestResource, _ []string) (*node.Node, error) {
	return scheduler.Select(newSelector(ctx, instanceType, reqRes))
}

func defaultListCompatible(ctx context.Context, origin *nodemeta.HostFacts) ([]compatibleCandidate, error) {
	if origin == nil {
		return nil, nil
	}
	rows, err := queryHostFactCandidatesFn(ctx, origin.CPUIDHash, origin.HostKernelRelease, false)
	if err != nil {
		return nil, err
	}
	out := make([]compatibleCandidate, 0, len(rows))
	for _, row := range rows {
		if row == nil || row.HostFacts == nil {
			continue
		}
		out = append(out, compatibleCandidate{NodeID: row.NodeID, NodeIP: row.HostIP})
	}
	return out, nil
}

// defaultListMachineTypeCandidates narrows the healthy, fact-bearing node set
// by machine-type label and CPU identity. Kernel release is the only dimension
// the label replaces.
func defaultListMachineTypeCandidates(ctx context.Context, cpuidHash, machineType string) ([]compatibleCandidate, error) {
	// matchAll=true: the kernel release must not filter here.
	rows, err := queryHostFactCandidatesFn(ctx, "", "", true)
	if err != nil {
		return nil, err
	}
	out := make([]compatibleCandidate, 0, len(rows))
	for _, row := range rows {
		if row == nil || row.HostFacts == nil {
			continue
		}
		if row.HostFacts.CPUIDHash != cpuidHash {
			continue
		}
		if MachineTypeLabel(row.NodeLabels) != machineType {
			continue
		}
		out = append(out, compatibleCandidate{NodeID: row.NodeID, NodeIP: row.HostIP})
	}
	return out, nil
}

func defaultListColdBootCandidates(_ context.Context, instanceType string) ([]compatibleCandidate, error) {
	// A filesystem-only snapshot carries no guest memory, so there is no host
	// ABI to match and a node without HostFacts can still accept it.
	nodes := localcache.GetHealthyNodesByInstanceType(-1, instanceType)
	out := make([]compatibleCandidate, 0, nodes.Len())
	for _, n := range nodes {
		if n == nil {
			continue
		}
		out = append(out, compatibleCandidate{NodeID: n.ID(), NodeIP: n.HostIP()})
	}
	return out, nil
}

func parseOriginHostFacts(raw string) *nodemeta.HostFacts {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var facts nodemeta.HostFacts
	if err := json.Unmarshal([]byte(raw), &facts); err != nil {
		return nil
	}
	if strings.TrimSpace(facts.CPUIDHash) == "" && strings.TrimSpace(facts.HostKernelRelease) == "" {
		return nil
	}
	return &facts
}

func nodeInRequestedScope(n *node.Node, scope []string) bool {
	if n == nil {
		return false
	}
	return scopeAllows(n.ID(), n.HostIP(), scope)
}

// ScopeAllows reports whether nodeID or nodeIP matches any non-empty entry in
// scope. An empty scope permits every node.
func ScopeAllows(nodeID, nodeIP string, scope []string) bool {
	return scopeAllows(nodeID, nodeIP, scope)
}

func scopeAllows(nodeID, nodeIP string, scope []string) bool {
	if len(scope) == 0 {
		return true
	}
	for _, item := range scope {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if item == strings.TrimSpace(nodeID) || item == strings.TrimSpace(nodeIP) {
			return true
		}
	}
	return false
}

func nodeExcluded(id, ip string, excluded []string) bool {
	for _, item := range excluded {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if sameNode(id, ip, item, item) {
			return true
		}
	}
	return false
}

func sameNode(idA, ipA, idB, ipB string) bool {
	idA, ipA, idB, ipB = strings.TrimSpace(idA), strings.TrimSpace(ipA), strings.TrimSpace(idB), strings.TrimSpace(ipB)
	if idA != "" && idB != "" && idA == idB {
		return true
	}
	if ipA != "" && ipB != "" && ipA == ipB {
		return true
	}
	return false
}
