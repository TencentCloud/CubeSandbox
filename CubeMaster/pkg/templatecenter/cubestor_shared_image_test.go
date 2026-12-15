// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestGenerateTemplateCreateRequestStampsCubestorImageVolumeOnly(t *testing.T) {
	artifact := &models.RootfsArtifact{
		ArtifactID:              "rfs-cubestor-1",
		Status:                  ArtifactStatusReady,
		Ext4SizeBytes:           4096,
		Ext4SHA256:              "abc",
		DownloadToken:           "tok",
		TemplateSpecFingerprint: "fp-1",
	}
	for _, tc := range []struct {
		backend string
		wantVol string
	}{
		{backend: constants.SnapshotBackendCubestor, wantVol: "img-rfs-cubestor-1"},
		{backend: constants.SnapshotBackendJFS, wantVol: ""},
		{backend: constants.SnapshotBackendXFS, wantVol: ""},
	} {
		req := &types.CreateTemplateFromImageReq{
			Request:           &types.Request{RequestID: "req-1"},
			TemplateID:        "tpl-vol-" + tc.backend,
			InstanceType:      "cubebox",
			WritableLayerSize: "2Gi",
			Backend:           tc.backend,
		}
		got, err := generateTemplateCreateRequest(context.Background(), req, artifact, DockerImageConfig{}, "http://127.0.0.1:8080")
		if err != nil {
			t.Fatalf("backend=%s generateTemplateCreateRequest err=%v", tc.backend, err)
		}
		if v := got.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsImageVolume]; v != tc.wantVol {
			t.Fatalf("backend=%s image annotation = %q, want %q", tc.backend, v, tc.wantVol)
		}
	}
}

func TestDistributeRootfsArtifactSkipsCreateImageForCubestor(t *testing.T) {
	a := &node.Node{InsID: "node-a", IP: "10.0.0.1"}
	b := &node.Node{InsID: "node-b", IP: "10.0.0.2"}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(resolveTemplateNodes, func(string, []string) ([]*node.Node, error) {
		return []*node.Node{a, b}, nil
	})
	patches.ApplyFunc(cubelet.CreateImage, func(context.Context, string, *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		t.Fatal("CreateImage must not be called for cubestor backend")
		return nil, nil
	})
	patches.ApplyFunc(artifactDirectDownloadURL, func(context.Context, *models.RootfsArtifact) string {
		return "https://s3.example/rfs-cs.ext4?sig=1"
	})

	ext4Path := filepath.Join(t.TempDir(), "rfs-cs.ext4")
	if err := os.WriteFile(ext4Path, make([]byte, 8192), 0o600); err != nil {
		t.Fatalf("write temp ext4: %v", err)
	}
	artifact := &models.RootfsArtifact{
		ArtifactID:    "rfs-cs",
		Status:        ArtifactStatusReady,
		Ext4Path:      ext4Path,
		Ext4SizeBytes: 8192,
		Ext4SHA256:    "deadbeef",
		DownloadToken: "tok",
		MasterNodeIP:  "http://10.0.0.10:8080",
	}
	req := &types.CreateTemplateFromImageReq{
		Request:           &types.Request{RequestID: "req-2"},
		TemplateID:        "tpl-cs",
		InstanceType:      "cubebox",
		WritableLayerSize: "2Gi",
		Backend:           constants.SnapshotBackendCubestor,
	}
	generatedReq, err := generateTemplateCreateRequest(context.Background(), req, artifact, DockerImageConfig{}, "http://master")
	if err != nil {
		t.Fatalf("generateTemplateCreateRequest err=%v", err)
	}
	generatedReq.Backend = constants.SnapshotBackendCubestor

	targets, expected, ready, failed, err := distributeRootfsArtifact(context.Background(), req, generatedReq, artifact, "tpl-cs", "job-cs")
	if err != nil {
		t.Fatalf("distributeRootfsArtifact err=%v", err)
	}
	if len(targets) != 2 || expected != 2 || ready != 2 || failed != 0 {
		t.Fatalf("got targets=%d expected=%d ready=%d failed=%d, want 2/2/2/0", len(targets), expected, ready, failed)
	}
	if got := generatedReq.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactDirectURL]; got != "https://s3.example/rfs-cs.ext4?sig=1" {
		t.Fatalf("ephemeral direct url = %q, want presigned url", got)
	}

	// Persisting the stored template request must strip the expiring direct URL
	// while keeping the stable Cubestor shared image volume annotation.
	stored, err := normalizeStoredTemplateRequest(generatedReq, true)
	if err != nil {
		t.Fatalf("normalizeStoredTemplateRequest err=%v", err)
	}
	if _, ok := stored.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactDirectURL]; ok {
		t.Fatal("normalizeStoredTemplateRequest must strip ephemeral direct download URL")
	}
	if got := stored.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsImageVolume]; got != "img-rfs-cs" {
		t.Fatalf("stored image volume annotation = %q, want img-rfs-cs", got)
	}
}

