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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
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
	updateStatusErr  error
	wantJobStatus    string
	wantTplStatus    string
	wantBaseTargets  []string
	wantCleanedEps   []string
	wantReplicaNodes []string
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
	nodeIncompat := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")

	cases := []commitDistributeCase{
		{
			name:             "xfs_stays_origin_node_only_and_ready",
			backend:          constants.SnapshotBackendXFS,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "default_empty_backend_normalizes_to_xfs_and_stays_local",
			backend:          "",
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "cubecow_alias_normalizes_to_xfs_and_stays_local",
			backend:          "cubecow",
			nodes:            node.NodeList{nodeA, nodeB},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "xfs_update_status_failure_cleans_up_origin_node_only",
			backend:          constants.SnapshotBackendXFS,
			nodes:            node.NodeList{nodeA, nodeB},
			updateStatusErr:  errors.New("db unavailable"),
			wantJobStatus:    JobStatusFailed,
			wantCleanedEps:   []string{"10.0.0.1"},
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "cubestor_ready_across_compatible_nodes",
			backend:          constants.SnapshotBackendCubestor,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantBaseTargets:  []string{"node-b", "node-c"},
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "cubestor_base_artifact_failure_partially_ready",
			backend:          constants.SnapshotBackendCubestor,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			baseFailed:       map[string]error{"node-c": errors.New("base artifact pull failed")},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusPartiallyReady,
			wantBaseTargets:  []string{"node-b", "node-c"},
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "cubestor_incompatible_peer_excluded_stays_ready",
			backend:          constants.SnapshotBackendCubestor,
			nodes:            node.NodeList{nodeA, nodeB, nodeIncompat},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantBaseTargets:  []string{"node-b"},
			wantReplicaNodes: []string{"node-a"},
		},
		{
			name:             "jfs_ready_across_compatible_nodes",
			backend:          constants.SnapshotBackendJFS,
			nodes:            node.NodeList{nodeA, nodeB, nodeC},
			wantJobStatus:    JobStatusReady,
			wantTplStatus:    StatusReady,
			wantBaseTargets:  []string{"node-b", "node-c"},
			wantReplicaNodes: []string{"node-a"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				baseTargets    []string
				cleanedEps     []string
				upsertedNodes  []string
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
			originFacts := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")
			patches.ApplyFunc(originHostFactsJSON, func(context.Context, string) string { return originFacts })
			patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(_ context.Context, _ *sandboxtypes.CreateCubeSandboxReq, _ string, _ string, targets []*node.Node) map[string]error {
				mu.Lock()
				baseTargets = distributionScopeFromTargets(targets)
				mu.Unlock()
				return tc.baseFailed
			})
			patches.ApplyFunc(UpsertReplica, func(_ context.Context, _ string, _ string, rep ReplicaStatus) error {
				mu.Lock()
				upserted[rep.NodeID] = rep
				upsertedNodes = append(upsertedNodes, rep.NodeID)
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
			if strings.Join(baseTargets, ",") != strings.Join(tc.wantBaseTargets, ",") {
				t.Fatalf("baseTargets = %v, want %v", baseTargets, tc.wantBaseTargets)
			}
			if len(tc.wantCleanedEps) > 0 && strings.Join(cleanedEps, ",") != strings.Join(tc.wantCleanedEps, ",") {
				t.Fatalf("cleanedEps = %v, want %v", cleanedEps, tc.wantCleanedEps)
			}
			if strings.Join(upsertedNodes, ",") != strings.Join(tc.wantReplicaNodes, ",") {
				t.Fatalf("upsertedNodes = %v, want %v", upsertedNodes, tc.wantReplicaNodes)
			}
			for _, nid := range tc.wantReplicaNodes {
				if upserted[nid].Status != ReplicaStatusReady {
					t.Fatalf("replica %s status = %q, want %q", nid, upserted[nid].Status, ReplicaStatusReady)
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
		invalidateTemplateCaches(def.TemplateID)
		t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })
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
		invalidateTemplateCaches(def.TemplateID)
		t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })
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
		invalidateTemplateCaches(def.TemplateID)
		t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })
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

	t.Run("caches_metadata_and_propagates_db_errors", func(t *testing.T) {
		invalidateTemplateCaches(def.TemplateID)
		t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })

		var dbCalls int
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(GetDefinition, func(_ context.Context, id string) (*models.TemplateDefinition, error) {
			dbCalls++
			switch id {
			case "tpl-dberr":
				return nil, errors.New("db down")
			case "tpl-missing":
				return nil, ErrTemplateNotFound
			case "tpl-image":
				return &models.TemplateDefinition{TemplateID: id, InstanceType: def.InstanceType}, nil
			default:
				return def, nil
			}
		})
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeA, nodeB, nodeIncompat}
		})

		// Committed template hits DB once, then serves from cache until invalidated.
		for i := 0; i < 2; i++ {
			if _, scoped, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, nil); err != nil || !scoped {
				t.Fatalf("call %d: scoped=%v err=%v", i, scoped, err)
			}
		}
		if dbCalls != 1 {
			t.Fatalf("dbCalls = %d, want 1", dbCalls)
		}
		invalidateTemplateCaches(def.TemplateID)
		if _, _, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, nil); err != nil {
			t.Fatalf("after invalidate err=%v", err)
		}
		if dbCalls != 2 {
			t.Fatalf("dbCalls after invalidate = %d, want 2", dbCalls)
		}

		// Non-committed image template is also cached to avoid hot-path DB hits.
		invalidateTemplateCaches("tpl-image")
		t.Cleanup(func() { invalidateTemplateCaches("tpl-image") })
		for i := 0; i < 2; i++ {
			if _, scoped, err := ResolveSharedCommittedTemplateScope(context.Background(), "tpl-image", def.InstanceType, nil); err != nil || scoped {
				t.Fatalf("image call %d: scoped=%v err=%v", i, scoped, err)
			}
		}
		if dbCalls != 3 {
			t.Fatalf("dbCalls after cached image template = %d, want 3", dbCalls)
		}

		// Not found returns unscoped nil error; real DB error fails closed.
		if _, scoped, err := ResolveSharedCommittedTemplateScope(context.Background(), "tpl-missing", def.InstanceType, nil); err != nil || scoped {
			t.Fatalf("missing: scoped=%v err=%v, want unscoped nil", scoped, err)
		}
		if _, _, err := ResolveSharedCommittedTemplateScope(context.Background(), "tpl-dberr", def.InstanceType, nil); err == nil {
			t.Fatal("expected DB error to propagate instead of failing open")
		}
	})
}

