// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func commitTestOriginFactsJSON(t *testing.T, cpuidHash, kernel string) string {
	t.Helper()
	raw, err := json.Marshal(&nodemeta.HostFacts{
		CPUVendor:         "GenuineIntel",
		CPUModel:          "Intel Xeon",
		CPUIDHash:         cpuidHash,
		HostKernelRelease: kernel,
		KVMAPIVersion:     12,
	})
	if err != nil {
		t.Fatalf("marshal origin facts: %v", err)
	}
	return string(raw)
}

func TestCommitRedoPlanSelectionAndFailureCases(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.69", "")
	nodeIncompat := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")
	nodeNoFacts := &node.Node{InsID: "node-nf", IP: "10.0.0.10"}

	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")
	baseDef := &models.TemplateDefinition{
		TemplateID:          "tpl-commit-1",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendCubestor,
		Status:              StatusPartiallyReady,
		OriginSandboxID:     "sb-origin",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}

	t.Run("local_xfs_committed_template_rejected", func(t *testing.T) {
		xfsDef := *baseDef
		xfsDef.StorageBackend = constants.SnapshotBackendXFS
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), &xfsDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "does not support cross-node redo") {
			t.Fatalf("expected xfs cross-node redo rejection, got %v", err)
		}
	})

	t.Run("empty_storage_backend_normalizes_to_xfs_and_is_rejected", func(t *testing.T) {
		emptyDef := *baseDef
		emptyDef.StorageBackend = ""
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), &emptyDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "does not support cross-node redo") {
			t.Fatalf("expected default-xfs cross-node redo rejection, got %v", err)
		}
	})

	t.Run("selects_compatible_peers_skipping_ready_source", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeC}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		src, _, compat, incompat, err := resolveCommitRedoPlan(context.Background(), baseDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src.ID() != "node-a" {
			t.Fatalf("src = %s, want node-a", src.ID())
		}
		if len(incompat) != 0 {
			t.Fatalf("unexpected incompatible nodes: %v", incompat)
		}
		got := distributionScopeFromTargets(compat)
		if strings.Join(got, ",") != "node-b,node-c" {
			t.Fatalf("compatible targets = %v, want [node-b node-c]", got)
		}
	})

	t.Run("explicit_node_origin_uses_ready_peer_as_source", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			{TemplateID: baseDef.TemplateID, NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusReady},
		}
		src, _, compat, _, err := resolveCommitRedoPlan(context.Background(), baseDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID:        baseDef.TemplateID,
			DistributionScope: []string{"node-a"},
		}, replicas)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src.ID() != "node-b" {
			t.Fatalf("src = %s, want node-b", src.ID())
		}
		if got := distributionScopeFromTargets(compat); strings.Join(got, ",") != "node-a" {
			t.Fatalf("targets = %v, want [node-a]", got)
		}
	})

	t.Run("explicit_sole_ready_node_rejected", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), baseDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID:        baseDef.TemplateID,
			DistributionScope: []string{"node-a"},
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "only healthy READY replica") {
			t.Fatalf("expected sole-ready-replica error, got %v", err)
		}
	})

	t.Run("no_healthy_compatible_source_fails", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeB, nodeIncompat}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			{TemplateID: baseDef.TemplateID, NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusFailed},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), baseDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "no healthy compatible READY source replica") {
			t.Fatalf("expected no compatible source error, got %v", err)
		}
	})

	t.Run("all_targets_incompatible_host_facts_fails", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeIncompat, nodeNoFacts}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), baseDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "incompatible for warm snapshot restore") {
			t.Fatalf("expected host facts incompatibility error, got %v", err)
		}
	})

	t.Run("already_ready_everywhere_returns_no_failed_replicas", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
		})
		readyDef := *baseDef
		readyDef.Status = StatusReady
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			{TemplateID: baseDef.TemplateID, NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), &readyDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if !errors.Is(err, ErrNoFailedTemplateReplicas) {
			t.Fatalf("err = %v, want ErrNoFailedTemplateReplicas", err)
		}
	})

	t.Run("inherits_template_stored_distribution_scope", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeC}
		})
		scopedDef := *baseDef
		rawReq, _ := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{DistributionScope: []string{"node-a", "node-b"}})
		scopedDef.RequestJSON = string(rawReq)
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, compat, _, err := resolveCommitRedoPlan(context.Background(), &scopedDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got := distributionScopeFromTargets(compat); strings.Join(got, ",") != "node-b" {
			t.Fatalf("compat = %v, want [node-b] (node-c excluded by template scope)", got)
		}
	})

	t.Run("preserves_origin_machine_type_from_src_node_labels", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		srcLabeled := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
		srcLabeled.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
		diffMT := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
		diffMT.NodeLabels = map[string]string{constants.LabelMachineType: "sa6"}
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{srcLabeled, diffMT}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), baseDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "machine_type") {
			t.Fatalf("expected machine_type mismatch error, got %v", err)
		}
	})

	t.Run("shared_remote_failed_only_targets_nodes_missing_base_artifact", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(isReady, func() bool { return true })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeC}
		})
		patches.ApplyFunc(listArtifactNodePlacements, func(context.Context, string) ([]models.ArtifactNodePlacement, error) {
			return []models.ArtifactNodePlacement{
				{ArtifactID: "art-1", NodeID: "node-a"},
				{ArtifactID: "art-1", NodeID: "node-b"},
			}, nil
		})
		cubestorDef := *baseDef
		rawReq, _ := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
			Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "art-1"},
		})
		cubestorDef.RequestJSON = string(rawReq)
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, compat, _, err := resolveCommitRedoPlan(context.Background(), &cubestorDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
			FailedOnly: true,
		}, replicas)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got := distributionScopeFromTargets(compat); strings.Join(got, ",") != "node-c" {
			t.Fatalf("compat = %v, want [node-c]", got)
		}
	})

	t.Run("shared_remote_failed_only_ready_shared_image_returns_no_failed_replicas", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(isReady, func() bool { return true })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeC}
		})
		sharedImgDef := *baseDef
		sharedImgDef.Status = StatusReady
		rawReq, _ := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
			Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "art-1"},
			Containers: []*sandboxtypes.Container{
				{
					Name: "app",
					Image: &sandboxtypes.ImageSpec{
						Image:       "rfs-art-1",
						Annotations: map[string]string{constants.CubeAnnotationRootfsImageVolume: "img-art-1"},
					},
				},
			},
		})
		sharedImgDef.RequestJSON = string(rawReq)
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), &sharedImgDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
			FailedOnly: true,
		}, replicas)
		if !errors.Is(err, ErrNoFailedTemplateReplicas) {
			t.Fatalf("err = %v, want ErrNoFailedTemplateReplicas", err)
		}
	})
}

