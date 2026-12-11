// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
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

func makeCommitTestNode(id, ip, cpuidHash, kernel, taint string) *node.Node {
	return &node.Node{
		InsID: id,
		IP:    ip,
		HostFacts: &node.HostFacts{
			CPUVendor:         "GenuineIntel",
			CPUModel:          "Intel Xeon",
			CPUIDHash:         cpuidHash,
			HostKernelRelease: kernel,
			KVMAPIVersion:     12,
			KVMModuleTaint:    taint,
		},
	}
}

type commitDistributeCase struct {
	name             string
	backend          string
	nodes            node.NodeList
	baseFailed       map[string]error
	replicateErrByEp map[string]error
	updateStatusErr  error
	wantJobStatus    string
	wantTplStatus    string
	wantReplicateDst []string
	wantCleanedEps   []string
	wantReplicaState map[string]string
}

func TestCommitMultiNodeDistribution(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.69", "")

	cases := []commitDistributeCase{
		{
			name:             "xfs_replicates_all_healthy_ready",
			backend:          constants.SnapshotBackendXFS,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantReplicateDst: []string{"10.0.0.2", "10.0.0.3"},
			wantReplicaState: map[string]string{"node-a": ReplicaStatusReady, "node-b": ReplicaStatusReady, "node-c": ReplicaStatusReady},
		},
		{
			name:             "default_empty_backend_normalizes_to_xfs_and_replicates",
			backend:          "",
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantReplicateDst: []string{"10.0.0.2", "10.0.0.3"},
			wantReplicaState: map[string]string{"node-a": ReplicaStatusReady, "node-b": ReplicaStatusReady, "node-c": ReplicaStatusReady},
		},
		{
			name:             "cubecow_alias_normalizes_to_xfs_and_replicates",
			backend:          "cubecow",
			nodes:            node.NodeList{nodeA, nodeB},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantReplicateDst: []string{"10.0.0.2"},
			wantReplicaState: map[string]string{"node-a": ReplicaStatusReady, "node-b": ReplicaStatusReady},
		},
		{
			name:             "xfs_partial_failure_partially_ready",
			backend:          constants.SnapshotBackendXFS,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			replicateErrByEp: map[string]error{"10.0.0.3": errors.New("disk full")},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusPartiallyReady,
			wantReplicateDst: []string{"10.0.0.2", "10.0.0.3"},
			wantReplicaState: map[string]string{"node-a": ReplicaStatusReady, "node-b": ReplicaStatusReady, "node-c": ReplicaStatusFailed},
		},
		{
			name:             "xfs_base_artifact_failure_skips_replication_for_node",
			backend:          constants.SnapshotBackendXFS,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			baseFailed:       map[string]error{"node-c": errors.New("base artifact pull failed")},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusPartiallyReady,
			wantReplicateDst: []string{"10.0.0.2"},
			wantReplicaState: map[string]string{"node-a": ReplicaStatusReady, "node-b": ReplicaStatusReady, "node-c": ReplicaStatusFailed},
		},
		{
			name:             "xfs_update_status_failure_cleans_up_replicated_targets",
			backend:          constants.SnapshotBackendXFS,
			nodes:            node.NodeList{nodeA, nodeB},
			updateStatusErr:  errors.New("db unavailable"),
			wantJobStatus:    JobStatusFailed,
			wantReplicateDst: []string{"10.0.0.2"},
			wantCleanedEps:   []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name:          "cubestor_skips_local_replication",
			backend:       constants.SnapshotBackendCubestor,
			nodes:         node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus: JobStatusReady,
			wantTplStatus: StatusReady,
		},
		{
			name:          "deprecated_s3_skips_local_replication",
			backend:       constants.SnapshotBackendS3,
			nodes:         node.NodeList{nodeA, nodeB},
			wantJobStatus: JobStatusReady,
			wantTplStatus: StatusReady,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				replicatedDsts []string
				cleanedEps     []string
				upserted       = map[string]ReplicaStatus{}
				finalTplStatus string
			)

			writes := stubCommitJob(t, commitJobStubs{
				status: func(_ context.Context, _ string, _ *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
					return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
				},
				cleanup: func(_ context.Context, ep string, _ *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
					mu.Lock()
					cleanedEps = append(cleanedEps, ep)
					mu.Unlock()
					return successCleanup(), nil
				},
			})
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)

			patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList { return tc.nodes })
			patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(context.Context, *sandboxtypes.CreateCubeSandboxReq, string, string, []*node.Node) map[string]error {
				return tc.baseFailed
			})
			patches.ApplyFunc(cubelet.ReplicateSnapshotPackage, func(_ context.Context, _ string, dsts []string, _ *cubeboxv1.ExportSnapshotPackageRequest) map[string]cubelet.SnapshotReplicationResult {
				mu.Lock()
				replicatedDsts = append([]string(nil), dsts...)
				mu.Unlock()
				out := make(map[string]cubelet.SnapshotReplicationResult, len(dsts))
				for _, dst := range dsts {
					if err := tc.replicateErrByEp[dst]; err != nil {
						out[dst] = cubelet.SnapshotReplicationResult{Err: err}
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
			patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, _ string) error {
				if tc.updateStatusErr != nil {
					return tc.updateStatusErr
				}
				mu.Lock()
				finalTplStatus = status
				mu.Unlock()
				return nil
			})
			patches.ApplyFunc(cleanupTemplateMetadata, func(context.Context, string) error { return nil })

			createReq, storedReq := newCommitFixtureRequests()
			createReq.Backend, storedReq.Backend = tc.backend, tc.backend
			runTemplateCommitJob(context.Background(), "job-"+tc.name, "sb-1", "node-a", "10.0.0.1", createReq, storedReq)

			if got := writes.finalStatus(); got != tc.wantJobStatus {
				t.Fatalf("job status = %q, want %q", got, tc.wantJobStatus)
			}
			if tc.wantTplStatus != "" && finalTplStatus != tc.wantTplStatus {
				t.Fatalf("template status = %q, want %q", finalTplStatus, tc.wantTplStatus)
			}
			if strings.Join(replicatedDsts, ",") != strings.Join(tc.wantReplicateDst, ",") {
				t.Fatalf("replicatedDsts = %v, want %v", replicatedDsts, tc.wantReplicateDst)
			}
			if len(tc.wantCleanedEps) > 0 && strings.Join(cleanedEps, ",") != strings.Join(tc.wantCleanedEps, ",") {
				t.Fatalf("cleanedEps = %v, want %v", cleanedEps, tc.wantCleanedEps)
			}
			for nid, wantStatus := range tc.wantReplicaState {
				if upserted[nid].Status != wantStatus {
					t.Fatalf("replica %s status = %q, want %q", nid, upserted[nid].Status, wantStatus)
				}
			}
		})
	}
}