func TestEnsureCommitBaseArtifactOnNodesSkipsSharedImageVolume(t *testing.T) {
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	called := false
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(isReady, func() bool { return true })
	patches.ApplyFunc(getRootfsArtifactByID, func(context.Context, string) (*models.RootfsArtifact, error) {
		called = true
		return nil, errors.New("should not query artifact for shared image volume")
	})

	storedReq := &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Backend:      constants.SnapshotBackendCubestor,
		Annotations:  map[string]string{constants.CubeAnnotationRootfsArtifactID: "art-1"},
		Containers: []*sandboxtypes.Container{
			{
				Name: "app",
				Image: &sandboxtypes.ImageSpec{
					Image:       "rfs-art-1",
					Annotations: map[string]string{constants.CubeAnnotationRootfsImageVolume: "img-art-1"},
				},
			},
		},
	}
	if failed := ensureCommitBaseArtifactOnNodes(context.Background(), storedReq, "tpl-1", "job-1", []*node.Node{nodeB}); len(failed) != 0 {
		t.Fatalf("expected nil failures for shared image volume, got %v", failed)
	}
	if called {
		t.Fatal("expected getRootfsArtifactByID not to be called when shared image volume is set")
	}
}

// TestCommitSharedRemoteFreezesOriginMetadataAndExcludesIncompatiblePeers pins
// the committed-template contract on shared-remote backends: the origin
// replica row freezes the host facts and operator machine type exactly like
// image-based builds do (createReplicaOnNode), and host-incompatible peers are
// excluded from the expected set instead of failing the template status.
func TestCommitSharedRemoteFreezesOriginMetadataAndExcludesIncompatiblePeers(t *testing.T) {
	origTimeout, origStep, origPoll := cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval
	cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = time.Second, 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		cubestorCommitPublishTimeout, cubestorCommitPublishWaitStep, cubestorCommitPublishPollInterval = origTimeout, origStep, origPoll
	})

	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeA.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.6.69", "")
	nodeB.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
	nodeIncompat := makeCommitTestNode("node-x", "10.0.0.9", "sha256:cpu-other", "6.6.69", "")

	var (
		mu          sync.Mutex
		upserted    ReplicaStatus
		baseTargets []string
	)
	writes := stubCommitJob(t, commitJobStubs{
		status: func(_ context.Context, _ string, _ *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
			return &snapshotv1.StatusResponse{State: constants.RemoteStatusReady, RemoteReady: true}, nil
		},
	})
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{nodeA, nodeB, nodeIncompat}
	})
	originFacts := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")
	patches.ApplyFunc(originHostFactsJSON, func(context.Context, string) string { return originFacts })
	patches.ApplyFunc(ensureCommitBaseArtifactOnNodes, func(_ context.Context, _ *sandboxtypes.CreateCubeSandboxReq, _ string, _ string, targets []*node.Node) map[string]error {
		mu.Lock()
		baseTargets = distributionScopeFromTargets(targets)
		mu.Unlock()
		return nil
	})
	patches.ApplyFunc(UpsertReplica, func(_ context.Context, _ string, _ string, rep ReplicaStatus) error {
		mu.Lock()
		upserted = rep
		mu.Unlock()
		return nil
	})
	patches.ApplyFunc(UpdateDefinitionStatus, func(_ context.Context, _ string, status string, lastErr string) error {
		if status != StatusReady || lastErr != "" {
			t.Errorf("template status = %q lastErr = %q, want ready/empty (incompatible peer must not fail the template)", status, lastErr)
		}
		return nil
	})

	createReq, storedReq := newCommitFixtureRequests()
	createReq.Backend, storedReq.Backend = constants.SnapshotBackendCubestor, constants.SnapshotBackendCubestor
	runTemplateCommitJob(context.Background(), "job-commit-freeze", "sb-1", "node-a", "10.0.0.1", createReq, storedReq)

	if got := writes.finalStatus(); got != JobStatusReady {
		t.Fatalf("job status = %q, want %q (err=%q)", got, JobStatusReady, writes.finalErrorMessage())
	}
	if upserted.NodeID != "node-a" {
		t.Fatalf("upserted replica node = %q, want node-a", upserted.NodeID)
	}
	if upserted.OriginHostFactsJSON != originFacts {
		t.Fatalf("origin replica OriginHostFactsJSON not frozen: got %q", upserted.OriginHostFactsJSON)
	}
	if upserted.OriginMachineType != "sa5" {
		t.Fatalf("origin replica OriginMachineType = %q, want sa5", upserted.OriginMachineType)
	}
	if upserted.TemplateVariantID != "" {
		t.Fatalf("origin replica TemplateVariantID = %q, want empty (committed physical package lives under the logical template ID)", upserted.TemplateVariantID)
	}
	if strings.Join(baseTargets, ",") != "node-b" {
		t.Fatalf("base artifact targets = %v, want [node-b] (incompatible peer excluded)", baseTargets)
	}
	lastWrite := writes.writes[len(writes.writes)-1]
	exp, _ := lastWrite["expected_node_count"].(int32)
	rdy, _ := lastWrite["ready_node_count"].(int32)
	failed, _ := lastWrite["failed_node_count"].(int32)
	if exp != 2 || rdy != 2 || failed != 0 {
		t.Fatalf("counts = (expected=%d, ready=%d, failed=%d), want (2, 2, 0)", exp, rdy, failed)
	}
}

