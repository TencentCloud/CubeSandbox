// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

func machineType(n *node.Node) string {
	return strings.TrimSpace(n.NodeLabels[constants.LabelMachineType])
}

// freezeReplicaOrigin captures the immutable restore-compatibility contract
// (CPU/kernel facts + operator machine-type) at snapshot materialization time.
func freezeReplicaOrigin(facts *node.HostFacts, mt string) (string, string) {
	return nodemeta.RestoreMatchFactsJSON(facts), strings.TrimSpace(mt)
}

// carryReplicaOrigin preserves a shared replica's restore-compatibility
// contract across storage conversions (e.g. JFS -> Cubestor) without widening
// eligibility or drifting after a builder rebind.
func carryReplicaOrigin(templateID string, r *models.TemplateReplica) (string, string) {
	if r == nil {
		return "", ""
	}
	factsJSON := strings.TrimSpace(r.OriginHostFactsJSON)
	mt := strings.TrimSpace(r.OriginMachineType)
	if factsJSON != "" {
		if mt == "" && parseFrozenHostFacts(factsJSON) != nil {
			mt = nodemeta.ResolveSourceMachineType(r.NodeID, r.NodeIP, "")
		}
		return factsJSON, mt
	}
	builder, known := localcache.LookupNode(r.NodeID, r.NodeIP)
	if known && builder != nil && (r.NodeID == "" || builder.ID() == r.NodeID) {
		if id, valid := jfsNodeVariantID(templateID, builder); valid && id == r.TemplateVariantID {
			return freezeReplicaOrigin(builder.HostFacts, machineType(builder))
		}
	}
	return "", mt
}

// The group controls eligibility only. Physical package IDs never depend on mutable labels.
func sharedBuildGroup(n *node.Node) (string, bool) {
	// Even a bound builder needs its kernel to name a new hf1 package.
	if n == nil || n.HostFacts == nil || strings.TrimSpace(n.HostFacts.HostKernelRelease) == "" {
		return "", false
	}
	return sharedRestoreGroup(n)
}

func sharedRestoreGroup(n *node.Node) (string, bool) {
	if n == nil || n.HostFacts == nil {
		return "", false
	}
	return compatibilityGroup(n.HostFacts, machineType(n))
}

func compatibilityGroup(f *node.HostFacts, mt string) (string, bool) {
	cpu, kernel := strings.TrimSpace(f.CPUIDHash), strings.TrimSpace(f.HostKernelRelease)
	if cpu == "" || (kernel == "" && mt == "") {
		return "", false
	}
	if mt != "" {
		return cpu + "\x00mt:" + mt, true
	}
	return cpu + "\x00kr:" + kernel, true
}

// Each replica has one restore key. A target has a compatibility group and,
// for packages without trustworthy origin facts, a legacy exact-ID key.
type restoreKey struct {
	group          string
	legacyID       string
	machineType    string
	unknownBuilder bool
}

func replicaRestoreKey(templateID string, r *models.TemplateReplica) (restoreKey, string, bool) {
	if r.TemplateVariantID == "" {
		return restoreKey{}, "", false
	}
	facts := parseFrozenHostFacts(r.OriginHostFactsJSON)
	// A later rebind must not move a package out of its original group.
	// Unbound builds can still acquire their first label while the builder
	// is visible. Legacy rows also need the live node for compatibility.
	mt := strings.TrimSpace(r.OriginMachineType)
	if facts == nil || mt == "" {
		mt = nodemeta.ResolveSourceMachineType(r.NodeID, r.NodeIP, mt)
	}
	if facts == nil {
		if strings.TrimSpace(r.OriginHostFactsJSON) != "" {
			return restoreKey{}, "", false
		}
		// A newer heartbeat can supply the builder's label, but only its
		// original CPU and kernel can explain the old physical package.
		builder, known := localcache.LookupNode(r.NodeID, r.NodeIP)
		known = known && builder != nil && (r.NodeID == "" || builder.ID() == r.NodeID)
		if known {
			if id, valid := jfsNodeVariantID(templateID, builder); valid && id == r.TemplateVariantID {
				facts = builder.HostFacts
			}
		}
		if facts == nil {
			return restoreKey{legacyID: r.TemplateVariantID, machineType: mt, unknownBuilder: !known && mt == ""}, "", true
		}
	}
	group, ok := compatibilityGroup(facts, mt)
	return restoreKey{group: group}, strings.TrimSpace(facts.HostKernelRelease), ok
}

// A labeled consumer needs its CPU and label. An exact-ID fallback also
// needs the kernel because it cannot rely on the original builder's facts.
func targetRestoreKeys(templateID string, n *node.Node, group string, legacy bool) []restoreKey {
	keys := []restoreKey{{group: group}}
	if legacy {
		if id, valid := jfsNodeVariantID(templateID, n); valid {
			keys = append(keys, restoreKey{legacyID: id, machineType: machineType(n)}, restoreKey{legacyID: id, unknownBuilder: true})
		}
	}
	return keys
}