func TestCommitNodeCompatibility(t *testing.T) {
	origin := &nodemeta.HostFacts{
		CPUVendor:         "GenuineIntel",
		CPUModel:          "Intel Xeon",
		CPUIDHash:         "sha256:cpu1",
		HostKernelRelease: "6.6.69",
		KVMAPIVersion:     12,
	}

	same := makeCommitTestNode("n1", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	if err := commitNodeCompatibilityError(origin, "", same); err != nil {
		t.Fatalf("expected compatible node, got %v", err)
	}
	if err := commitNodeCompatibilityError(origin, "", makeCommitTestNode("n2", "10.0.0.3", "sha256:cpu2", "6.6.69", "")); err == nil {
		t.Fatal("expected cpuid mismatch error")
	}
	if err := commitNodeCompatibilityError(origin, "", makeCommitTestNode("n3", "10.0.0.4", "sha256:cpu1", "6.6.69", "E")); err == nil {
		t.Fatal("expected kvm_module_taint error")
	}

	sameMT := makeCommitTestNode("n4", "10.0.0.5", "sha256:cpu1", "6.6.70", "")
	sameMT.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
	if err := commitNodeCompatibilityError(origin, "sa5", sameMT); err != nil {
		t.Fatalf("expected compatible node with same machine_type, got %v", err)
	}

	diffMT := makeCommitTestNode("n5", "10.0.0.6", "sha256:cpu1", "6.6.69", "")
	diffMT.NodeLabels = map[string]string{constants.LabelMachineType: "sa6"}
	if err := commitNodeCompatibilityError(origin, "sa5", diffMT); err == nil {
		t.Fatal("expected machine_type mismatch error")
	}

	missingFacts := &node.Node{InsID: "n6", IP: "10.0.0.7"}
	if err := commitNodeCompatibilityError(origin, "", missingFacts); err == nil || !strings.Contains(err.Error(), RestoreCompatReasonTargetNodeUnknown) {
		t.Fatalf("expected fail-closed unknown target host facts error, got %v", err)
	}
	if err := commitNodeCompatibilityError(origin, "", nil); err == nil {
		t.Fatal("expected error for nil target node when origin facts present")
	}
	if err := commitNodeCompatibilityError(nil, "", missingFacts); err != nil {
		t.Fatalf("expected nil origin facts to stay compatible, got %v", err)
	}
}

func TestCommitRollbackCleanupRequiredPerNode(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeC := makeCommitTestNode("node-c", "10.0.0.3", "sha256:cpu1", "6.6.69", "")

	var (
		mu      sync.Mutex
		cleared []string
		marked  []string
	)
	writes := stubCommitJob(t, commitJobStubs{
		cleanup: func(_ context.Context, ep string, _ *cubeboxv1.CleanupTemplateRequest) (*cubeboxv1.CleanupTemplateResponse, error) {
			if ep == "10.0.0.3" {
				return nil, errors.New("connection refused")
			}
			return successCleanup(), nil
		},
	})
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(isReady, func() bool { return true })
	patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList { return node.NodeList{nodeA, nodeB, nodeC} })
	patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(context.Context, *sandboxtypes.CreateCubeSandboxReq, string, string, []*node.Node) map[string]error { return nil })
	patches.ApplyFunc(cubelet.ReplicateSnapshotPackage, func(_ context.Context, _ string, dsts []string, _ *cubeboxv1.ExportSnapshotPackageRequest) map[string]cubelet.SnapshotReplicationResult {
		out := make(map[string]cubelet.SnapshotReplicationResult, len(dsts))
		for _, dst := range dsts {
			out[dst] = cubelet.SnapshotReplicationResult{
				Response: &cubeboxv1.ImportSnapshotPackageResponse{Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success}},
			}
		}
		return out
	})
	patches.ApplyFunc(UpdateDefinitionStatus, func(context.Context, string, string, string) error {
		return errors.New("db write failed")
	})
	patches.ApplyFunc(cleanupTemplateMetadata, func(context.Context, string) error { return nil })

	origClear, origMark := clearReplicaCleanupRequired, markReplicaCleanupRequired
	clearReplicaCleanupRequired = func(_ context.Context, _ string, loc templateCleanupLocator) error {
		mu.Lock()
		cleared = append(cleared, loc.NodeID)
		mu.Unlock()
		return nil
	}
	markReplicaCleanupRequired = func(_ context.Context, _ string, loc templateCleanupLocator) (bool, error) {
		mu.Lock()
		marked = append(marked, loc.NodeID)
		mu.Unlock()
		return true, nil
	}
	t.Cleanup(func() {
		clearReplicaCleanupRequired, markReplicaCleanupRequired = origClear, origMark
	})

	createReq, storedReq := newCommitFixtureRequests()
	createReq.Backend, storedReq.Backend = constants.SnapshotBackendXFS, constants.SnapshotBackendXFS
	runTemplateCommitJob(context.Background(), "job-rollback-per-node", "sb-1", "node-a", "10.0.0.1", createReq, storedReq)

	if got := writes.finalStatus(); got != JobStatusFailed {
		t.Fatalf("job status = %q, want %q", got, JobStatusFailed)
	}
	if strings.Join(cleared, ",") != "node-b" {
		t.Fatalf("cleared cleanup_required = %v, want [node-b]", cleared)
	}
	if strings.Join(marked, ",") != "node-c" {
		t.Fatalf("marked cleanup_required = %v, want [node-c]", marked)
	}
}

