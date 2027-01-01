// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package nodemeta

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

// ComponentVersion mirrors the cubelet-side masterclient.ComponentVersion.
// It carries the real version of one component installed on a node. Source is
// one of "manifest" | "binary" | "file" | "component-json".
// Alias of base/node.ComponentVersion so data flows CubeOps → localcache →
// templatecenter without type conversion.
type ComponentVersion = node.ComponentVersion

// declaredVersions maps component names to their release-declared versions,
// loaded once at startup from the on-disk manifest.
var (
	declaredVersionsMu sync.RWMutex
	declaredVersions   = map[string]string{}
	// initialized flips true only after Init completes successfully. It is the
	// readiness signal, NOT len(declaredVersions): the release manifest is
	// absent in Kubernetes deployments (only the one-click bundle installs
	// release-manifest.json), and CubeMaster runs fine there, so an empty
	// declaredVersions map must not report the subsystem as down.
	initialized atomic.Bool
	// activeCubeOpsLoader holds the CubeOps loader initialized in Init so
	// decision-time safety checks can read authoritative node state directly
	// without adding a second writer to localcache.
	activeCubeOpsLoader atomic.Pointer[CubeOpsLoader]
)

const authoritativeNodeTimeout = 5 * time.Second

// Init loads declared component versions and registers the CubeOps node
// loader into localcache.
func Init(ctx context.Context) error {
	_ = ctx
	info := loadDeclaredVersionInfo()
	declaredVersionsMu.Lock()
	declaredVersions = info.Primary
	declaredVersionsMu.Unlock()

	if addr := config.GetConfig().Common.CubeOpsAddr; addr != "" {
		common := config.GetConfig().Common
		log.G(ctx).Infof("nodemeta using CubeOps node loader addr=%s", addr)
		loader := NewCubeOpsLoader(addr).
			WithBootRetry(common.CubeOpsBootRetries, common.CubeOpsBootBackoff)
		// Fail fast: CubeOps is the authoritative node source. An unreachable
		// CubeOps at boot would serve an empty node list (no scheduling candidates).
		if _, err := loader.LoadNodes(ctx); err != nil {
			return fmt.Errorf("CubeOps unreachable at boot (addr=%s): %w; start CubeOps first, then CubeMaster", addr, err)
		}
		activeCubeOpsLoader.Store(loader)
		localcache.RegisterNodeLoader(cubeopsNodeLoader(loader))
	} else {
		activeCubeOpsLoader.Store(nil)
		log.G(ctx).Warnf("nodemeta: cube_ops_addr not configured; localcache will fall back to its own DB loader")
	}

	initialized.Store(true)
	return nil
}

// Ready reports whether the node metadata subsystem is initialized and able
// to serve node queries. It is used by CubeTemplateCenter's health check when
// TC serves the public template API (and therefore needs the node view to pick
// distribution targets).
//
// Readiness means Init completed (the node loader is registered or the DB
// fallback was selected), matching CubeMaster, which never gates its own
// health on the release manifest. Declared component versions are a compat
// scan input only; their absence must not fail readiness.
func Ready() bool {
	return initialized.Load()
}

// GetAuthoritativeNode returns the authoritative view of nodeID for
// decision-time admission checks (such as node destroy/evacuate). When
// CubeOps is configured, it queries CubeOps directly with a bounded timeout
// without mutating localcache and fails closed on errors. When CubeOps is not
// configured (standalone/DB mode), it falls back to localcache.
func GetAuthoritativeNode(ctx context.Context, nodeID string) (*node.Node, bool, error) {
	if loader := activeCubeOpsLoader.Load(); loader != nil {
		checkCtx, cancel := context.WithTimeout(ctx, authoritativeNodeTimeout)
		defer cancel()
		return loader.LoadNode(checkCtx, nodeID)
	}
	n, ok := localcache.GetNode(nodeID)
	return n, ok, nil
}

// DeclaredVersions returns a snapshot of the release-declared component versions.
func DeclaredVersions() map[string]string {
	declaredVersionsMu.RLock()
	defer declaredVersionsMu.RUnlock()
	out := make(map[string]string, len(declaredVersions))
	for k, v := range declaredVersions {
		out[k] = v
	}
	return out
}

func compatRelevantVersions(versions []ComponentVersion) map[string]string {
	out := map[string]string{
		"guest-image": "",
		"cube-agent":  "",
	}
	for _, v := range versions {
		switch v.Component {
		case "guest-image", "cube-agent":
			out[v.Component] = strings.TrimSpace(v.Version)
		}
	}
	return out
}

// GetNodeComponentVersions returns guest-image / cube-agent versions for a
// healthy node. Returns false when the node is unknown or unhealthy.
func GetNodeComponentVersions(ctx context.Context, nodeID string) (map[string]string, bool) {
	_ = ctx
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, false
	}
	n, ok := localcache.GetNode(nodeID)
	if !ok || n == nil {
		return nil, false
	}
	if !n.Healthy {
		return nil, false
	}
	return compatRelevantVersions(n.Versions), true
}

// HostFacts is an alias of base/node.HostFacts so data flows CubeOps →
// localcache → templatecenter without type conversion.
type HostFacts = node.HostFacts