func TestResolveOriginMachineTypeForCommitFrozenFallback(t *testing.T) {
	nodeA := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")
	nodeA.NodeLabels = map[string]string{constants.LabelMachineType: "sa5-live"}
	nodeA2 := makeCommitTestNode("node-a", "10.0.0.1", "sha256:cpu1", "6.6.69", "")

	// Live node label wins over the frozen value.
	if got := resolveOriginMachineTypeForCommit("node-a", "10.0.0.1", []*node.Node{nodeA}, "sa5-frozen"); got != "sa5-live" {
		t.Fatalf("live label = %q, want sa5-live", got)
	}

	// A live node without a label falls back to persisted node metadata.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(nodemeta.NodeMachineType, func(nodeID, _ string) string {
		if nodeID == "node-a" {
			return "sa5-persisted"
		}
		return ""
	})
	if got := resolveOriginMachineTypeForCommit("node-a", "10.0.0.1", []*node.Node{nodeA2}, "sa5-frozen"); got != "sa5-persisted" {
		t.Fatalf("persisted metadata = %q, want sa5-persisted", got)
	}

	// After the origin node is gone (not in the healthy set, metadata dropped)
	// the frozen value keeps compatibility decisions stable.
	patches.ApplyFunc(nodemeta.NodeMachineType, func(string, string) string { return "" })
	if got := resolveOriginMachineTypeForCommit("node-a", "10.0.0.1", []*node.Node{nodeA2}, "sa5-frozen"); got != "sa5-frozen" {
		t.Fatalf("frozen fallback = %q, want sa5-frozen", got)
	}
}