func TestCommitInvalidatesCachesBeforePopulatingLocalityAndReplicas(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	var order []string

	writes := stubCommitJob(t, commitJobStubs{})
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList { return node.NodeList{nodeA} })
	patches.ApplyFunc(invalidateTemplateCaches, func(string) { order = append(order, "invalidate") })
	patches.ApplyFunc(setTemplateLocalityCache, func(string, []ReplicaStatus) { order = append(order, "locality") })
	patches.ApplyFunc(localcache.RegisterTemplateReplica, func(string, string, int64) { order = append(order, "register") })

	createReq, storedReq := newCommitFixtureRequests()
	createReq.Backend, storedReq.Backend = constants.SnapshotBackendXFS, constants.SnapshotBackendXFS
	runTemplateCommitJob(context.Background(), "job-cache-order", "sb-1", "node-a", "10.0.0.1", createReq, storedReq)

	if got := writes.finalStatus(); got != JobStatusReady {
		t.Fatalf("job status = %q, want %q", got, JobStatusReady)
	}
	if strings.Join(order, ",") != "invalidate,locality,register" {
		t.Fatalf("cache update order = %v, want [invalidate locality register]", order)
	}
}

func TestPrepareTemplateCommitRequestDistributionScope(t *testing.T) {
	origLoad := loadSandboxCreateRequestFn
	loadSandboxCreateRequestFn = func(context.Context, string) (*sandboxtypes.CreateCubeSandboxReq, error) {
		return &sandboxtypes.CreateCubeSandboxReq{
			Request:           &sandboxtypes.Request{RequestID: "orig"},
			DistributionScope: []string{"node-a"},
			Annotations:       map[string]string{},
		}, nil
	}
	t.Cleanup(func() { loadSandboxCreateRequestFn = origLoad })

	reqNoOverride, err := prepareTemplateCommitRequest(context.Background(), "req-1", "sb-1", "tpl-1", nil)
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest(nil override) failed: %v", err)
	}
	if len(reqNoOverride.DistributionScope) != 0 {
		t.Fatalf("expected inherited DistributionScope cleared, got %v", reqNoOverride.DistributionScope)
	}

	reqWithOverride, err := prepareTemplateCommitRequest(context.Background(), "req-2", "sb-1", "tpl-2", &sandboxtypes.CreateCubeSandboxReq{
		DistributionScope: []string{"node-b", "node-c"},
	})
	if err != nil {
		t.Fatalf("prepareTemplateCommitRequest(explicit override) failed: %v", err)
	}
	if strings.Join(reqWithOverride.DistributionScope, ",") != "node-b,node-c" {
		t.Fatalf("expected explicit DistributionScope preserved, got %v", reqWithOverride.DistributionScope)
	}
}

func TestResolveSharedCommittedTemplateScope(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeIncompat := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	def := &models.TemplateDefinition{
		TemplateID:          "tpl-shared-commit",
		InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
		StorageBackend:      constants.SnapshotBackendCubestor,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-a",
		OriginHostFactsJSON: factsJSON,
	}

	t.Run("homogeneous_cluster_does_not_scope", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) { return def, nil })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB}
		})
		scope, scoped, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, nil)
		if err != nil || scoped || len(scope) != 0 {
			t.Fatalf("got scope=%v scoped=%v err=%v, want unscoped", scope, scoped, err)
		}
	})

	t.Run("heterogeneous_cluster_excludes_incompatible_nodes", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) { return def, nil })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeIncompat}
		})
		scope, scoped, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, nil)
		if err != nil || !scoped || strings.Join(scope, ",") != "node-a,node-b" {
			t.Fatalf("got scope=%v scoped=%v err=%v, want [node-a node-b] scoped=true", scope, scoped, err)
		}
	})

	t.Run("explicit_incompatible_node_returns_error", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) { return def, nil })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeIncompat}
		})
		_, _, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, []string{"node-x"})
		if err == nil {
			t.Fatal("expected error when caller pins shared committed template to incompatible node")
		}
	})
}