// RestoreMatchFactsJSON freezes only the two fields used for cross-node
// restore matching: cpuid_hash and host_kernel_release. Vendor/model/KVM
// extras stay on the live node heartbeat and are not written to snapshot
// or pause-snapshot rows.
func RestoreMatchFactsJSON(facts *HostFacts) string {
	if facts == nil {
		return ""
	}
	slim := struct {
		CPUIDHash         string `json:"cpuid_hash,omitempty"`
		HostKernelRelease string `json:"host_kernel_release,omitempty"`
	}{
		CPUIDHash:         strings.TrimSpace(facts.CPUIDHash),
		HostKernelRelease: strings.TrimSpace(facts.HostKernelRelease),
	}
	if slim.CPUIDHash == "" && slim.HostKernelRelease == "" {
		return ""
	}
	raw, err := json.Marshal(slim)
	if err != nil {
		return ""
	}
	return string(raw)
}

// CandidateNode is a node that matches a HostFacts query.
type CandidateNode struct {
	NodeID    string
	HostIP    string
	HostFacts *HostFacts
	// NodeLabels is the node's raw label set (CubeOps labels_json), copied so
	// callers can scope candidates by operator-declared groups such as
	// cube.cubesandbox.io/machine-type.
	NodeLabels map[string]string
}

// GetNodeHostFacts returns the trusted host facts for a healthy node.
// Returns false when the node is unknown, unhealthy, or no facts were reported.
func GetNodeHostFacts(ctx context.Context, nodeID string) (*HostFacts, bool) {
	_ = ctx
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, false
	}
	n, ok := localcache.GetNode(nodeID)
	if !ok || n == nil {
		return nil, false
	}
	if !n.Healthy {
		return nil, false
	}
	if n.HostFacts == nil || n.HostFacts.IsZero() {
		return nil, false
	}
	return n.HostFacts, true
}

// GetPersistedNodeHostFacts returns the host facts for a node ignoring live
// health. Since CubeOps already persists facts and syncs to localcache, this
// is the same as GetNodeHostFacts but without the healthy gate.
func GetPersistedNodeHostFacts(ctx context.Context, nodeID string) (*HostFacts, bool) {
	_ = ctx
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, false
	}
	n, ok := localcache.GetNode(nodeID)
	if !ok || n == nil {
		return nil, false
	}
	if n.HostFacts == nil || n.HostFacts.IsZero() {
		return nil, false
	}
	return n.HostFacts, true
}

// NodeMachineType returns the persisted machine-type label of a node from the
// local cache (CubeOps labels_json mirrored by the metadata sync). Works for
// unhealthy nodes too.
func NodeMachineType(nodeID, nodeIP string) string {
	trimmedID := strings.TrimSpace(nodeID)
	n, ok := localcache.LookupNode(trimmedID, nodeIP)
	if !ok || !nodeIdentityMatches(trimmedID, n) {
		return ""
	}
	return machineTypeOf(n.NodeLabels)
}

// ResolveSourceMachineType returns the machine-type label for a restore source.
// A non-empty live label wins so operator rebinds take effect immediately;
// otherwise the value frozen at capture is used.
func ResolveSourceMachineType(nodeID, nodeIP, frozen string) string {
	if live := NodeMachineType(nodeID, nodeIP); live != "" {
		return live
	}
	return strings.TrimSpace(frozen)
}

// nodeIdentityMatches keeps an IP lookup from inheriting metadata that now
// belongs to a different node. An empty requested id or cached id cannot
// contradict, and is accepted.
func nodeIdentityMatches(requestedID string, n *node.Node) bool {
	if n == nil {
		return false
	}
	if requestedID != "" {
		if id := strings.TrimSpace(n.ID()); id != "" && id != requestedID {
			return false
		}
	}
	return true
}

func machineTypeOf(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	return strings.TrimSpace(labels[constants.LabelMachineType])
}

// QueryHostFactCandidates returns all healthy nodes with host facts, optionally
// filtered by CPUID hash and kernel release.
func QueryHostFactCandidates(ctx context.Context, requiredCPUIDHash, requiredKernelRelease string, matchAll bool) ([]*CandidateNode, error) {
	_ = ctx
	return filterHostFactCandidates(localcache.GetHealthyNodes(-1), requiredCPUIDHash, requiredKernelRelease, matchAll), nil
}

// filterHostFactCandidates applies the HostFacts filter to a node list.
// Extracted from QueryHostFactCandidates for unit testing without localcache.
func filterHostFactCandidates(nodes node.NodeList, requiredCPUIDHash, requiredKernelRelease string, matchAll bool) []*CandidateNode {
	out := make([]*CandidateNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || !n.Healthy {
			continue
		}
		if n.HostFacts == nil || n.HostFacts.IsZero() {
			continue
		}
		if !matchAll {
			if n.HostFacts.CPUIDHash != requiredCPUIDHash {
				continue
			}
			if n.HostFacts.HostKernelRelease != requiredKernelRelease {
				continue
			}
		}
		var nodeLabels map[string]string
		if len(n.NodeLabels) > 0 {
			nodeLabels = make(map[string]string, len(n.NodeLabels))
			for k, v := range n.NodeLabels {
				nodeLabels[k] = v
			}
		}
		out = append(out, &CandidateNode{
			NodeID:     n.InsID,
			HostIP:     n.IP,
			HostFacts:  n.HostFacts,
			NodeLabels: nodeLabels,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out
}
