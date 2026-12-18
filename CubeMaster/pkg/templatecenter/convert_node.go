// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
)

// ErrConvertSameBackend rejects a conversion that does not change backend.
var ErrConvertSameBackend = errors.New("source and target storage backend are the same")

// ErrConvertUnsupportedBackend rejects every direction except xfs → cubestor
// and juicefs → cubestor.
var ErrConvertUnsupportedBackend = errors.New("only xfs and juicefs can be converted to cubestor")

// ErrConvertNoCompatibleNode means no healthy node can read the source package.
var ErrConvertNoCompatibleNode = errors.New("no compatible node for the converted template or snapshot")

// convertNode is one healthy node the conversion may run on.
type convertNode struct {
	NodeID string
	NodeIP string
}

func normalizeConvertSource(raw string) (string, error) {
	src, err := constants.NormalizeSnapshotBackend(raw)
	if err != nil {
		return "", err
	}
	switch src {
	case constants.SnapshotBackendXFS, constants.SnapshotBackendJFS:
		return src, nil
	case constants.SnapshotBackendCubestor:
		return "", ErrConvertSameBackend
	default:
		return "", fmt.Errorf("%w: %s", ErrConvertUnsupportedBackend, src)
	}
}

// XFS needs a local READY replica. JuiceFS can use any healthy node.
// Prefer the origin in both cases.
func selectConvertNode(src, originNodeID string, replicas []models.TemplateReplica, nodes []convertNode) (convertNode, error) {
	if len(nodes) == 0 {
		return convertNode{}, ErrConvertNoCompatibleNode
	}

	if src == constants.SnapshotBackendXFS {
		if node, ok := readyReplicaNode(originNodeID, replicas, nodes); ok {
			return node, nil
		}
		return convertNode{}, ErrConvertNoCompatibleNode
	}
	if node, ok := nodeByID(nodes, originNodeID); ok {
		return node, nil
	}
	return nodes[rand.Intn(len(nodes))], nil
}

func readyReplicaNode(originNodeID string, replicas []models.TemplateReplica, nodes []convertNode) (convertNode, bool) {
	originNodeID = strings.TrimSpace(originNodeID)
	var fallback convertNode
	for i := range replicas {
		replica := &replicas[i]
		if replica.Status != ReplicaStatusReady || replica.CleanupRequired {
			continue
		}
		node, ok := nodeByID(nodes, replica.NodeID)
		if !ok {
			continue
		}
		if originNodeID != "" && replica.NodeID == originNodeID {
			return node, true
		}
		if fallback.NodeID == "" {
			fallback = node
		}
	}
	return fallback, fallback.NodeID != ""
}

func nodeByID(nodes []convertNode, id string) (convertNode, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return convertNode{}, false
	}
	for _, node := range nodes {
		if node.NodeID == id {
			return node, true
		}
	}
	return convertNode{}, false
}

// sourcePackageForConvert returns the package ID and its source node.
// Shared JFS templates store packages under the host-fact variant id.
// Preferring originNodeID's READY variant keeps the copied memory snapshot
// aligned with OriginHostFactsJSON even when a peer node runs the copy.
func sourcePackageForConvert(templateID, originNodeID string, node convertNode, rows []models.TemplateReplica) (string, string) {
	templateID = strings.TrimSpace(templateID)
	originNodeID = strings.TrimSpace(originNodeID)
	var nodeVariant, fallback, fallbackNodeID string
	for _, row := range rows {
		if row.Status != ReplicaStatusReady || row.CleanupRequired {
			continue
		}
		variant := strings.TrimSpace(row.TemplateVariantID)
		if variant == "" {
			continue
		}
		if originNodeID != "" && row.NodeID == originNodeID {
			return variant, originNodeID
		}
		if row.NodeID == node.NodeID && nodeVariant == "" {
			nodeVariant = variant
		}
		if fallback == "" {
			fallback = variant
			fallbackNodeID = row.NodeID
		}
	}
	if nodeVariant != "" {
		return nodeVariant, node.NodeID
	}
	if fallback != "" {
		return fallback, fallbackNodeID
	}
	return templateID, originNodeID
}

type templateConvertPackage struct {
	executor, owner    convertNode
	sourceID, targetID string
}

func hasHF1Replica(id string, rows []models.TemplateReplica) bool {
	for _, row := range rows {
		if row.Status == ReplicaStatusReady && !row.CleanupRequired && strings.HasPrefix(row.TemplateVariantID, id+"-"+hostcompat.VariantPolicyV1+"-") {
			return true
		}
	}
	return false
}

// XFS packages have the same local name on every host. For shared JFS
// packages the suffix already identifies the build host's compatibility group.
func templateVariantPackages(ctx context.Context, src, id, target string, preferred convertNode, nodes []convertNode, rows []models.TemplateReplica) ([]templateConvertPackage, error) {
	groups := make(map[string]int)
	var out []templateConvertPackage
	for _, r := range rows {
		if r.Status != ReplicaStatusReady || r.CleanupRequired {
			continue
		}
		p := templateConvertPackage{executor: preferred, owner: convertNode{NodeID: r.NodeID, NodeIP: r.NodeIP}}
		if src == constants.SnapshotBackendXFS {
			facts, ok := nodemeta.GetPersistedNodeHostFacts(ctx, r.NodeID)
			if !ok {
				return nil, fmt.Errorf("%w: missing host facts for %s", ErrConvertNoCompatibleNode, r.NodeID)
			}
			p.targetID, _, ok = hostcompat.TemplateVariantID(target, facts.CPUIDHash, facts.HostKernelRelease)
			if !ok {
				return nil, fmt.Errorf("%w: incomplete host facts for %s", ErrConvertNoCompatibleNode, r.NodeID)
			}
			p.sourceID = id
			p.executor, _ = nodeByID(nodes, r.NodeID)
			p.owner = p.executor
		} else {
			suffix, ok := strings.CutPrefix(r.TemplateVariantID, id+"-")
			if !ok || !strings.HasPrefix(suffix, hostcompat.VariantPolicyV1+"-") {
				continue
			}
			p.sourceID = r.TemplateVariantID
			p.targetID = target + "-" + suffix
		}
		if i, found := groups[p.targetID]; found {
			if out[i].executor.NodeID == "" || r.NodeID == preferred.NodeID {
				out[i] = p
			}
			continue
		}
		groups[p.targetID] = len(out)
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, ErrConvertNoCompatibleNode
	}
	for _, p := range out {
		if p.executor.NodeID == "" {
			return nil, fmt.Errorf("%w: %s", ErrConvertNoCompatibleNode, p.targetID)
		}
	}
	return out, nil
}
