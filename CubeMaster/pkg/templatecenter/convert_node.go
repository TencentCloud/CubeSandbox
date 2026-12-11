// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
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

type convertReplica struct {
	NodeID string
	NodeIP string
	Status string
}

// SelectConvertNode picks the Cubelet that reads the source package and
// writes the cubestor package.
//
// Only xfs → cubestor and juicefs → cubestor are accepted. An xfs source
// runs on a node that already has a READY replica, preferring the origin.
// A juicefs source runs on the origin when that node is healthy, otherwise
// on any healthy node.
func SelectConvertNode(sourceBackend, targetBackend, originNodeID string, replicas []convertReplica, nodes []convertNode, rng *rand.Rand) (convertNode, error) {
	src, err := constants.NormalizeSnapshotBackend(sourceBackend)
	if err != nil {
		return convertNode{}, err
	}
	dst, err := constants.NormalizeSnapshotBackend(targetBackend)
	if err != nil {
		return convertNode{}, err
	}
	if src == dst {
		return convertNode{}, ErrConvertSameBackend
	}
	if !convertibleToCubestor(src, dst) {
		return convertNode{}, fmt.Errorf("%w: %s -> %s", ErrConvertUnsupportedBackend, src, dst)
	}
	if len(nodes) == 0 {
		return convertNode{}, ErrConvertNoCompatibleNode
	}
	if rng == nil {
		rng = rand.New(rand.NewSource(1))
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
	return nodes[rng.Intn(len(nodes))], nil
}

func convertibleToCubestor(src, dst string) bool {
	if dst != constants.SnapshotBackendCubestor {
		return false
	}
	return src == constants.SnapshotBackendXFS || src == constants.SnapshotBackendJFS
}

func convertibleSnapshotBackend(backend string) bool {
	switch backend {
	case constants.SnapshotBackendXFS, constants.SnapshotBackendJFS, constants.SnapshotBackendCubestor:
		return true
	default:
		return false
	}
}

func readyReplicaNode(originNodeID string, replicas []convertReplica, nodes []convertNode) (convertNode, bool) {
	originNodeID = strings.TrimSpace(originNodeID)
	var fallback *convertNode
	for _, replica := range replicas {
		if replica.Status != ReplicaStatusReady {
			continue
		}
		node, ok := nodeByID(nodes, replica.NodeID)
		if !ok {
			continue
		}
		if originNodeID != "" && replica.NodeID == originNodeID {
			return node, true
		}
		if fallback == nil {
			copied := node
			fallback = &copied
		}
	}
	if fallback == nil {
		return convertNode{}, false
	}
	return *fallback, true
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

// sourcePackageID is the on-disk package id Cubelet should read. Shared
// remote templates store that package under the replica variant id.
func sourcePackageID(templateID string, node convertNode, rows []models.TemplateReplica) string {
	templateID = strings.TrimSpace(templateID)
	var fallback string
	for _, row := range rows {
		if row.Status != ReplicaStatusReady {
			continue
		}
		variant := strings.TrimSpace(row.TemplateVariantID)
		if variant == "" {
			continue
		}
		if row.NodeID == node.NodeID {
			return variant
		}
		if fallback == "" {
			fallback = variant
		}
	}
	if fallback != "" {
		return fallback
	}
	return templateID
}

func replicasFromModels(rows []models.TemplateReplica) []convertReplica {
	out := make([]convertReplica, 0, len(rows))
	for _, row := range rows {
		out = append(out, convertReplica{NodeID: row.NodeID, NodeIP: row.NodeIP, Status: row.Status})
	}
	return out
}