func TestRunRedoCommitTemplateJobCubestorConvergesReady(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeIncompat := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	def := &models.TemplateDefinition{
		TemplateID:          "tpl-commit-cubestor",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendCubestor,
		Status:              StatusPartiallyReady,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}

	var (
		writes          = &jobWriteLog{}
		updatedStatus   string
		preCachedTarget []string
		cacheOrder      []string
	)
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
		f := make(map[string]any, len(fields)+1)
		for k, v := range fields {
			f[k] = v
		}
		f["status"] = status
		writes.record(f)
		return true, nil
	})
	_, storedReq := newCommitFixtureRequests()
	storedReq.Backend = constants.SnapshotBackendCubestor
	patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return storedReq, nil
	})
	patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
		return []models.TemplateReplica{
			{TemplateID: def.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}, nil
	})
	patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{nodeA, nodeB, nodeIncompat}
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
		return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
	})
	patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(_ context.Context, _ *sandboxtypes.CreateCubeSandboxReq, _ string, _ string, targets []*node.Node) map[string]error {
		preCachedTarget = distributionScopeFromTargets(targets)
		return nil
	})
	patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, _ string) error {
		updatedStatus = status
		return nil
	})
	patches.ApplyFunc(invalidateTemplateCaches, func(string) { cacheOrder = append(cacheOrder, "invalidate") })
	patches.ApplyFunc(setTemplateLocalityCache, func(string, []ReplicaStatus) { cacheOrder = append(cacheOrder, "locality") })
	patches.ApplyFunc(localcache.RegisterTemplateReplica, func(string, string, int64) { cacheOrder = append(cacheOrder, "register") })
	patches.ApplyFunc(GetTemplateInfo, func(context.Context, string) (*TemplateInfo, error) {
		return &TemplateInfo{TemplateID: def.TemplateID, Status: updatedStatus}, nil
	})

	runRedoCommitTemplateJob(context.Background(), "job-redo-cubestor", &sandboxtypes.RedoTemplateFromImageReq{
		TemplateID: def.TemplateID,
	}, def)

	if got := writes.finalStatus(); got != JobStatusReady {
		t.Fatalf("job status = %q, want %q (err=%q)", got, JobStatusReady, writes.finalErrorMessage())
	}
	if updatedStatus != StatusReady {
		t.Fatalf("updatedStatus = %q, want %q", updatedStatus, StatusReady)
	}
	if strings.Join(preCachedTarget, ",") != "node-b" {
		t.Fatalf("preCachedTarget = %v, want [node-b]", preCachedTarget)
	}
	if strings.Join(cacheOrder, ",") != "invalidate,locality,register" {
		t.Fatalf("cacheOrder = %v, want [invalidate locality register]", cacheOrder)
	}
}

