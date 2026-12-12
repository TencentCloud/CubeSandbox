// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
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
		StorageBackend:      constants.SnapshotBackendXFS,
		Status:              StatusPartiallyReady,
		OriginSandboxID:     "sb-origin",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}

	t.Run("selects_failed_and_new_nodes_skipping_ready", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeC}
		})
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			{TemplateID: baseDef.TemplateID, NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusFailed},
			// node-c is newly added (no replica row yet).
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
		// Origin node-a is offline; only node-b (FAILED) and node-x (different CPUID) are healthy.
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

	t.Run("unsupported_s3_backend_fails", func(t *testing.T) {
		s3Def := *baseDef
		s3Def.StorageBackend = constants.SnapshotBackendS3
		_, _, _, _, err := resolveCommitRedoPlan(context.Background(), &s3Def, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "does not support cross-node redo") {
			t.Fatalf("expected unsupported backend error, got %v", err)
		}
	})

	t.Run("empty_storage_backend_normalizes_to_xfs", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
		})
		emptyBackendDef := *baseDef
		emptyBackendDef.StorageBackend = ""
		replicas := []models.TemplateReplica{
			{TemplateID: baseDef.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
		}
		_, _, compat, _, err := resolveCommitRedoPlan(context.Background(), &emptyBackendDef, &sandboxtypes.RedoTemplateFromImageReq{
			TemplateID: baseDef.TemplateID,
		}, replicas)
		if err != nil {
			t.Fatalf("unexpected err for empty default backend: %v", err)
		}
		if got := distributionScopeFromTargets(compat); strings.Join(got, ",") != "node-b" {
			t.Fatalf("compat = %v, want [node-b]", got)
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
		cubestorDef.StorageBackend = constants.SnapshotBackendCubestor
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
}

func TestRunRedoCommitTemplateJobXFS(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	def := &models.TemplateDefinition{
		TemplateID:          "tpl-commit-xfs",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendXFS,
		Status:              StatusPartiallyReady,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}

	cases := []struct {
		name           string
		replicateErr   error
		wantJobStatus  string
		wantTplStatus  string
		wantCleaned    []string
		wantReplicated []string
	}{
		{
			name:           "replicates_failed_node_and_converges_ready",
			wantJobStatus:  JobStatusReady,
			wantTplStatus:  StatusReady,
			wantCleaned:    []string{"node-c"},
			wantReplicated: []string{"10.0.0.3"},
		},
		{
			name:           "all_targets_fail_marks_redo_job_failed",
			replicateErr:   errors.New("target disk full"),
			wantJobStatus:  JobStatusFailed,
			wantTplStatus:  StatusPartiallyReady,
			wantCleaned:    []string{"node-c"},
			wantReplicated: []string{"10.0.0.3"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				cleanedNodes   []string
				replicatedSrc  string
				replicatedDsts []string
				upserted       = map[string]ReplicaStatus{}
				writes         = &jobWriteLog{}
			)

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, fields map[string]any) error {
				writes.record(fields)
				return nil
			})
			_, storedReq := newCommitFixtureRequests()
			storedReq.Backend = constants.SnapshotBackendXFS
			patches.ApplyFunc(GetTemplateRequest, func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
				return storedReq, nil
			})
			patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
				return []models.TemplateReplica{
					{TemplateID: def.TemplateID, NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
					{TemplateID: def.TemplateID, NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusReady},
					{TemplateID: def.TemplateID, NodeID: "node-c", NodeIP: "10.0.0.3", Status: ReplicaStatusFailed, CleanupRequired: true},
				}, nil
			})
			patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
				return node.NodeList{nodeA, nodeB, nodeC}
			})
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			patches.ApplyFunc(ensureRedoTemplateNotInUse, func(context.Context, string, string, string, bool, []*node.Node) error {
				return nil
			})
			patches.ApplyFunc(cleanupTemplateReplicasOnNodes, func(_ context.Context, _ string, _ []models.TemplateReplica, targets []*node.Node, _ string) error {
				mu.Lock()
				cleanedNodes = distributionScopeFromTargets(targets)
				mu.Unlock()
				return nil
			})
			patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(context.Context, *sandboxtypes.CreateCubeSandboxReq, string, string, []*node.Node) map[string]error {
				return nil
			})
			patches.ApplyFunc(cubelet.ReplicateSnapshotPackage, func(_ context.Context, src string, dsts []string, _ *cubeboxv1.ExportSnapshotPackageRequest) map[string]cubelet.SnapshotReplicationResult {
				mu.Lock()
				replicatedSrc = src
				replicatedDsts = append([]string(nil), dsts...)
				mu.Unlock()
				out := make(map[string]cubelet.SnapshotReplicationResult, len(dsts))
				for _, dst := range dsts {
					if tc.replicateErr != nil {
						out[dst] = cubelet.SnapshotReplicationResult{Err: tc.replicateErr}
					} else {
						out[dst] = cubelet.SnapshotReplicationResult{
							Response: &cubeboxv1.ImportSnapshotPackageResponse{
								Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
							},
						}
					}
				}
				return out
			})
			patches.ApplyFunc(UpsertReplica, func(_ context.Context, _ string, _ string, rep ReplicaStatus) error {
				mu.Lock()
				upserted[rep.NodeID] = rep
				mu.Unlock()
				return nil
			})
			patches.ApplyFunc(refreshTemplateReplicaSummary, func(context.Context, string, string) (string, error) {
				return "", nil
			})
			patches.ApplyFunc(GetTemplateInfo, func(context.Context, string) (*TemplateInfo, error) {
				return &TemplateInfo{
					TemplateID: def.TemplateID,
					Status:     tc.wantTplStatus,
				}, nil
			})

			runRedoCommitTemplateJob(context.Background(), "job-redo-"+tc.name, &sandboxtypes.RedoTemplateFromImageReq{
				TemplateID: def.TemplateID,
				FailedOnly: true,
			}, def)

			if got := writes.finalStatus(); got != tc.wantJobStatus {
				t.Fatalf("job status = %q, want %q (err=%q)", got, tc.wantJobStatus, writes.finalErrorMessage())
			}
			if replicatedSrc != "10.0.0.1" {
				t.Fatalf("replicatedSrc = %q, want 10.0.0.1", replicatedSrc)
			}
			if strings.Join(replicatedDsts, ",") != strings.Join(tc.wantReplicated, ",") {
				t.Fatalf("replicatedDsts = %v, want %v", replicatedDsts, tc.wantReplicated)
			}
			if strings.Join(cleanedNodes, ",") != strings.Join(tc.wantCleaned, ",") {
				t.Fatalf("cleanedNodes = %v, want %v", cleanedNodes, tc.wantCleaned)
			}
			wantRepStatus := ReplicaStatusReady
			if tc.replicateErr != nil {
				wantRepStatus = ReplicaStatusFailed
			}
			if upserted["node-c"].Status != wantRepStatus {
				t.Fatalf("node-c upserted status = %q, want %q", upserted["node-c"].Status, wantRepStatus)
			}
		})
	}
}