// TestResolveSharedCommittedTemplateScopeFrozenMachineTypeBridgesKernelRename
// covers the post-re-anchor admission path: once the origin node is removed,
// the frozen machine type (not the live lookup) decides whether a peer with a
// renamed kernel but the same machine type may restore the committed
// template. Legacy rows without frozen metadata keep failing closed.
func TestResolveSharedCommittedTemplateScopeFrozenMachineTypeBridgesKernelRename(t *testing.T) {
	nodeB := makeCommitTestNode("node-b", "10.0.0.2", "sha256:cpu1", "6.10.5", "")
	nodeB.NodeLabels = map[string]string{constants.LabelMachineType: "sa5"}
	factsJSON := commitTestOriginFactsJSON(t, "sha256:cpu1", "6.6.69")

	newDef := func(id string) *models.TemplateDefinition {
		return &models.TemplateDefinition{
			TemplateID:          id,
			InstanceType:        cubeboxv1.InstanceType_cubebox.String(),
			StorageBackend:      constants.SnapshotBackendCubestor,
			OriginSandboxID:     "sb-1",
			OriginNodeID:        "node-a",
			OriginHostFactsJSON: factsJSON,
		}
	}

	origLookup := committedOriginMachineTypeLookup
	t.Cleanup(func() { committedOriginMachineTypeLookup = origLookup })

	t.Run("frozen_machine_type_bridges_kernel_rename", func(t *testing.T) {
		def := newDef("tpl-commit-frozen-mt")
		committedOriginMachineTypeLookup = func(context.Context, string) string { return "sa5" }
		invalidateTemplateCaches(def.TemplateID)
		t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) { return def, nil })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeB}
		})
		scope, scoped, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, nil)
		if err != nil || scoped || len(scope) != 0 {
			t.Fatalf("got scope=%v scoped=%v err=%v, want unscoped (node-b is compatible via frozen machine type)", scope, scoped, err)
		}
	})

	t.Run("legacy_row_without_frozen_machine_type_fails_closed", func(t *testing.T) {
		def := newDef("tpl-commit-legacy-mt")
		committedOriginMachineTypeLookup = func(context.Context, string) string { return "" }
		invalidateTemplateCaches(def.TemplateID)
		t.Cleanup(func() { invalidateTemplateCaches(def.TemplateID) })
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(GetDefinition, func(context.Context, string) (*models.TemplateDefinition, error) { return def, nil })
		patches.ApplyFunc(localcache.GetHealthyNodesByInstanceType, func(int, string) node.NodeList {
			return node.NodeList{nodeB}
		})
		_, _, err := ResolveSharedCommittedTemplateScope(context.Background(), def.TemplateID, def.InstanceType, nil)
		if err == nil || !strings.Contains(err.Error(), "no healthy host-compatible nodes") {
			t.Fatalf("err = %v, want no-host-compatible-nodes failure for legacy row with renamed kernel", err)
		}
	})
}