func TestRunRedoCommitTemplateJobCubestorPartialRedoDoesNotFalselyConvergeReady(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	def := &models.TemplateDefinition{
		TemplateID:          "tpl-commit-cubestor-partial",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendCubestor,
		Status:              StatusPartiallyReady,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}

	var (
		writes        = &jobWriteLog{}
		updatedStatus string
	)
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(isReady, func() bool { return true })
	patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
		f := make(map[string]any, len(fields)+1)
		for k, v := range fields {
			f[k] = v
		}
		f["status"] = status
		writes.record(f)
		return true, nil
	})
	_, storedReq := newCommitFixtureRequests()
	storedReq.Backend = constants.SnapshotBackendCubestor
	storedReq.Annotations[constants.CubeAnnotationRootfsArtifactID] = "art-1"
	patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return storedReq, nil
	})
	patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
		return []models.TemplateReplica{
			{TemplateID: def.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}, nil
	})
	patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{nodeA, nodeB, nodeC}
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
		return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
	})
	patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(context.Context, *sandboxtypes.CreateCubeSandboxReq, string, string, []*node.Node) map[string]error {
		return nil
	})
	// After redoing only node-b, node-c is still missing art-1 placement.
	patches.ApplyFunc(listArtifactNodePlacements, func(context.Context, string) ([]models.ArtifactNodePlacement, error) {
		return []models.ArtifactNodePlacement{
			{ArtifactID: "art-1", NodeID: "node-a"},
			{ArtifactID: "art-1", NodeID: "node-b"},
		}, nil
	})
	patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, _ string) error {
		updatedStatus = status
		return nil
	})
	patches.ApplyFunc(invalidateTemplateCaches, func(string) {})
	patches.ApplyFunc(setTemplateLocalityCache, func(string, []ReplicaStatus) {})
	patches.ApplyFunc(localcache.RegisterTemplateReplica, func(string, string, int64) {})
	patches.ApplyFunc(GetTemplateInfo, func(context.Context, string) (*TemplateInfo, error) {
		return &TemplateInfo{TemplateID: def.TemplateID, Status: updatedStatus}, nil
	})

	runRedoCommitTemplateJob(context.Background(), "job-redo-cubestor-partial", &sandboxtypes.RedoTemplateFromImageReq{
		TemplateID:        def.TemplateID,
		DistributionScope: []string{"node-b"},
	}, def)

	if got := writes.finalStatus(); got != JobStatusReady {
		t.Fatalf("job status = %q, want %q", got, JobStatusReady)
	}
	if updatedStatus != StatusPartiallyReady {
		t.Fatalf("updatedStatus = %q, want %q (node-c still missing base artifact)", updatedStatus, StatusPartiallyReady)
	}
}