func TestRunRedoCommitTemplateJobCubestorConvergesReady(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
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
		writes         = &jobWriteLog{}
		updatedStatus  string
		cacheOrder     []string
		preCachedNodes []string
	)
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, fields map[string]any) error {
		writes.record(fields)
		return nil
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
		return node.NodeList{nodeA, nodeB}
	})
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.SnapshotStatus, func(context.Context, string, *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
		return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
	})
	patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(_ context.Context, _ *sandboxtypes.CreateCubeSandboxReq, _ string, _ string, targets []*node.Node) map[string]error {
		preCachedNodes = distributionScopeFromTargets(targets)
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
	if strings.Join(preCachedNodes, ",") != "node-b" {
		t.Fatalf("preCachedNodes = %v, want [node-b]", preCachedNodes)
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
	patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, fields map[string]any) error {
		writes.record(fields)
		return nil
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

	t.Run("xfs_sets_no_rebuild_and_scopes_in_use_to_target_only", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
			return []models.TemplateReplica{
				{TemplateID: "tpl-commit-plan", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
				{TemplateID: "tpl-commit-plan", NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusFailed},
			}, nil
		})
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
		})
		def := &models.TemplateDefinition{
			TemplateID:          "tpl-commit-plan",
			InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
			StorageBackend:      constants.SnapshotBackendXFS,
			Status:              StatusPartiallyReady,
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
		}
		plan, err := buildCommitRedoSubmissionPlan(context.Background(), def, latestJob, "job-redo-2", &sandboxtypes.RedoTemplateFromImageReq{
			Request:    &sandboxtypes.Request{RequestID: "req-redo"},
			TemplateID: "tpl-commit-plan",
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if plan.needsFullRebuild {
			t.Fatal("commit redo must never require full rebuild")
		}
		if plan.skipInUseCheck {
			t.Fatal("XFS commit redo with target nodes must check target in-use")
		}
		if got := distributionScopeFromTargets(plan.targetNodes); strings.Join(got, ",") != "node-b" {
			t.Fatalf("targetNodes = %v, want [node-b]", got)
		}
		if plan.redoJob.Operation != JobOperationRedo || plan.redoJob.ResumePhase != JobPhaseDistributing || plan.redoJob.AttemptNo != 2 {
			t.Fatalf("unexpected redoJob metadata: op=%q resume=%q attempt=%d", plan.redoJob.Operation, plan.redoJob.ResumePhase, plan.redoJob.AttemptNo)
		}
	})

	t.Run("cubestor_skips_destructive_in_use_check", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(ListReplicas, func(context.Context, string) ([]models.TemplateReplica, error) {
			return []models.TemplateReplica{
				{TemplateID: "tpl-commit-plan", NodeID: "node-a", NodeIP: "10.0.0.1", Status: ReplicaStatusReady},
			}, nil
		})
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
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
	})
}