// Index buildable targets once for failed-only selection and cleanup.
func indexRestoreTargets(templateID string, targets []*node.Node, legacy bool) map[restoreKey][]*node.Node {
	index := make(map[restoreKey][]*node.Node, len(targets))
	for _, n := range targets {
		group, ok := sharedBuildGroup(n)
		if !ok {
			continue
		}
		for _, key := range targetRestoreKeys(templateID, n, group, legacy) {
			index[key] = append(index[key], n)
		}
	}
	return index
}

func hasLegacyVariants(rows []models.TemplateReplica) bool {
	for i := range rows {
		if rows[i].TemplateVariantID != "" && strings.TrimSpace(rows[i].OriginHostFactsJSON) == "" {
			return true
		}
	}
	return false
}

// readyVariantInfos lists the READY variants that exist but did not match the
// target, so the returned diagnostics can name both sides of the mismatch.
func readyVariantInfos(rows []models.TemplateReplica) []sandbox.ReadyVariant {
	infos := make([]sandbox.ReadyVariant, 0, len(rows))
	for i := range rows {
		variantID := strings.TrimSpace(rows[i].TemplateVariantID)
		if variantID == "" {
			continue
		}
		rv := sandbox.ReadyVariant{VariantID: variantID}
		if facts := parseFrozenHostFacts(rows[i].OriginHostFactsJSON); facts != nil {
			rv.KernelRelease = strings.TrimSpace(facts.HostKernelRelease)
		}
		infos = append(infos, rv)
	}
	return infos
}

// A nil target is reserved for rootfs-only cold boots, which restore no memory.
func resolveReadyJFSTemplateVariant(ctx context.Context, templateID string, target *node.Node) (string, error) {
	var rows []models.TemplateReplica
	q := store.db.WithContext(ctx).Model(&models.TemplateReplica{}).
		Select("template_variant_id,node_id,node_ip,origin_host_facts_json,origin_machine_type").
		Where("template_id = ? AND status = ? AND cleanup_required = ? AND template_variant_id <> ''", strings.TrimSpace(templateID), ReplicaStatusReady, false).
		Order("template_variant_id, node_id")
	if target == nil {
		q = q.Limit(1)
	}
	if err := q.Find(&rows).Error; err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", ErrTemplateHasNoReadyReplica
	}
	if target == nil {
		return rows[0].TemplateVariantID, nil
	}
	var fallback string
	group, ok := sharedRestoreGroup(target)
	if !ok {
		return "", &sandbox.NoCompatibleVariantError{
			TemplateID:      strings.TrimSpace(templateID),
			NodeID:          target.ID(),
			FactsIncomplete: true,
			ReadyVariants:   readyVariantInfos(rows),
		}
	}
	keys := targetRestoreKeys(templateID, target, group, hasLegacyVariants(rows))
	for i := range rows {
		r := &rows[i]
		key, kernel, ok := replicaRestoreKey(templateID, r)
		if !ok || !slices.Contains(keys, key) {
			continue
		}
		if key.legacyID != "" || kernel == strings.TrimSpace(target.HostFacts.HostKernelRelease) {
			return r.TemplateVariantID, nil
		}
		if fallback == "" {
			fallback = r.TemplateVariantID
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	requested, _ := jfsNodeVariantID(templateID, target)
	return "", &sandbox.NoCompatibleVariantError{
		TemplateID:       strings.TrimSpace(templateID),
		NodeID:           target.ID(),
		TargetKernel:     strings.TrimSpace(target.HostFacts.HostKernelRelease),
		RequestedVariant: requested,
		ReadyVariants:    readyVariantInfos(rows),
	}
}

func variantDisambiguator(disambigKey string) string {
	sum := sha256.Sum256([]byte(disambigKey))
	return hex.EncodeToString(sum[:])[:8]
}

// allocateVariantID returns base when unused, otherwise appends a deterministic
// short hash of disambigKey so retries produce identical IDs.
func allocateVariantID(base, disambigKey string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	prefix := base + "-" + variantDisambiguator(disambigKey)
	id := prefix
	for seq := 2; used[id]; seq++ {
		id = fmt.Sprintf("%s-%d", prefix, seq)
	}
	used[id] = true
	return id
}

// Two different compatibility groups can have identical CPUs and kernels.
// Reserve package names before dispatching writers. Only a collision needs
// a disambiguator, independent of mutable machine-type metadata.
func planPhysicalVariants(templateID string, targets []*node.Node, existing []models.TemplateReplica) map[*node.Node]string {
	used := make(map[string]bool, len(existing)+len(targets))
	for _, r := range existing {
		if r.TemplateVariantID != "" {
			used[r.TemplateVariantID] = true
		}
	}
	ids := make(map[*node.Node]string, len(targets))
	for _, n := range targets {
		base, ok := jfsNodeVariantID(templateID, n)
		if !ok {
			continue
		}
		group, _ := sharedBuildGroup(n)
		ids[n] = allocateVariantID(base, group, used)
	}
	return ids
}