func TestBuildCommitRedoSubmissionPlan(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	latestJob := &models.TemplateImageJob{
		JobID:      "job-commit-1",
		TemplateID: "tpl-commit-plan",
		Operation:  JobOperationCommit,
		AttemptNo:  1,
		Phase:      JobPhaseRegistering,
		Status:     JobStatusReady,
	}

	t.Run("xfs_rejected_as_origin_pinned", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
			return []models.TemplateReplica{
				{TemplateID: "tpl-commit-plan", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			}, nil
		})
		def := &models.TemplateDefinition{
			TemplateID:          "tpl-commit-plan",
			InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
			StorageBackend:      constants.SnapshotBackendXFS,
			Status:              StatusReady,
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
		}
		_, err := buildCommitRedoSubmissionPlan(context.Background(), def, latestJob, "job-redo-2", &sandboxtypes.RedoTemplateFromImageReq{
			Request:    &sandboxtypes.Request{RequestID: "req-redo"},
			TemplateID: "tpl-commit-plan",
		})
		if err == nil || !strings.Contains(err.Error(), "does not support cross-node redo") {
			t.Fatalf("expected xfs cross-node redo rejection, got %v", err)
		}
	})

	t.Run("cubestor_skips_destructive_in_use_check", func(t *testing.T) {
		nodeIncompat := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
			return []models.TemplateReplica{
				{TemplateID: "tpl-commit-plan", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			}, nil
		})
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeIncompat}
		})
		def := &models.TemplateDefinition{
			TemplateID:          "tpl-commit-plan",
			InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
			StorageBackend:      constants.SnapshotBackendCubestor,
			Status:              StatusPartiallyReady,
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
		}
		plan, err := buildCommitRedoSubmissionPlan(context.Background(), def, latestJob, "job-redo-3", &sandboxtypes.RedoTemplateFromImageReq{
			Request:    &sandboxtypes.Request{RequestID: "req-redo-3"},
			TemplateID: "tpl-commit-plan",
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if plan.needsFullRebuild {
			t.Fatal("commit redo must never require full rebuild")
		}
		if !plan.skipInUseCheck {
			t.Fatal("shared-remote commit redo must skip destructive in-use check")
		}
		if got := distributionScopeFromTargets(plan.targetNodes); strings.Join(got, ",") != "node-b" {
			t.Fatalf("target nodes = %v, want [node-b]", got)
		}
	})
}

func TestCommitRedoJobPreservesDefinitionImageInfo(t *testing.T) {
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.TemplateDefinition{}, &models.TemplateReplica{}, &models.TemplateImageJob{}, &models.SnapshotRecord{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	oldDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldDB })

	const (
		templateID = "tpl-commit-image-info"
		wantImage  = "docker.io/library/ubuntu:22.04"
	)
	invalidateTemplateCaches(templateID)
	t.Cleanup(func() { invalidateTemplateCaches(templateID) })

	reqBytes, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Containers: []*sandboxtypes.Container{
			{
				Name:  "app",
				Image: &sandboxtypes.ImageSpec{Image: wantImage},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if err := db.Create(&models.TemplateDefinition{
		TemplateID:      templateID,
		InstanceType:    cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:  constants.SnapshotBackendCubestor,
		Status:          StatusReady,
		OriginSandboxID: "sb-origin",
		OriginNodeID:    "node-a",
		RequestJSON:     string(reqBytes),
	}).Error; err != nil {
		t.Fatalf("seed definition: %v", err)
	}
	// A committed-template REDO job carries no SourceImageRef / SourceImageDigest.
	if err := db.Create(&models.TemplateImageJob{
		JobID:          "job-commit-redo-1",
		TemplateID:     templateID,
		RequestID:      "req-commit-redo-1",
		AttemptNo:      2,
		Operation:      JobOperationRedo,
		InstanceType:   cubeboxv1.InstanceType_cubebox.String(),
		Status:         JobStatusReady,
		Phase:          JobPhaseReady,
		SourceImageRef: "",
	}).Error; err != nil {
		t.Fatalf("seed redo job: %v", err)
	}

	info, err := GetTemplateInfo(context.Background(), templateID)
	if err != nil {
		t.Fatalf("GetTemplateInfo: %v", err)
	}
	if info.ImageInfo != wantImage {
		t.Fatalf("GetTemplateInfo.ImageInfo = %q, want %q", info.ImageInfo, wantImage)
	}

	list, err := ListTemplates(context.Background())
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	var found *TemplateInfo
	for i := range list {
		if list[i].TemplateID == templateID {
			found = &list[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("ListTemplates missing %s", templateID)
	}
	if found.ImageInfo != wantImage {
		t.Fatalf("ListTemplates.ImageInfo = %q, want %q", found.ImageInfo, wantImage)
	}
}

func TestRunRedoCommitTemplateJobOutOfScopeNodeFailureKeepsTemplateReadyAndReportsJobError(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	_, storedReq := newCommitFixtureRequests()
	storedReq.Backend = constants.SnapshotBackendCubestor
	storedReq.DistributionScope = []string{"node-b"}
	storedReq.Annotations[constants.CubeAnnotationRootfsArtifactID] = "art-1"
	reqJSON, err := json.Marshal(storedReq)
	if err != nil {
		t.Fatalf("marshal storedReq: %v", err)
	}

	def := &models.TemplateDefinition{
		TemplateID:          "tpl-commit-out-of-scope-redo",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendCubestor,
		Status:              StatusReady,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
		RequestJSON:         string(reqJSON),
	}

	var (
		writes           = &jobWriteLog{}
		updatedStatus    string
		updatedLastError string
	)
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(isReady, func() bool { return true })
	patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
		f := make(map[string]any, len(fields)+1)
		for k, v := range fields {
			f[k] = v
		}
		f["status"] = status
		writes.record(f)
		return true, nil
	})
	patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return storedReq, nil
	})
	patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
		return []models.TemplateReplica{
			{TemplateID: def.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}, nil
	})
	patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{nodeA, nodeB, nodeC}
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
		return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
	})
	patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(_ context.Context, _ *sandboxtypes.CreateCubeSandboxReq, _ string, _ string, targets []*node.Node) map[string]error {
		return map[string]error{"node-c": errors.New("push to node-c failed")}
	})
	patches.ApplyFunc(listArtifactNodePlacements, func(context.Context, string) ([]models.ArtifactNodePlacement, error) {
		return []models.ArtifactNodePlacement{
			{ArtifactID: "art-1", NodeID: "node-b"},
		}, nil
	})
	patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, lastErr string) error {
		updatedStatus = status
		updatedLastError = lastErr
		return nil
	})
	patches.ApplyFunc(invalidateTemplateCaches, func(string) {})
	patches.ApplyFunc(setTemplateLocalityCache, func(string, []ReplicaStatus) {})
	patches.ApplyFunc(localcache.RegisterTemplateReplica, func(string, string, int64) {})
	patches.ApplyFunc(GetTemplateInfo, func(context.Context, string) (*TemplateInfo, error) {
		return &TemplateInfo{TemplateID: def.TemplateID, Status: updatedStatus}, nil
	})

	runRedoCommitTemplateJob(context.Background(), "job-redo-out-of-scope", &sandboxtypes.RedoTemplateFromImageReq{
		TemplateID:        def.TemplateID,
		DistributionScope: []string{"node-c"},
	}, def)

	if updatedStatus != StatusReady {
		t.Fatalf("template status = %q, want %q (lastErr=%q)", updatedStatus, StatusReady, updatedLastError)
	}
	if updatedLastError != "" {
		t.Fatalf("template lastError = %q, want empty", updatedLastError)
	}
	if got := writes.finalStatus(); got != JobStatusFailed {
		t.Fatalf("job status = %q, want %q", got, JobStatusFailed)
	}
	if msg := writes.finalErrorMessage(); !strings.Contains(msg, "push to node-c failed") {
		t.Fatalf("job error_message = %q, want push failure", msg)
	}
	lastWrite := writes.writes[len(writes.writes)-1]
	exp, _ := lastWrite["expected_node_count"].(int32)
	rdy, _ := lastWrite["ready_node_count"].(int32)
	failed, _ := lastWrite["failed_node_count"].(int32)
	if exp != 2 || rdy != 2 || failed != 0 {
		t.Fatalf("counts = (expected=%d, ready=%d, failed=%d), want (2, 2, 0)", exp, rdy, failed)
	}
}