func TestCreateTemplateReplicasOnNodesSerializesFirstCubestorVariant(t *testing.T) {
	n1 := testNode("node-1", "10.0.0.1")
	n1.HostFacts = &node.HostFacts{CPUIDHash: "cpu-a", HostKernelRelease: "6.6.1"}
	n2 := testNode("node-2", "10.0.0.2")
	n2.HostFacts = &node.HostFacts{CPUIDHash: "cpu-b", HostKernelRelease: "6.6.1"}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var mu sync.Mutex
	firstDone := false
	secondSawFirstDone := false
	order := make([]string, 0, 2)

	patches.ApplyFunc(UpsertReplica, func(context.Context, string, string, ReplicaStatus) error {
		return nil
	})
	patches.ApplyFunc(createReplicaOnNode, func(_ context.Context, target *node.Node, _ string, _ *types.CreateCubeSandboxReq, _ replicaRunOptions) (ReplicaStatus, string) {
		mu.Lock()
		order = append(order, target.ID())
		if len(order) == 1 {
			firstDone = true
		} else {
			secondSawFirstDone = firstDone
		}
		mu.Unlock()
		return ReplicaStatus{NodeID: target.ID(), NodeIP: target.HostIP(), Status: ReplicaStatusReady}, ""
	})

	req := &types.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Backend:      constants.SnapshotBackendCubestor,
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:      "tpl-multi",
			constants.CubeAnnotationsAppSnapshotCreate:         "true",
			constants.CubeAnnotationAppSnapshotTemplateVersion: DefaultTemplateVersion,
		},
		Containers: []*types.Container{
			{
				Image: &types.ImageSpec{
					StorageMedia: imagev1.ImageStorageMediaType_ext4.String(),
					Annotations: map[string]string{
						constants.CubeAnnotationRootfsImageVolume: "img-rfs-multi",
					},
				},
			},
		},
	}
	replicas, err := createTemplateReplicasOnNodes(context.Background(), "tpl-multi", req, []*node.Node{n1, n2}, replicaRunOptions{
		ArtifactID: "rfs-multi",
		JobID:      "job-multi",
	})
	if err != nil {
		t.Fatalf("createTemplateReplicasOnNodes err=%v", err)
	}
	if len(replicas) != 2 {
		t.Fatalf("replicas=%d, want 2", len(replicas))
	}
	if !secondSawFirstDone {
		t.Fatalf("expected first cubestor variant to finish before second started (order=%v)", order)
	}
}