func TestRunRedoCommitTemplateJobRecoversPanic(t *testing.T) {
	def := &models.TemplateDefinition{
		TemplateID:      "tpl-commit-redo-panic",
		InstanceType:    cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:  constants.SnapshotBackendCubestor,
		Status:          StatusReady,
		OriginSandboxID: "sb-1",
		OriginNodeID:    "node-a",
	}

	writes := &jobWriteLog{}
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
		f := make(map[string]any, len(fields)+1)
		for k, v := range fields {
			f[k] = v
		}
		f["status"] = status
		writes.record(f)
		return true, nil
	})
	patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		panic("boom in commit redo")
	})

	runRedoCommitTemplateJob(context.Background(), "job-redo-panic", &sandboxtypes.RedoTemplateFromImageReq{
		TemplateID: def.TemplateID,
	}, def)

	if got := writes.finalStatus(); got != JobStatusFailed {
		t.Fatalf("job status = %q, want %q", got, JobStatusFailed)
	}
	if msg := writes.finalErrorMessage(); !strings.Contains(msg, "commit redo job panic: boom in commit redo") {
		t.Fatalf("job error_message = %q, want panic detail", msg)
	}
}

func TestRunRedoTemplateImageJobFailsOnDefinitionDBError(t *testing.T) {
	writes := &jobWriteLog{}
	imageJobLookupCalled := false

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) {
		return nil, errors.New("mysql connection reset")
	})
	// The terminal FAILED write is the conditional helper (transitionTemplateImageJob),
	// not updateTemplateImageJob; record it so the assertion sees the failure it
	// actually persisted.
	patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
		f := make(map[string]any, len(fields)+1)
		for k, v := range fields {
			f[k] = v
		}
		f["status"] = status
		writes.record(f)
		return true, nil
	})
	patches.ApplyFunc(getTemplateImageJobRecordByID, func(context.Context, string) (*models.TemplateImageJob, error) {
		imageJobLookupCalled = true
		return nil, errors.New("should not fall through")
	})

	runRedoTemplateImageJob(context.Background(), "job-redo-db-err", &sandboxtypes.RedoTemplateFromImageReq{
		TemplateID: "tpl-db-err",
	}, "http://127.0.0.1:8089")

	if imageJobLookupCalled {
		t.Fatal("expected GetDefinition DB error not to fall through to image-template redo path")
	}
	if got := writes.finalStatus(); got != JobStatusFailed {
		t.Fatalf("job status = %q, want %q", got, JobStatusFailed)
	}
	if msg := writes.finalErrorMessage(); !strings.Contains(msg, "mysql connection reset") {
		t.Fatalf("job error_message = %q, want DB error detail", msg)
	}
}

func TestBuildRedoSubmissionPlanRejectsLegacyCommitTemplate(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.TemplateDefinition{}, &models.TemplateReplica{}, &models.TemplateImageJob{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	def := &models.TemplateDefinition{
		TemplateID:      "tpl-legacy-commit",
		InstanceType:    cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:  constants.SnapshotBackendCubestor,
		Status:          StatusReady,
		OriginSandboxID: "",
	}
	if err := db.Create(def).Error; err != nil {
		t.Fatalf("seed def: %v", err)
	}
	if err := db.Create(&models.TemplateImageJob{
		JobID:        "job-legacy-commit",
		TemplateID:   def.TemplateID,
		RequestID:    "req-legacy-commit",
		AttemptNo:    1,
		Operation:    JobOperationCommit,
		InstanceType: def.InstanceType,
		Status:       JobStatusReady,
		Phase:        JobPhaseReady,
	}).Error; err != nil {
		t.Fatalf("seed job: %v", err)
	}

	_, err = buildRedoSubmissionPlan(context.Background(), db, def, "job-redo-legacy", &sandboxtypes.RedoTemplateFromImageReq{
		TemplateID: def.TemplateID,
	})
	if err == nil || !strings.Contains(err.Error(), "legacy committed template") || !strings.Contains(err.Error(), "re-commit") {
		t.Fatalf("err = %v, want legacy committed template re-commit error", err)
	}
}

func TestCommitRedoUsesFrozenOriginMachineType(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.70", "")
	nodeB.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.71", "")
	nodeC.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
	nodeX := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu1", "6.6.71", "")
	nodeX.NodeLabels = map[string]string{constants.LabelMachineType: "sa6"}
	def := &models.TemplateDefinition{
		TemplateID:          "tpl-commit-frozen-mt",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendCubestor,
		Status:              StatusReady,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}
	replicas := []models.TemplateReplica{
		{
			TemplateID:          def.TemplateID,
			NodeID:              "node-b",
			NodeIP:              "10.0.0.2",
			Status:              ReplicaStatusReady,
			OriginHostFactsJSON: factsJSON,
			OriginMachineType:   "sa5",
		},
	}

	t.Run("plan_uses_frozen_replica_metadata", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeB, nodeC, nodeX}
		})
		src, _, compat, incompat, err := resolveCommitRedoPlan(context.Background(), def, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: def.TemplateID,
		}, replicas)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src.ID() != "node-b" {
			t.Fatalf("src = %s, want node-b", src.ID())
		}
		if got := distributionScopeFromTargets(compat); strings.Join(got, ",") != "node-c" {
			t.Fatalf("compatible targets = %v, want [node-c]", got)
		}
		if len(incompat) != 1 || incompat[0].node.ID() != "node-x" {
			t.Fatalf("incompatible = %+v, want only node-x", incompat)
		}
	})

	t.Run("unbound_live_source_label_does_not_override_frozen_machine_type", func(t *testing.T) {
		localcache.ResetNodeCacheForTest()
		srcNode := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
		srcNode.NodeLabels = map[string]string{constants.LabelMachineType: ""}
		unboundDef := *def
		unboundDef.OriginNodeID = srcNode.ID()
		unboundReplicas := []models.TemplateReplica{
			{
				TemplateID:          unboundDef.TemplateID,
				NodeID:              srcNode.ID(),
				NodeIP:              srcNode.HostIP(),
				Status:              ReplicaStatusReady,
				OriginHostFactsJSON: factsJSON,
				OriginMachineType:   "sa5",
			},
		}
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{srcNode, nodeC, nodeX}
		})
		healthy := node.NodeList{srcNode, nodeC, nodeX}
		src, _, err := selectCommitRedoSourceReplica(&unboundDef, unboundReplicas, healthy, nil)
		if err != nil || src.ID() != srcNode.ID() {
			t.Fatalf("selected src = %v err=%v, want %s", src, err, srcNode.ID())
		}
		gotSrc, _, compat, incompat, err := resolveCommitRedoPlan(context.Background(), &unboundDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: unboundDef.TemplateID,
		}, unboundReplicas)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if gotSrc.ID() != srcNode.ID() {
			t.Fatalf("plan src = %s, want %s", gotSrc.ID(), srcNode.ID())
		}
		if got := distributionScopeFromTargets(compat); strings.Join(got, ",") != "node-c" {
			t.Fatalf("compatible targets = %v, want [node-c]", got)
		}
		if len(incompat) != 1 || incompat[0].node.ID() != "node-x" {
			t.Fatalf("incompatible = %+v, want only node-x", incompat)
		}
	})

	t.Run("job_consumes_frozen_metadata", func(t *testing.T) {
		_, storedReq := newCommitFixtureRequests()
		storedReq.Backend = constants.SnapshotBackendCubestor
		writes := &jobWriteLog{}
		var (
			updatedStatus string
			preCached     []string
		)
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
			f := make(map[string]any, len(fields)+1)
			for k, v := range fields {
				f[k] = v
			}
			f["status"] = status
			writes.record(f)
			return true, nil
		})
		patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
			return storedReq, nil
		})
		patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
			return replicas, nil
		})
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeB, nodeC, nodeX}
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
			return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
		})
		patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(_ context.Context, _ *sandboxtypes.CreateCubeSandboxReq, _ string, _ string, targets []*node.Node) map[string]error {
			preCached = distributionScopeFromTargets(targets)
			return nil
		})
		patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, _ string) error {
			updatedStatus = status
			return nil
		})
		patches.ApplyFunc(invalidateTemplateCaches, func(string) {})
		patches.ApplyFunc(setTemplateLocalityCache, func(string, []ReplicaStatus) {})
		patches.ApplyFunc(localcache.RegisterTemplateReplica, func(string, string, int64) {})
		patches.ApplyFunc(GetTemplateInfo, func(context.Context, string) (*TemplateInfo, error) {
			return &TemplateInfo{TemplateID: def.TemplateID, Status: updatedStatus}, nil
		})

		runRedoCommitTemplateJob(context.Background(), "job-commit-frozen-mt", &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: def.TemplateID,
		}, def)

		if got := writes.finalStatus(); got != JobStatusReady {
			t.Fatalf("job status = %q, want %q (err=%q)", got, JobStatusReady, writes.finalErrorMessage())
		}
		if updatedStatus != StatusReady {
			t.Fatalf("updatedStatus = %q, want %q", updatedStatus, StatusReady)
		}
		if strings.Join(preCached, ",") != "node-c" {
			t.Fatalf("preCached = %v, want [node-c]", preCached)
		}
	})
}