func TestBackfillSkipsCubestorSharedImageAndKeepsLegacyPmem(t *testing.T) {
	t.Run("shared image cubestor skips backfill", func(t *testing.T) {
		f := newBackfillPrepareFixture(t, constants.SnapshotBackendCubestor)
		f.nodes = []*node.Node{testNode("node-a", "10.0.0.1"), testNode("node-b", "10.0.0.2")}
		f.stub(t)
		origLatestJob := backfillLatestJob
		t.Cleanup(func() { backfillLatestJob = origLatestJob })
		backfillLatestJob = func(context.Context, string) (*models.TemplateImageJob, error) {
			t.Fatal("backfillLatestJob must not be called for cubestor shared image templates")
			return nil, nil
		}

		sharedReq, _ := json.Marshal(&types.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Backend:      constants.SnapshotBackendCubestor,
			Containers: []*types.Container{
				{
					Image: &types.ImageSpec{
						StorageMedia: imagev1.ImageStorageMediaType_ext4.String(),
						Annotations: map[string]string{
							constants.CubeAnnotationRootfsImageVolume: "img-rfs-1",
						},
					},
				},
			},
		})
		def := backfillDefinition{
			TemplateID:       "tpl-cs-shared",
			InstanceType:     "cubebox",
			RootfsArtifactID: f.artifact.ArtifactID,
			RequestJSON:      string(sharedReq),
		}
		if err := backfillTemplateReplicas(context.Background(), def); err != nil {
			t.Fatalf("backfillTemplateReplicas err=%v", err)
		}
		if len(f.distCalls) != 0 || len(f.events) != 0 {
			t.Fatalf("expected zero backfill calls for cubestor shared image template, got dist=%d events=%v", len(f.distCalls), f.events)
		}
	})

	t.Run("legacy pmem cubestor still runs backfill", func(t *testing.T) {
		f := newBackfillPrepareFixture(t, constants.SnapshotBackendCubestor)
		f.nodes = []*node.Node{testNode("node-a", "10.0.0.1")}
		f.stub(t)

		legacyReq, _ := json.Marshal(&types.CreateCubeSandboxReq{
			InstanceType: "cubebox",
			Backend:      constants.SnapshotBackendCubestor,
		})
		def := backfillDefinition{
			TemplateID:       "tpl-cs-legacy",
			InstanceType:     "cubebox",
			RootfsArtifactID: f.artifact.ArtifactID,
			RequestJSON:      string(legacyReq),
		}
		if err := backfillTemplateReplicas(context.Background(), def); err != nil {
			t.Fatalf("backfillTemplateReplicas err=%v", err)
		}
		if len(f.distCalls) != 1 {
			t.Fatalf("legacy cubestor template should still backfill, got distCalls=%d", len(f.distCalls))
		}
	})
}

func newTestCleanupDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.RootfsArtifact{},
		&models.ArtifactNodePlacement{},
		&models.TemplateDefinition{},
		&models.TemplateImageJob{},
		&models.TemplateReplica{},
		&models.SnapshotRecord{},
		// countArtifactReferences also counts pause bindings that pin the
		// artifact until their sandbox resumes or is deleted, and the blob
		// registry releases an EROFS artifact's blob links in the same
		// cleanup transaction.
		&models.PauseSnapshotRecord{},
		&models.RootfsArtifactBlob{},
		&models.RootfsBlob{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	origDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = origDB })
	return db
}

func seedCubestorCleanupArtifact(t *testing.T, db *gorm.DB, artifactID, volName string) {
	t.Helper()
	genReq, _ := json.Marshal(&types.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Backend:      constants.SnapshotBackendCubestor,
		Containers: []*types.Container{{
			Image: &types.ImageSpec{
				StorageMedia: imagev1.ImageStorageMediaType_ext4.String(),
				Annotations:  map[string]string{constants.CubeAnnotationRootfsImageVolume: volName},
			},
		}},
	})
	if err := db.Create(&models.RootfsArtifact{
		ArtifactID:           artifactID,
		Status:               ArtifactStatusCleanupPending,
		GeneratedRequestJSON: string(genReq),
	}).Error; err != nil {
		t.Fatalf("seed artifact %s: %v", artifactID, err)
	}
	if err := upsertCubestorSharedImagePlacement(context.Background(), artifactID, "cubebox"); err != nil {
		t.Fatalf("seed sentinel placement %s: %v", artifactID, err)
	}
}

func stubCubestorCleanupNodes(t *testing.T, fn func(string) []*node.Node) {
	t.Helper()
	orig := cubestorCleanupNodes
	t.Cleanup(func() { cubestorCleanupNodes = orig })
	cubestorCleanupNodes = fn
}

// Verifies two-pass cleanup: Pass 1 deactivates all healthy nodes, Pass 2
// deletes on every healthy node (removing shared baseline and per-node local
// overlays), removes the sentinel placement row, and notifies TC delete.
func TestCleanupArtifactFullyTwoPassCubestorAndCrossBackendReuse(t *testing.T) {
	db := newTestCleanupDB(t)

	// Simulate an artifact originally built for XFS (no image volume on container),
	// then reused by a Cubestor template via markArtifactCubestorSharedImage.
	xfsReq, _ := json.Marshal(&types.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Backend:      constants.SnapshotBackendXFS,
	})
	art := &models.RootfsArtifact{
		ArtifactID:           "rfs-gc",
		Status:               ArtifactStatusCleanupPending,
		GeneratedRequestJSON: string(xfsReq),
	}
	if err := db.Create(art).Error; err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	if err := markArtifactCubestorSharedImage(context.Background(), art, "cubebox"); err != nil {
		t.Fatalf("markArtifactCubestorSharedImage err=%v", err)
	}
	var sentinel models.ArtifactNodePlacement
	if err := db.Where("artifact_id = ? AND node_id = ?", "rfs-gc", cubestorSharedPlacementNodeID).First(&sentinel).Error; err != nil {
		t.Fatalf("expected cubestor:shared sentinel placement: %v", err)
	}
	if sentinel.DeferredAt != 0 {
		t.Fatalf("sentinel deferred_at = %d, want 0", sentinel.DeferredAt)
	}

	stubCubestorCleanupNodes(t, func(instType string) []*node.Node {
		if instType != "cubebox" {
			t.Fatalf("cubestorCleanupNodes instanceType = %q, want cubebox", instType)
		}
		return []*node.Node{testNode("node-a", "10.0.0.1"), testNode("node-b", "10.0.0.2")}
	})

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	type op struct {
		nodeID         string
		deactivateOnly bool
	}
	var ops []op
	patches.ApplyFunc(destroyCubestorImageOnNode, func(_ context.Context, _, _ string, target *node.Node, deactivateOnly bool) (bool, bool, error) {
		ops = append(ops, op{nodeID: target.ID(), deactivateOnly: deactivateOnly})
		return false, true, nil
	})
	var notified string
	patches.ApplyFunc(notifyTemplateCenterArtifactDelete, func(_ context.Context, artifactID string) {
		notified = artifactID
	})

	if err := cleanupArtifactFully(context.Background(), "rfs-gc", "", ""); err != nil {
		t.Fatalf("cleanupArtifactFully err=%v", err)
	}
	want := []op{
		{nodeID: "node-a", deactivateOnly: true},
		{nodeID: "node-b", deactivateOnly: true},
		{nodeID: "node-a", deactivateOnly: false},
		{nodeID: "node-b", deactivateOnly: false},
	}
	if len(ops) != len(want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Fatalf("ops[%d] = %+v, want %+v", i, ops[i], want[i])
		}
	}
	if notified != "rfs-gc" {
		t.Fatalf("notifyTemplateCenterArtifactDelete got %q, want rfs-gc", notified)
	}
	var placementCount int64
	if err := db.Model(&models.ArtifactNodePlacement{}).Where("artifact_id = ?", "rfs-gc").Count(&placementCount).Error; err != nil {
		t.Fatalf("count placements: %v", err)
	}
	if placementCount != 0 {
		t.Fatalf("placementCount = %d, want 0 after cleanup", placementCount)
	}
}