func TestCommitRedoFailedOnlyMixedCPU(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeX := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")
	artifactReqJSON, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
		Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "art-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sharedImageReqJSON, err := json.Marshal(&sandboxtypes.CreateCubeSandboxReq{
		Containers: []*sandboxtypes.Container{
			{
				Name: "app",
				Image: &sandboxtypes.ImageSpec{
					Image:       "rfs-art-1",
					Annotations: map[string]string{constants.CubeAnnotationRootfsImageVolume: "img-art-1"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	replicas := []models.TemplateReplica{
		{TemplateID: "tpl-commit-mixed", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
	}

	t.Run("ready_jfs_failed_only_returns_no_failed_replicas", func(t *testing.T) {
		def := &models.TemplateDefinition{
			TemplateID:          "tpl-commit-mixed-ready",
			InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
			StorageBackend:      constants.SnapshotBackendJFS,
			Status:              StatusReady,
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
			RequestJSON:         string(artifactReqJSON),
		}
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(isReady, func() bool { return true })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeX}
		})
		patches.ApplyFunc(listArtifactNodePlacements, func(context.Context, string) ([]models.ArtifactNodePlacement, error) {
			return nil, nil
		})
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), def, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: def.TemplateID,
			FailedOnly: true,
		}, replicas)
		if !errors.Is(err, ErrNoFailedTemplateReplicas) {
			t.Fatalf("err = %v, want ErrNoFailedTemplateReplicas", err)
		}
	})

	t.Run("explicit_incompatible_node_still_rejected", func(t *testing.T) {
		def := &models.TemplateDefinition{
			TemplateID:          "tpl-commit-mixed-explicit",
			InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
			StorageBackend:      constants.SnapshotBackendJFS,
			Status:              StatusReady,
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
			RequestJSON:         string(artifactReqJSON),
		}
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(isReady, func() bool { return true })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeX}
		})
		patches.ApplyFunc(listArtifactNodePlacements, func(context.Context, string) ([]models.ArtifactNodePlacement, error) {
			return nil, nil
		})
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), def, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID:        def.TemplateID,
			FailedOnly:        true,
			DistributionScope: []string{"node-x"},
		}, replicas)
		if err == nil || !strings.Contains(err.Error(), "incompatible for warm snapshot restore") {
			t.Fatalf("err = %v, want explicit incompatible node error", err)
		}
		if errors.Is(err, ErrNoFailedTemplateReplicas) {
			t.Fatalf("explicit incompatible node must not collapse to ErrNoFailedTemplateReplicas")
		}
	})

	for _, tc := range []struct {
		name    string
		backend string
		reqJSON []byte
	}{
		{name: "cubestor_shared_image", backend: constants.SnapshotBackendCubestor, reqJSON: sharedImageReqJSON},
		{name: "jfs_artifact", backend: constants.SnapshotBackendJFS, reqJSON: artifactReqJSON},
	} {
		t.Run("legacy_partially_ready_"+tc.name+"_converges_ready", func(t *testing.T) {
			def := &models.TemplateDefinition{
				TemplateID:          "tpl-commit-legacy-" + tc.name,
				InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
				StorageBackend:      tc.backend,
				Status:              StatusPartiallyReady,
				OriginSandboxID:     "sb-1",
				OriginNodeID:        "node-a",
				OriginHostFactsJSON: factsJSON,
				RequestJSON:         string(tc.reqJSON),
			}
			localReplicas := []models.TemplateReplica{
				{TemplateID: def.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			}
			_, storedReq := newCommitFixtureRequests()
			storedReq.Backend = tc.backend
			writes := &jobWriteLog{}
			var updatedStatus, updatedLastError string
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(isReady, func() bool { return true })
			patches.ApplyFunc(listArtifactNodePlacements, func(context.Context, string) ([]models.ArtifactNodePlacement, error) {
				return nil, nil
			})
			patches.ApplyFunc(transitionTemplateImageJob, func(_ context.Context, _ string, status string, fields map[string]any) (bool, error) {
				f := make(map[string]any, len(fields)+1)
				for k, v := range fields {
					f[k] = v
				}
				f["status"] = status
				writes.record(f)
				return true, nil
			})
			patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
				return storedReq, nil
			})
			patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
				return localReplicas, nil
			})
			patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
				return node.NodeList{nodeA, nodeX}
			})
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
				return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
			})
			patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(context.Context, *sandboxtypes.CreateCubeSandboxReq, string, string, []*node.Node) map[string]error {
				return nil
			})
			patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, lastErr string) error {
				updatedStatus = status
				updatedLastError = lastErr
				return nil
			})
			patches.ApplyFunc(invalidateTemplateCaches, func(string) {})
			patches.ApplyFunc(setTemplateLocalityCache, func(string, []ReplicaStatus) {})
			patches.ApplyFunc(localcache.RegisterTemplateReplica, func(string, string, int64) {})
			patches.ApplyFunc(GetTemplateInfo, func(context.Context, string) (*TemplateInfo, error) {
				return &TemplateInfo{TemplateID: def.TemplateID, Status: updatedStatus}, nil
			})

			runRedoCommitTemplateJob(context.Background(), "job-commit-legacy-"+tc.name, &sandboxtypes.RedoTemplateFromImageReq{
				TemplateID: def.TemplateID,
				FailedOnly: true,
			}, def)

			if got := writes.finalStatus(); got != JobStatusReady {
				t.Fatalf("job status = %q, want %q (err=%q)", got, JobStatusReady, writes.finalErrorMessage())
			}
			if updatedStatus != StatusReady || updatedLastError != "" {
				t.Fatalf("template status = %q lastErr=%q, want READY with empty error", updatedStatus, updatedLastError)
			}
		})
	}
}