// Verifies:
//   - inUse keeps CLEANUP_PENDING + sentinel deferred_at=0 (blocks TC backstop)
//     and never runs Pass 2;
//   - offline / non-Cubestor-only clusters defer the sentinel (deferred_at>0)
//     so S3 reclaim proceeds, and reconcileDeferredArtifactPlacements finishes
//     shared volume cleanup once a Cubestor node returns.
func TestCleanupArtifactFullyDefersWhenInUseOrNoCubestorNodes(t *testing.T) {
	t.Run("node_in_use_keeps_active_sentinel", func(t *testing.T) {
		db := newTestCleanupDB(t)
		seedCubestorCleanupArtifact(t, db, "rfs-live", "img-rfs-live")
		stubCubestorCleanupNodes(t, func(string) []*node.Node {
			return []*node.Node{testNode("node-idle", "10.0.0.1"), testNode("node-busy", "10.0.0.2")}
		})

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(destroyCubestorImageOnNode, func(_ context.Context, _, _ string, target *node.Node, deactivateOnly bool) (bool, bool, error) {
			if !deactivateOnly {
				t.Fatalf("shared delete must not run while node-busy is in use")
			}
			busy := target.ID() == "node-busy"
			return busy, !busy, nil
		})
		patches.ApplyFunc(notifyTemplateCenterArtifactDelete, func(_ context.Context, artifactID string) {
			t.Fatalf("must not finalize/notify TC delete for %s while a node is in use", artifactID)
		})

		if err := cleanupArtifactFully(context.Background(), "rfs-live", "cubebox", ""); err != nil {
			t.Fatalf("cleanupArtifactFully err=%v", err)
		}
		var sentinel models.ArtifactNodePlacement
		if err := db.Where("artifact_id = ? AND node_id = ?", "rfs-live", cubestorSharedPlacementNodeID).First(&sentinel).Error; err != nil {
			t.Fatalf("sentinel placement missing: %v", err)
		}
		if sentinel.DeferredAt != 0 {
			t.Fatalf("in-use sentinel deferred_at = %d, want 0 (must block TC backstop)", sentinel.DeferredAt)
		}
	})

	for _, tc := range []struct {
		name       string
		artifactID string
		nodes      []*node.Node
		executed   bool
	}{
		{name: "no_healthy_nodes", artifactID: "rfs-offline", nodes: nil, executed: false},
		{name: "only_non_cubestor_nodes", artifactID: "rfs-mixed-off", nodes: []*node.Node{testNode("node-xfs", "10.0.0.9")}, executed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestCleanupDB(t)
			seedCubestorCleanupArtifact(t, db, tc.artifactID, "img-"+tc.artifactID)
			stubCubestorCleanupNodes(t, func(string) []*node.Node { return tc.nodes })

			patches := gomonkey.NewPatches()
			defer patches.Reset()
			executed := tc.executed
			var deletedOnReturn bool
			patches.ApplyFunc(destroyCubestorImageOnNode, func(_ context.Context, _, _ string, target *node.Node, deactivateOnly bool) (bool, bool, error) {
				if !deactivateOnly && executed && target.ID() == "node-cs-back" {
					deletedOnReturn = true
				}
				return false, executed, nil
			})
			var notified string
			patches.ApplyFunc(notifyTemplateCenterArtifactDelete, func(_ context.Context, artifactID string) {
				notified = artifactID
				// Simulate TC deleting the artifact row after S3 reclaim.
				_ = db.Unscoped().Where("artifact_id = ?", artifactID).Delete(&models.RootfsArtifact{}).Error
			})

			if err := cleanupArtifactFully(context.Background(), tc.artifactID, "cubebox", ""); err != nil {
				t.Fatalf("cleanupArtifactFully err=%v", err)
			}
			if notified != tc.artifactID {
				t.Fatalf("notified = %q, want %q (S3 reclaim must not block on offline cubestor nodes)", notified, tc.artifactID)
			}
			var sentinel models.ArtifactNodePlacement
			if err := db.Where("artifact_id = ? AND node_id = ?", tc.artifactID, cubestorSharedPlacementNodeID).First(&sentinel).Error; err != nil {
				t.Fatalf("expected deferred sentinel placement: %v", err)
			}
			if sentinel.DeferredAt <= 0 {
				t.Fatalf("sentinel deferred_at = %d, want > 0", sentinel.DeferredAt)
			}

			// When a Cubestor node returns, deferred GC reconciles and deletes the sentinel.
			patches.ApplyFunc(localcache.NodeIDs, func() []string { return []string{"node-cs-back"} })
			stubCubestorCleanupNodes(t, func(string) []*node.Node { return []*node.Node{testNode("node-cs-back", "10.0.0.5")} })
			executed = true

			reconcileDeferredArtifactPlacements(context.Background())
			if !deletedOnReturn {
				t.Fatalf("expected deferred GC to delete shared volume once cubestor node returned")
			}
			var count int64
			if err := db.Model(&models.ArtifactNodePlacement{}).Where("artifact_id = ?", tc.artifactID).Count(&count).Error; err != nil {
				t.Fatalf("count deferred placements: %v", err)
			}
			if count != 0 {
				t.Fatalf("deferred sentinel count = %d, want 0 after convergence", count)
			}
		})
	}
}
