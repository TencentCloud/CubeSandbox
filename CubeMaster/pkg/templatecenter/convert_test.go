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

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
)

func setupConvertTestDB(t *testing.T) {
	t.Helper()
	t.Cleanup(localcache.ResetNodeCacheForTest())
	localcache.SetNodeForTest(&node.Node{InsID: "node-1", IP: "10.0.0.1", HostFacts: intelFacts()})
	db := newMigrateSharedStoreTestDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(
		&models.TemplateDefinition{},
		&models.TemplateReplica{},
		&models.RootfsArtifact{},
		&models.TemplateImageJob{},
		&models.SnapshotRecord{},
		&models.ArtifactNodePlacement{},
	))
	require.NoError(t, db.Exec(`ALTER TABLE t_cube_template_definition ADD COLUMN alias_key TEXT GENERATED ALWAYS AS (CASE WHEN (kind = 'template' OR kind = '') AND display_name <> '' THEN display_name ELSE NULL END) VIRTUAL`).Error)
	require.NoError(t, db.Exec(`CREATE UNIQUE INDEX idx_convert_test_alias_key ON t_cube_template_definition(alias_key)`).Error)
}

func stubConvertSeams(
	t *testing.T,
	nodes []convertNode,
	convertFn func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error),
) {
	t.Helper()
	origList := listConvertNodesFn
	origConvert := convertPackageFn
	t.Cleanup(func() {
		listConvertNodesFn = origList
		convertPackageFn = origConvert
	})
	listConvertNodesFn = func(string) []convertNode { return nodes }
	convertPackageFn = convertFn
}

func TestConvertTemplateSuccessKeepsSourceAndAlias(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID:        "rfs-src",
		Status:            ArtifactStatusReady,
		WritableLayerSize: "4Gi",
		Ext4SHA256:        "deadbeef",
		Ext4SizeBytes:     1024,
	}).Error)
	reqJSON := `{"backend":"xfs","annotations":{"cube.master.app_snapshot.template_id":"tpl-src","cube.master.app_snapshot.template_alias":"my-tpl","cube.master.jfs.template_variant_id":"tpl-var","cube.master.jfs.template_variant_policy":"strict"}}`
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:       "tpl-src",
		DisplayName:      "my-tpl",
		InstanceType:     "cubebox",
		Version:          "v1",
		Status:           StatusReady,
		Kind:             TemplateKindTemplate,
		OriginNodeID:     "node-1",
		StorageBackend:   constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-src",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-src", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   "rfs-src",
	}))

	var gotReq *snapshotv1.ConvertRequest
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(_ context.Context, nodeIP string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			require.Equal(t, "10.0.0.1", nodeIP)
			gotReq = req
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
		},
	)

	res, err := ConvertTemplate(ctx, "tpl-src", "cubestor")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "tpl-src", res.SourceID)
	require.NotEmpty(t, res.ID)
	require.NotEqual(t, "tpl-src", res.ID)
	require.Equal(t, constants.SnapshotBackendCubestor, res.Backend)
	require.Equal(t, "node-1", res.NodeID)

	require.NotNil(t, gotReq)
	require.Equal(t, "tpl-src", gotReq.GetSourceId())
	require.Equal(t, constants.SnapshotBackendXFS, gotReq.GetSourceBackend())
	wantID, _, _ := hostcompat.TemplateVariantID(res.ID, intelFacts().CPUIDHash, intelFacts().HostKernelRelease)
	require.Equal(t, wantID, gotReq.GetTargetId())
	require.Equal(t, constants.SnapshotBackendCubestor, gotReq.GetTargetBackend())

	newDef, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	require.Equal(t, StatusReady, newDef.Status)
	require.Empty(t, newDef.DisplayName, "converted template must not steal the source alias")
	require.Equal(t, constants.SnapshotBackendCubestor, newDef.StorageBackend)
	require.Equal(t, uint64(4096), newDef.RootfsSizeBytesAtSnapshot)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newDef.RequestJSON), &decoded))
	require.Equal(t, constants.SnapshotBackendCubestor, decoded["backend"])
	ann := decoded["annotations"].(map[string]any)
	require.Equal(t, res.ID, ann[constants.CubeAnnotationAppSnapshotTemplateID])
	require.NotContains(t, ann, constants.CubeAnnotationAppSnapshotTemplateAlias)
	_, hasVarID := ann[constants.CubeAnnotationJFSTemplateVariantID]
	require.False(t, hasVarID)

	srcDef, err := GetDefinition(ctx, "tpl-src")
	require.NoError(t, err)
	require.Equal(t, "my-tpl", srcDef.DisplayName)
	require.Equal(t, constants.SnapshotBackendXFS, srcDef.StorageBackend)
	require.Equal(t, reqJSON, srcDef.RequestJSON, "source request JSON must be untouched")

	replicas, err := ListReplicas(ctx, res.ID)
	require.NoError(t, err)
	require.Len(t, replicas, 1)
	require.Equal(t, "node-1", replicas[0].NodeID)
	require.Equal(t, ReplicaStatusReady, replicas[0].Status)
}

func TestConvertTemplateFailureMarksFailedKeepsSourceAndRetriesSameID(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-fail",
		Status:     ArtifactStatusReady,
	}).Error)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:       "tpl-fail",
		DisplayName:      "keep-alias",
		InstanceType:     "cubebox",
		Status:           StatusReady,
		Kind:             TemplateKindTemplate,
		OriginNodeID:     "node-1",
		StorageBackend:   constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-fail",
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-fail", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
	}))

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return nil, errors.New("cubelet copy failed")
		},
	)

	res, err := ConvertTemplate(ctx, "tpl-fail", "cubestor")
	require.ErrorContains(t, err, "cubelet copy failed")
	require.NotNil(t, res)

	failedDef, getErr := GetDefinition(ctx, res.ID)
	require.NoError(t, getErr)
	require.Equal(t, StatusFailed, failedDef.Status)
	require.NotEmpty(t, failedDef.LastError)

	srcDef, getErr := GetDefinition(ctx, "tpl-fail")
	require.NoError(t, getErr)
	require.Equal(t, "keep-alias", srcDef.DisplayName)

	calls := 0
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(_ context.Context, _ string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			calls++
			require.True(t, strings.HasPrefix(req.GetTargetId(), res.ID+"-hf1-"))
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 2048}, nil
		},
	)
	retry, retryErr := ConvertTemplate(ctx, "tpl-fail", "cubestor")
	require.NoError(t, retryErr)
	require.Equal(t, res.ID, retry.ID)
	require.Equal(t, 1, calls)

	retryDef, retryGetErr := GetDefinition(ctx, retry.ID)
	require.NoError(t, retryGetErr)
	require.Equal(t, StatusReady, retryDef.Status)
	require.Equal(t, uint64(2048), retryDef.RootfsSizeBytesAtSnapshot)

	third, thirdErr := ConvertTemplate(ctx, "tpl-fail", "cubestor")
	require.NoError(t, thirdErr)
	require.Equal(t, res.ID, third.ID)
	require.Equal(t, 1, calls, "READY conversion must not copy the package again")
}

func TestConvertTemplateValidationErrors(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	stubConvertSeams(t, nil, func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		t.Fatal("validation must fail before any package copy")
		return nil, nil
	})

	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     "tpl-creating",
		InstanceType:   "cubebox",
		Status:         StatusCreating,
		Kind:           TemplateKindTemplate,
		StorageBackend: constants.SnapshotBackendXFS,
	}).Error)
	_, err := ConvertTemplate(ctx, "tpl-creating", "cubestor")
	require.ErrorIs(t, err, ErrConvertSourceNotReady)

	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     "tpl-cubestor",
		InstanceType:   "cubebox",
		Status:         StatusReady,
		Kind:           TemplateKindTemplate,
		StorageBackend: constants.SnapshotBackendCubestor,
	}).Error)
	_, err = ConvertTemplate(ctx, "tpl-cubestor", "cubestor")
	require.ErrorIs(t, err, ErrConvertSameBackend)

	_, err = ConvertTemplate(ctx, "tpl-cubestor", "s3")
	require.ErrorIs(t, err, ErrConvertTargetBackendUnsupported)
}

func TestConvertSnapshotSuccessKeepsSourceNameAndSetsRemoteReady(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-snap",
		Status:     ArtifactStatusReady,
	}).Error)
	reqJSON := `{"sandbox_id":"sb-1","template_id":"tpl-base","backend":"xfs","annotations":{"cube.master.storage.backend":"xfs"}}`
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:       "snap-src",
		OriginSandboxID:  "sb-1",
		OriginNodeID:     "node-1",
		OriginNodeIP:     "10.0.0.1",
		InstanceType:     "cubebox",
		Version:          "v1",
		DisplayName:      "snap-alias",
		Status:           StatusReady,
		Backend:          constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-snap",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "snap-src", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   "rfs-snap",
	}))

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(_ context.Context, nodeIP string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			require.Equal(t, "snap-src", req.GetSourceId())
			require.Equal(t, constants.SnapshotBackendCubestor, req.GetTargetBackend())
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 8192}, nil
		},
	)

	res, err := ConvertSnapshot(ctx, "snap-alias", "cubestor")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "snap-src", res.SourceID)
	require.Equal(t, constants.SnapshotBackendCubestor, res.Backend)

	newRec, err := getSnapshotRecord(ctx, res.ID)
	require.NoError(t, err)
	require.Equal(t, StatusReady, newRec.Status)
	require.Equal(t, constants.RemoteStatusReady, newRec.RemoteStatus)
	require.Equal(t, "cubebox", newRec.InstanceType, "converted snapshot must keep the source instance type")
	require.Equal(t, "v1", newRec.Version, "converted snapshot must keep the source version")
	require.Empty(t, newRec.DisplayName, "converted snapshot must not steal the source display name")
	require.Equal(t, uint64(8192), newRec.RootfsSizeBytesAtSnapshot)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newRec.RequestJSON), &decoded))
	require.Equal(t, constants.SnapshotBackendCubestor, decoded["backend"])
	ann := decoded["annotations"].(map[string]any)
	require.Equal(t, "rfs-snap", ann[constants.CubeAnnotationRootfsArtifactID])

	srcRec, err := getSnapshotRecord(ctx, "snap-src")
	require.NoError(t, err)
	require.Equal(t, "snap-alias", srcRec.DisplayName)
}

func TestConvertSnapshotOriginMachineType(t *testing.T) {
	for _, tc := range []struct {
		backend, wantOrigin, wantIP, wantMachine string
	}{
		{constants.SnapshotBackendJFS, "offline", "", "original"},
		{constants.SnapshotBackendXFS, "node-b", "10.0.0.2", "intel-k66"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			setupConvertTestDB(t)
			t.Cleanup(localcache.ResetNodeCacheForTest())
			testSnapshotMachineTypeNodes(t)
			ctx := context.Background()
			require.NoError(t, store.db.Create(&models.SnapshotRecord{
				SnapshotID: "snap-src", OriginNodeID: "offline", OriginMachineType: "original",
				InstanceType: "cubebox", Status: StatusReady, Backend: tc.backend,
				RemoteStatus: constants.RemoteStatusReady, RequestJSON: "{}",
			}).Error)
			require.NoError(t, UpsertReplica(ctx, "snap-src", "cubebox", ReplicaStatus{
				NodeID: "node-b", NodeIP: "10.0.0.2", Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
			}))
			fail := true
			stubConvertSeams(t, []convertNode{{NodeID: "node-b", NodeIP: "10.0.0.2"}},
				func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
					if fail {
						return nil, errors.New("copy failed")
					}
					return &snapshotv1.ConvertResponse{}, nil
				})
			result, err := ConvertSnapshot(ctx, "snap-src", "cubestor")
			require.ErrorContains(t, err, "copy failed")
			checkOrigin := func() {
				t.Helper()
				rec, err := getSnapshotRecord(ctx, result.ID)
				require.NoError(t, err)
				require.Equal(t, tc.wantOrigin, rec.OriginNodeID)
				require.Equal(t, tc.wantIP, rec.OriginNodeIP)
				require.Equal(t, tc.wantMachine, rec.OriginMachineType)
			}
			checkOrigin()
			require.NoError(t, updateSnapshotFields(ctx, result.ID, map[string]any{"origin_machine_type": ""}))
			fail = false
			_, err = ConvertSnapshot(ctx, "snap-src", "cubestor")
			require.NoError(t, err)
			checkOrigin()
		})
	}
}

func TestConvertToCubestorStampsSharedImageVolume(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-shared",
		Status:     ArtifactStatusReady,
	}).Error)
	// A source request as xfs stores it: an ext4 container image carrying the
	// per-node download annotations and one docker image that must be ignored.
	reqJSON := `{
		"backend":"xfs",
		"annotations":{"cube.master.app_snapshot.template_id":"tpl-img"},
		"containers":[
			{"name":"sandbox","image":{"image":"rfs-shared","storage_media":"ext4","annotations":{
				"cube.master.rootfs.artifact.id":"rfs-shared",
				"cube.master.rootfs.artifact.url":"http://master/cube/template/artifact/download?artifact_id=rfs-shared",
				"cube.master.rootfs.artifact.token":"tok",
				"cube.master.rootfs.artifact.direct_url":"https://bucket/presigned"
			}}},
			{"name":"sidecar","image":{"image":"busybox:1.36","storage_media":"docker","annotations":{}}}
		]
	}`
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:       "tpl-img",
		InstanceType:     "cubebox",
		Status:           StatusReady,
		Kind:             TemplateKindTemplate,
		OriginNodeID:     "node-1",
		StorageBackend:   constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-shared",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-img", "cubebox", ReplicaStatus{
		NodeID:     "node-1",
		NodeIP:     "10.0.0.1",
		Status:     ReplicaStatusReady,
		Phase:      ReplicaPhaseReady,
		ArtifactID: "rfs-shared",
	}))
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
		},
	)

	res, err := ConvertTemplate(ctx, "tpl-img", "cubestor")
	require.NoError(t, err)

	newDef, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newDef.RequestJSON), &decoded))
	containers := decoded["containers"].([]any)
	require.Len(t, containers, 2)

	ext4Image := containers[0].(map[string]any)["image"].(map[string]any)
	ext4Ann := ext4Image["annotations"].(map[string]any)
	// Same shared volume a cubestor build stamps, so the converted template
	// boots through AttachCubestorImageVolume with no per-node ext4 download.
	require.Equal(t, "img-rfs-shared", ext4Ann[constants.CubeAnnotationRootfsImageVolume])
	// The download annotations stay: they are what imports the volume once.
	require.Equal(t, "rfs-shared", ext4Ann[constants.CubeAnnotationRootfsArtifactID])
	require.NotEmpty(t, ext4Ann[constants.CubeAnnotationRootfsArtifactToken])
	// A presigned direct URL expires and must not be carried across.
	require.NotContains(t, ext4Ann, constants.CubeAnnotationRootfsArtifactDirectURL)

	dockerImage := containers[1].(map[string]any)["image"].(map[string]any)
	dockerAnn := dockerImage["annotations"].(map[string]any)
	require.NotContains(t, dockerAnn, constants.CubeAnnotationRootfsImageVolume)
}

// A conversion never runs the build/distribution step that marks the artifact
// as living in the cubestor shared image volume. Without that marker, deleting
// the converted template leaves img-<artifactID> behind forever.
func TestConvertToCubestorMarksArtifactSharedImage(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID:           "rfs-mark",
		Status:               ArtifactStatusReady,
		GeneratedRequestJSON: `{"backend":"xfs","instance_type":"cubebox"}`,
	}).Error)
	reqJSON := `{"backend":"xfs","containers":[{"name":"sandbox","image":{"image":"rfs-mark","storage_media":"ext4","annotations":{"cube.master.rootfs.artifact.url":"http://master/cube/template/artifact/download?artifact_id=rfs-mark","cube.master.rootfs.artifact.token":"tok"}}}]}`
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:       "tpl-mark",
		InstanceType:     "cubebox",
		Status:           StatusReady,
		Kind:             TemplateKindTemplate,
		OriginNodeID:     "node-1",
		StorageBackend:   constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-mark",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-mark", "cubebox", ReplicaStatus{
		NodeID:     "node-1",
		NodeIP:     "10.0.0.1",
		Status:     ReplicaStatusReady,
		Phase:      ReplicaPhaseReady,
		ArtifactID: "rfs-mark",
	}))
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)

	_, err := ConvertTemplate(ctx, "tpl-mark", "cubestor")
	require.NoError(t, err)

	artifact, err := getRootfsArtifactByID(ctx, "rfs-mark")
	require.NoError(t, err)
	shared, instType := sharedImageCleanupInfo(artifact.GeneratedRequestJSON)
	require.True(t, shared, "converted template must let artifact GC reclaim img-rfs-mark")
	require.Equal(t, "cubebox", instType)
}

func TestConvertSnapshotToCubestorStampsSharedImageAndMarksArtifact(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID:           "rfs-snap-shared",
		Status:               ArtifactStatusReady,
		GeneratedRequestJSON: `{"backend":"xfs","instance_type":"cubebox"}`,
	}).Error)
	reqJSON := `{
		"backend":"xfs",
		"annotations":{"cube.master.storage.backend":"xfs"},
		"containers":[
			{"name":"sandbox","image":{"image":"rfs-snap-shared","storage_media":"ext4","annotations":{
				"cube.master.rootfs.artifact.id":"rfs-snap-shared",
				"cube.master.rootfs.artifact.url":"http://master/cube/template/artifact/download?artifact_id=rfs-snap-shared",
				"cube.master.rootfs.artifact.token":"tok",
				"cube.master.rootfs.artifact.direct_url":"https://bucket/presigned"
			}}}
		]
	}`
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:       "snap-shared-src",
		OriginSandboxID:  "sb-1",
		OriginNodeID:     "node-1",
		OriginNodeIP:     "10.0.0.1",
		InstanceType:     "cubebox",
		Version:          "v1",
		Status:           StatusReady,
		Backend:          constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-snap-shared",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "snap-shared-src", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   "rfs-snap-shared",
	}))
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
		},
	)

	res, err := ConvertSnapshot(ctx, "snap-shared-src", "cubestor")
	require.NoError(t, err)

	newRec, err := getSnapshotRecord(ctx, res.ID)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newRec.RequestJSON), &decoded))
	image := decoded["containers"].([]any)[0].(map[string]any)["image"].(map[string]any)
	imageAnn := image["annotations"].(map[string]any)
	require.Equal(t, "img-rfs-snap-shared", imageAnn[constants.CubeAnnotationRootfsImageVolume])
	require.NotContains(t, imageAnn, constants.CubeAnnotationRootfsArtifactDirectURL)

	artifact, err := getRootfsArtifactByID(ctx, "rfs-snap-shared")
	require.NoError(t, err)
	shared, instType := sharedImageCleanupInfo(artifact.GeneratedRequestJSON)
	require.True(t, shared, "converted snapshot must let artifact GC reclaim img-rfs-snap-shared")
	require.Equal(t, "cubebox", instType)
}

func TestConvertWithoutArtifactLeavesImagesUntouched(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	reqJSON := `{"backend":"xfs","containers":[{"name":"sandbox","image":{"image":"rfs-none","storage_media":"ext4","annotations":{}}}]}`
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     "tpl-noart",
		InstanceType:   "cubebox",
		Status:         StatusReady,
		Kind:           TemplateKindTemplate,
		OriginNodeID:   "node-1",
		StorageBackend: constants.SnapshotBackendXFS,
		RequestJSON:    reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-noart", "cubebox", ReplicaStatus{
		NodeID: "node-1",
		NodeIP: "10.0.0.1",
		Status: ReplicaStatusReady,
		Phase:  ReplicaPhaseReady,
	}))
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)

	res, err := ConvertTemplate(ctx, "tpl-noart", "cubestor")
	require.NoError(t, err)

	newDef, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newDef.RequestJSON), &decoded))
	imageAnn := decoded["containers"].([]any)[0].(map[string]any)["image"].(map[string]any)["annotations"].(map[string]any)
	require.NotContains(t, imageAnn, constants.CubeAnnotationRootfsImageVolume)
}

func TestConvertTargetBackendValidation(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	for _, backend := range []string{"", "xfs", "jfs", "s3"} {
		_, err := ConvertTemplate(ctx, "tpl-any", backend)
		if backend == "" {
			require.ErrorIs(t, err, ErrConvertTargetBackendRequired)
		} else {
			require.ErrorIs(t, err, ErrConvertTargetBackendUnsupported)
		}
		_, err = ConvertSnapshot(ctx, "snap-any", backend)
		if backend == "" {
			require.ErrorIs(t, err, ErrConvertTargetBackendRequired)
		} else {
			require.ErrorIs(t, err, ErrConvertTargetBackendUnsupported)
		}
	}
	// Validation must happen before source resolution or any DB row is created.
	var defs []models.TemplateDefinition
	require.NoError(t, store.db.Find(&defs).Error)
	require.Empty(t, defs)
}

func TestConvertRequestJSONDropsDistributionScopeForCubestor(t *testing.T) {
	raw := `{"distribution_scope":["node-a","10.0.0.1"],"backend":"xfs","annotations":{"cube.master.app_snapshot.template_id":"tpl-src"}}`
	rewritten, err := rewriteConvertRequestJSON(raw, "tpl-new", constants.SnapshotBackendCubestor, "", false)
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(rewritten), &decoded))
	require.NotContains(t, decoded, "distribution_scope")
	require.Equal(t, constants.SnapshotBackendCubestor, decoded["backend"])

	_, err = rewriteConvertRequestJSON("{bad-json", "tpl-new", constants.SnapshotBackendCubestor, "", false)
	require.Error(t, err)
}

func TestConvertSnapshotAmbiguousAndRemoteValidation(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	stubConvertSeams(t, nil, func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		t.Fatal("validation must fail before any package copy")
		return nil, nil
	})

	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:  "snap-dup-1",
		DisplayName: "dup-name",
		Status:      StatusReady,
		Backend:     constants.SnapshotBackendXFS,
	}).Error)
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:  "snap-dup-2",
		DisplayName: "dup-name",
		Status:      StatusReady,
		Backend:     constants.SnapshotBackendXFS,
	}).Error)
	_, err := ConvertSnapshot(ctx, "dup-name", "cubestor")
	require.ErrorIs(t, err, ErrConvertAmbiguousSnapshotName)

	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:   "snap-jfs-pending",
		Status:       StatusReady,
		Backend:      constants.SnapshotBackendJFS,
		RemoteStatus: constants.RemoteStatusInProgress,
		RequestJSON:  `{}`,
	}).Error)
	_, err = ConvertSnapshot(ctx, "snap-jfs-pending", "cubestor")
	require.ErrorIs(t, err, ErrConvertRemoteNotReady)
}

// seedConvertTemplate creates a READY xfs template with one READY replica and
// an optional alias / distribution scope, ready for conversion tests.
func seedConvertTemplate(t *testing.T, templateID, alias, reqJSON string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     templateID,
		DisplayName:    alias,
		InstanceType:   "cubebox",
		Version:        "v1",
		Status:         StatusReady,
		Kind:           TemplateKindTemplate,
		OriginNodeID:   "node-1",
		StorageBackend: constants.SnapshotBackendXFS,
		RequestJSON:    reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, templateID, "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
	}))
}

// #12 #14 #15: the target ID is a pure function of source ID and backend.
func TestConvertTemplateTargetIDIsDeterministic(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-det", "", `{"backend":"xfs"}`)

	first := convertedTargetID("tpl-", "tpl-det", constants.SnapshotBackendCubestor)
	second := convertedTargetID("tpl-", "tpl-det", constants.SnapshotBackendCubestor)
	require.Equal(t, first, second, "the same source and backend must map to the same target ID")
	require.True(t, strings.HasPrefix(first, "tpl-"))
	require.Len(t, first, len("tpl-")+24)
	require.Regexp(t, `^tpl-[0-9a-f]{24}$`, first)

	require.NotEqual(t, first, convertedTargetID("tpl-", "tpl-other", constants.SnapshotBackendCubestor))
	require.NotEqual(t, first, convertedTargetID("tpl-", "tpl-det", constants.SnapshotBackendXFS))

	// The conversion path uses the same deterministic ID.
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	res, err := ConvertTemplate(ctx, "tpl-det", "cubestor")
	require.NoError(t, err)
	require.Equal(t, first, res.ID)
}

// #13: snapshot target IDs are deterministic too.
func TestConvertSnapshotTargetIDIsDeterministic(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:   "snap-det",
		OriginNodeID: "node-1",
		InstanceType: "cubebox",
		Version:      "v1",
		Status:       StatusReady,
		Backend:      constants.SnapshotBackendXFS,
		RequestJSON:  `{"backend":"xfs"}`,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "snap-det", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
	}))

	expected := convertedTargetID(snapshotIDPrefix, "snap-det", constants.SnapshotBackendCubestor)
	require.Regexp(t, `^snap-[0-9a-f]{24}$`, expected)

	calls := 0
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			calls++
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	first, err := ConvertSnapshot(ctx, "snap-det", "cubestor")
	require.NoError(t, err)
	require.Equal(t, expected, first.ID)

	second, err := ConvertSnapshot(ctx, "snap-det", "cubestor")
	require.NoError(t, err)
	require.Equal(t, expected, second.ID)
	require.Equal(t, 1, calls, "a READY converted snapshot must not be copied again")
}

// #16 #22: a READY target row is resumed without another package copy.
func TestConvertTemplateReadyRowResumesWithoutCopy(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-resume", "", `{"backend":"xfs"}`)

	calls := 0
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			calls++
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	first, err := ConvertTemplate(ctx, "tpl-resume", "cubestor")
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	for i := 0; i < 2; i++ {
		again, err := ConvertTemplate(ctx, "tpl-resume", "cubestor")
		require.NoError(t, err)
		require.Equal(t, first.ID, again.ID, "retries must reuse the same target ID")
	}
	require.Equal(t, 1, calls, "a READY target must never be copied again")
}

// #17: a READY target whose request drifted is reported, never overwritten.
func TestConvertTemplateReadyRowWithDifferentRequestFails(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-drift", "", `{"backend":"xfs"}`)
	targetID := convertedTargetID("tpl-", "tpl-drift", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     targetID,
		InstanceType:   "cubebox",
		Status:         StatusReady,
		Kind:           TemplateKindTemplate,
		StorageBackend: constants.SnapshotBackendCubestor,
		RequestJSON:    `{"backend":"cubestor","annotations":{"stale":"yes"}}`,
	}).Error)

	called := false
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			called = true
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	_, err := ConvertTemplate(ctx, "tpl-drift", "cubestor")
	require.ErrorContains(t, err, "different request")
	require.False(t, called, "a conflicting READY row must stop before any copy")

	existing, getErr := GetDefinition(ctx, targetID)
	require.NoError(t, getErr)
	require.Equal(t, `{"backend":"cubestor","annotations":{"stale":"yes"}}`, existing.RequestJSON,
		"the existing row must not be overwritten")
}

// #18: retrying a FAILED row resets it to CREATING and clears the error.
func TestConvertTemplateRetryResetsFailedRow(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-reset", "", `{"backend":"xfs"}`)

	failing := true
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			if failing {
				return nil, errors.New("cubelet copy failed")
			}
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 2048}, nil
		},
	)
	failed, err := ConvertTemplate(ctx, "tpl-reset", "cubestor")
	require.Error(t, err)

	failedDef, err := GetDefinition(ctx, failed.ID)
	require.NoError(t, err)
	require.Equal(t, StatusFailed, failedDef.Status)
	require.NotEmpty(t, failedDef.LastError)

	failing = false
	retried, err := ConvertTemplate(ctx, "tpl-reset", "cubestor")
	require.NoError(t, err)
	require.Equal(t, failed.ID, retried.ID)

	retriedDef, err := GetDefinition(ctx, retried.ID)
	require.NoError(t, err)
	require.Equal(t, StatusReady, retriedDef.Status)
	require.Empty(t, retriedDef.LastError, "a successful retry must clear the previous error")
	require.Equal(t, uint64(2048), retriedDef.RootfsSizeBytesAtSnapshot)
}

// #19: a target row in a non-retryable state is rejected.
func TestConvertTemplateNonRetryableTargetRejected(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-deleting", "", `{"backend":"xfs"}`)
	targetID := convertedTargetID("tpl-", "tpl-deleting", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     targetID,
		InstanceType:   "cubebox",
		Status:         StatusDeleting,
		Kind:           TemplateKindTemplate,
		StorageBackend: constants.SnapshotBackendCubestor,
		RequestJSON:    `{"backend":"cubestor"}`,
	}).Error)

	called := false
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			called = true
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	_, err := ConvertTemplate(ctx, "tpl-deleting", "cubestor")
	require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
	require.False(t, called)
}

// #20 #21: snapshot retry resets remote_status and a READY row is reused.
func TestConvertSnapshotRetryResetsRemoteStatus(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:   "snap-remote",
		OriginNodeID: "node-1",
		InstanceType: "cubebox",
		Version:      "v1",
		Status:       StatusReady,
		Backend:      constants.SnapshotBackendXFS,
		RequestJSON:  `{"backend":"xfs"}`,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "snap-remote", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
	}))

	failing := true
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			if failing {
				return nil, errors.New("copy failed")
			}
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	failed, err := ConvertSnapshot(ctx, "snap-remote", "cubestor")
	require.Error(t, err)
	failedRec, err := getSnapshotRecord(ctx, failed.ID)
	require.NoError(t, err)
	require.Equal(t, StatusFailed, failedRec.Status)
	require.Equal(t, constants.RemoteStatusPending, failedRec.RemoteStatus)

	failing = false
	retried, err := ConvertSnapshot(ctx, "snap-remote", "cubestor")
	require.NoError(t, err)
	require.Equal(t, failed.ID, retried.ID)
	retriedRec, err := getSnapshotRecord(ctx, retried.ID)
	require.NoError(t, err)
	require.Equal(t, StatusReady, retriedRec.Status)
	require.Equal(t, constants.RemoteStatusReady, retriedRec.RemoteStatus)
}

// #23 #24 #25: the source template is never mutated on any path.
func TestConvertTemplateSourceUntouchedOnAllPaths(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	reqJSON := `{"backend":"xfs","annotations":{"cube.master.app_snapshot.template_id":"tpl-src-keep","cube.master.app_snapshot.template_alias":"keep-alias"}}`
	seedConvertTemplate(t, "tpl-src-keep", "keep-alias", reqJSON)

	snapshotSource := func() (string, string, []models.TemplateReplica) {
		def, err := GetDefinition(ctx, "tpl-src-keep")
		require.NoError(t, err)
		replicas, err := ListReplicas(ctx, "tpl-src-keep")
		require.NoError(t, err)
		return def.DisplayName, def.RequestJSON, replicas
	}
	aliasBefore, jsonBefore, replicasBefore := snapshotSource()

	// Failure path.
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return nil, errors.New("copy failed")
		},
	)
	_, err := ConvertTemplate(ctx, "tpl-src-keep", "cubestor")
	require.Error(t, err)
	aliasAfter, jsonAfter, replicasAfter := snapshotSource()
	require.Equal(t, aliasBefore, aliasAfter, "the source alias must survive a failed conversion")
	require.Equal(t, jsonBefore, jsonAfter, "the source request JSON must survive a failed conversion")
	require.Len(t, replicasAfter, len(replicasBefore))

	// Success path.
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	_, err = ConvertTemplate(ctx, "tpl-src-keep", "cubestor")
	require.NoError(t, err)
	aliasFinal, jsonFinal, replicasFinal := snapshotSource()
	require.Equal(t, aliasBefore, aliasFinal, "the source alias must survive a successful conversion")
	require.Equal(t, jsonBefore, jsonFinal, "the source request JSON must survive a successful conversion")
	require.Len(t, replicasFinal, len(replicasBefore))
	require.Equal(t, ReplicaStatusReady, replicasFinal[0].Status)
}

// #26 #12: the source snapshot keeps its display name on every path.
func TestConvertSnapshotSourceDisplayNameKept(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:   "snap-keep",
		DisplayName:  "my-snap",
		OriginNodeID: "node-1",
		InstanceType: "cubebox",
		Version:      "v1",
		Status:       StatusReady,
		Backend:      constants.SnapshotBackendXFS,
		RequestJSON:  `{"backend":"xfs"}`,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "snap-keep", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
	}))

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	res, err := ConvertSnapshot(ctx, "my-snap", "cubestor")
	require.NoError(t, err)

	src, err := getSnapshotRecord(ctx, "snap-keep")
	require.NoError(t, err)
	require.Equal(t, "my-snap", src.DisplayName, "the source display name must stay")
	require.Equal(t, StatusReady, src.Status)

	converted, err := getSnapshotRecord(ctx, res.ID)
	require.NoError(t, err)
	require.Empty(t, converted.DisplayName, "the converted snapshot must not steal the name")
}

// #32: end-to-end scope removal in the stored request of the new template.
func TestConvertTemplateScopeRemovedInStoredRequest(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	reqJSON := `{"distribution_scope":["node-1"],"backend":"xfs","annotations":{"cube.master.app_snapshot.template_id":"tpl-scope"}}`
	seedConvertTemplate(t, "tpl-scope", "", reqJSON)

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	res, err := ConvertTemplate(ctx, "tpl-scope", "cubestor")
	require.NoError(t, err)

	newDef, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newDef.RequestJSON), &decoded))
	require.NotContains(t, decoded, "distribution_scope",
		"a shared cubestor template must not keep the source's per-node scope")

	// The source keeps its own scope untouched.
	srcDef, err := GetDefinition(ctx, "tpl-scope")
	require.NoError(t, err)
	require.Equal(t, reqJSON, srcDef.RequestJSON)
}

// #28 #29: converted objects carry no alias / display name.
func TestConvertedObjectsCarryNoAlias(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	reqJSON := `{"backend":"xfs","annotations":{"cube.master.app_snapshot.template_id":"tpl-noalias","cube.master.app_snapshot.template_alias":"src-alias"}}`
	seedConvertTemplate(t, "tpl-noalias", "src-alias", reqJSON)

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	res, err := ConvertTemplate(ctx, "tpl-noalias", "cubestor")
	require.NoError(t, err)

	newDef, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	require.Empty(t, newDef.DisplayName)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(newDef.RequestJSON), &decoded))
	ann := decoded["annotations"].(map[string]any)
	require.NotContains(t, ann, constants.CubeAnnotationAppSnapshotTemplateAlias)
}

// #64: the FAILED state is persisted even when the caller's context is done.
func TestConvertTemplateFailurePersistsWithCanceledContext(t *testing.T) {
	setupConvertTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	seedConvertTemplate(t, "tpl-cancelctx", "", `{"backend":"xfs"}`)

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			cancel()
			return nil, errors.New("rpc deadline exceeded")
		},
	)
	res, err := ConvertTemplate(ctx, "tpl-cancelctx", "cubestor")
	require.Error(t, err)
	require.NotNil(t, res)

	// Read with a fresh context: the FAILED state must already be committed.
	def, err := GetDefinition(context.Background(), res.ID)
	require.NoError(t, err)
	require.Equal(t, StatusFailed, def.Status,
		"a canceled request context must not strand the row in CREATING")
	require.NotEmpty(t, def.LastError)
}

// #65: the converted template records the cubestor backend everywhere.
func TestConvertTemplateStoresCubestorBackend(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-backend", "", `{"backend":"xfs","annotations":{"cube.master.storage.backend":"xfs"}}`)

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	res, err := ConvertTemplate(ctx, "tpl-backend", "cubestor")
	require.NoError(t, err)

	def, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	require.Equal(t, constants.SnapshotBackendCubestor, def.StorageBackend)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(def.RequestJSON), &decoded))
	require.Equal(t, constants.SnapshotBackendCubestor, decoded["backend"])
	ann := decoded["annotations"].(map[string]any)
	require.Equal(t, constants.SnapshotBackendCubestor, ann[constants.CubeAnnotationStorageBackend])
	require.Equal(t, res.ID, ann[constants.CubeAnnotationAppSnapshotTemplateID])
}

// #68: no healthy node rejects the conversion before any row is created.
func TestConvertTemplateNoHealthyNodeCreatesNoRow(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-nonode", "", `{"backend":"xfs"}`)

	called := false
	stubConvertSeams(t,
		nil,
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			called = true
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	_, err := ConvertTemplate(ctx, "tpl-nonode", "cubestor")
	require.ErrorIs(t, err, ErrConvertNoCompatibleNode)
	require.False(t, called)

	var defs []models.TemplateDefinition
	require.NoError(t, store.db.Find(&defs).Error)
	require.Len(t, defs, 1, "only the source row may exist")
}

// A live CREATING attempt must not be reset.
func TestConvertTemplateCreatingTargetIsNotReset(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-creating-target", "", `{"backend":"xfs"}`)
	targetID := convertedTargetID("tpl-", "tpl-creating-target", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     targetID,
		InstanceType:   "cubebox",
		Status:         StatusCreating,
		Kind:           TemplateKindTemplate,
		StorageBackend: constants.SnapshotBackendCubestor,
		RequestJSON:    `{"backend":"cubestor"}`,
	}).Error)

	called := false
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			called = true
			return &snapshotv1.ConvertResponse{}, nil
		},
	)
	_, err := ConvertTemplate(ctx, "tpl-creating-target", "cubestor")
	require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
	require.False(t, called, "an in-flight target must not be copied again")

	existing, getErr := GetDefinition(ctx, targetID)
	require.NoError(t, getErr)
	require.Equal(t, StatusCreating, existing.Status)
}

// A CREATING row whose lease has expired may be taken over, so a conversion
// whose owning replica died is still retryable.
func TestConvertTemplateExpiredCreatingTargetIsRetried(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-stale-creating", "", `{"backend":"xfs"}`)
	targetID := convertedTargetID("tpl-", "tpl-stale-creating", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     targetID,
		InstanceType:   "cubebox",
		Status:         StatusCreating,
		Kind:           TemplateKindTemplate,
		StorageBackend: constants.SnapshotBackendCubestor,
		RequestJSON:    `{"backend":"cubestor"}`,
	}).Error)
	stale := time.Now().Add(-SnapshotOperationTimeout() - time.Minute)
	require.NoError(t, store.db.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", targetID).Update("updated_at", stale).Error)

	var calls int
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			calls++
			return &snapshotv1.ConvertResponse{TargetId: targetID, RootfsSizeBytes: 2048}, nil
		},
	)
	res, err := ConvertTemplate(ctx, "tpl-stale-creating", "cubestor")
	require.NoError(t, err, "an expired CREATING row must be retryable")
	require.Equal(t, targetID, res.ID)
	require.Equal(t, 1, calls)

	existing, getErr := GetDefinition(ctx, targetID)
	require.NoError(t, getErr)
	require.Equal(t, StatusReady, existing.Status)
	require.Equal(t, uint64(2048), existing.RootfsSizeBytesAtSnapshot)
}

// A zero timestamp means the attempt lease has not started, so the row is
// never taken over.
func TestConvertAttemptExpired(t *testing.T) {
	require.False(t, convertAttemptExpired(time.Time{}), "a zero timestamp is a fresh attempt")
	require.False(t, convertAttemptExpired(time.Now()), "a live attempt must not be preempted")
	require.True(t, convertAttemptExpired(time.Now().Add(-SnapshotOperationTimeout()-time.Minute)),
		"a row older than the RPC budget may be taken over")
}

// Snapshots follow the same rule: an expired CREATING row can be retried.
func TestConvertSnapshotExpiredCreatingTargetIsRetried(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:  "snap-stale",
		DisplayName: "snap-stale-name",
		Status:      StatusReady,
		Backend:     constants.SnapshotBackendXFS,
		RequestJSON: `{"backend":"xfs"}`,
	}).Error)
	// An xfs source must have a READY replica, or no conversion node is eligible.
	require.NoError(t, store.db.Create(&models.TemplateReplica{
		TemplateID: "snap-stale",
		NodeID:     "node-1",
		NodeIP:     "10.0.0.1",
		Status:     StatusReady,
	}).Error)
	targetID := convertedTargetID(snapshotIDPrefix, "snap-stale", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID: targetID,
		Status:     StatusCreating,
		Backend:    constants.SnapshotBackendCubestor,
	}).Error)
	stale := time.Now().Add(-SnapshotOperationTimeout() - time.Minute)
	require.NoError(t, store.db.Table(constants.SnapshotTableName).
		Where("snapshot_id = ?", targetID).Update("updated_at", stale).Error)

	var calls int
	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			calls++
			return &snapshotv1.ConvertResponse{TargetId: targetID, RootfsSizeBytes: 2048}, nil
		},
	)
	res, err := ConvertSnapshot(ctx, "snap-stale", "cubestor")
	require.NoError(t, err)
	require.Equal(t, targetID, res.ID)
	require.Equal(t, 1, calls)

	rec, getErr := getSnapshotRecord(ctx, targetID)
	require.NoError(t, getErr)
	require.Equal(t, StatusReady, rec.Status)
}

// A retried conversion resets a FAILED row, and the retry must persist the
// same request serialization that the READY comparison uses, or the next
// resume reports "already exists with a different request".
func TestConvertSnapshotResumeAfterFailedResetMatchesRequest(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-snap-reset",
		Status:     ArtifactStatusReady,
	}).Error)
	reqJSON := `{"sandbox_id":"sb-1","template_id":"tpl-base","backend":"xfs","extra_unknown_field":"dropped-by-struct",` +
		`"annotations":{"cube.master.storage.backend":"xfs"}}`
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:       "snap-reset-src",
		OriginNodeID:     "node-1",
		OriginNodeIP:     "10.0.0.1",
		InstanceType:     "cubebox",
		Version:          "v1",
		Status:           StatusReady,
		Backend:          constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-snap-reset",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "snap-reset-src", "cubebox", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "cubebox",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   "rfs-snap-reset",
	}))

	targetID := convertedTargetID(snapshotIDPrefix, "snap-reset-src", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:       targetID,
		Status:           StatusFailed,
		Backend:          constants.SnapshotBackendCubestor,
		InstanceType:     "cubebox",
		Version:          "v1",
		OriginNodeID:     "node-1",
		OriginNodeIP:     "10.0.0.1",
		RootfsArtifactID: "rfs-snap-reset",
		RequestJSON:      `{"stale":true}`,
	}).Error)

	stubConvertSeams(t,
		[]convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}},
		func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
			return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
		},
	)

	first, err := ConvertSnapshot(ctx, "snap-reset-src", "cubestor")
	require.NoError(t, err)
	require.Equal(t, targetID, first.ID)

	second, err := ConvertSnapshot(ctx, "snap-reset-src", "cubestor")
	require.NoError(t, err, "the READY row written by a retry must resume cleanly")
	require.Equal(t, targetID, second.ID)
}

func TestConvertTemplateForwardsSharedImageImportSpec(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID:        "rfs-imp",
		Status:            ArtifactStatusReady,
		WritableLayerSize: "4Gi",
	}).Error)
	reqJSON := `{
		"backend": "xfs",
		"containers": [{
			"image": {
				"storage_media": "ext4",
				"annotations": {
					"cube.master.rootfs.artifact.url": "http://master/rfs-imp",
					"cube.master.rootfs.artifact.token": "tok",
					"cube.master.rootfs.artifact.direct_url": "https://s3/expired"
				}
			}
		}]
	}`
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:       "tpl-imp-src",
		InstanceType:     "gpu-box",
		Version:          "v1",
		Status:           StatusReady,
		Kind:             TemplateKindTemplate,
		OriginNodeID:     "node-1",
		StorageBackend:   constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-imp",
		RequestJSON:      reqJSON,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-imp-src", "gpu-box", ReplicaStatus{
		NodeID:       "node-1",
		NodeIP:       "10.0.0.1",
		InstanceType: "gpu-box",
		Status:       ReplicaStatusReady,
		Phase:        ReplicaPhaseReady,
		ArtifactID:   "rfs-imp",
	}))

	var gotInstanceType string
	var gotReq *snapshotv1.ConvertRequest
	stubConvertSeams(t, nil, func(_ context.Context, _ string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		gotReq = req
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})
	listConvertNodesFn = func(instanceType string) []convertNode {
		gotInstanceType = instanceType
		return []convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}}
	}

	_, err := ConvertTemplate(ctx, "tpl-imp-src", "cubestor")
	require.NoError(t, err)
	require.Equal(t, "gpu-box", gotInstanceType, "node listing must filter by source instance type")
	require.NotNil(t, gotReq)
	require.Equal(t, "img-rfs-imp", gotReq.GetSharedImageVolume())
	require.Equal(t, "http://master/rfs-imp", gotReq.GetSharedImageAnnotations()[constants.CubeAnnotationRootfsArtifactURL])
	require.NotContains(t, gotReq.GetSharedImageAnnotations(), constants.CubeAnnotationRootfsArtifactDirectURL)

	var artifact models.RootfsArtifact
	require.NoError(t, store.db.Where("artifact_id = ?", "rfs-imp").First(&artifact).Error)
	tagged, instType := sharedImageCleanupInfo(artifact.GeneratedRequestJSON)
	require.True(t, tagged)
	require.Equal(t, "gpu-box", instType, "shared image marker must backfill instance type for artifact GC")
}

func TestConvertSnapshotRejectsExpiredAndClearsExpiryOnCopy(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	stubConvertSeams(t, []convertNode{{NodeID: "node-peer", NodeIP: "10.0.0.2"}}, func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})

	past := time.Now().Add(-time.Minute)
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:   "snap-expired",
		InstanceType: "cubebox",
		Version:      "v1",
		Status:       StatusReady,
		Backend:      constants.SnapshotBackendJFS,
		RemoteStatus: constants.RemoteStatusReady,
		OriginNodeID: "node-origin",
		OriginNodeIP: "10.0.0.1",
		RequestJSON:  `{"backend":"jfs"}`,
		ExpiresAt:    &past,
	}).Error)

	_, err := ConvertSnapshot(ctx, "snap-expired", "cubestor")
	require.ErrorIs(t, err, ErrSnapshotExpired)

	future := time.Now().Add(time.Hour)
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID:             "snap-jfs-live",
		InstanceType:           "cubebox",
		Version:                "v1",
		Status:                 StatusReady,
		Backend:                constants.SnapshotBackendJFS,
		RemoteStatus:           constants.RemoteStatusReady,
		OriginNodeID:           "node-origin",
		OriginNodeIP:           "10.0.0.1",
		OriginHostFactsJSON:    `{"cpuid_hash":"sha256:origin"}`,
		CleanupArtifactIDsJSON: `["rfs-old"]`,
		RequestJSON:            `{"backend":"jfs"}`,
		ExpiresAt:              &future,
	}).Error)

	res, err := ConvertSnapshot(ctx, "snap-jfs-live", "cubestor")
	require.NoError(t, err)
	require.Equal(t, "node-peer", res.NodeID)

	rec, err := getSnapshotRecord(ctx, res.ID)
	require.NoError(t, err)
	require.Nil(t, rec.ExpiresAt, "converted snapshot must not inherit an expiring deadline")
	require.Empty(t, rec.CleanupArtifactIDsJSON)
	require.Equal(t, "node-origin", rec.OriginNodeID, "fallback conversion must keep source origin aligned with OriginHostFactsJSON")
	require.Equal(t, "10.0.0.1", rec.OriginNodeIP)
}

func TestConvertTemplateReadyResumeSucceedsWithoutHealthyNodes(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-resume-offline", "", `{"backend":"xfs"}`)

	calls := 0
	stubConvertSeams(t, []convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}}, func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		calls++
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})
	first, err := ConvertTemplate(ctx, "tpl-resume-offline", "cubestor")
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	// Take all nodes offline; resuming the READY target must still succeed
	// without trying to select a new node or calling Cubelet.
	listConvertNodesFn = func(string) []convertNode { return nil }
	second, err := ConvertTemplate(ctx, "tpl-resume-offline", "cubestor")
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, "node-1", second.NodeID)
	require.Equal(t, 1, calls)

	// If the existing READY target's stored request drifted, return ErrConvertRequestMismatch.
	require.NoError(t, store.db.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", first.ID).
		Update("request_json", `{"backend":"cubestor","extra":"drift"}`).Error)
	_, err = ConvertTemplate(ctx, "tpl-resume-offline", "cubestor")
	require.ErrorIs(t, err, ErrConvertRequestMismatch)
}

func TestConvertTemplateSharedImageDownloadURLInvariant(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-nourl",
		Status:     ArtifactStatusReady,
	}).Error)
	reqWithoutURL := `{
		"backend": "xfs",
		"containers": [{
			"image": {
				"storage_media": "ext4",
				"annotations": {}
			}
		}]
	}`
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:       "tpl-nourl",
		InstanceType:     "cubebox",
		Version:          "v1",
		Status:           StatusReady,
		Kind:             TemplateKindTemplate,
		OriginNodeID:     "node-1",
		StorageBackend:   constants.SnapshotBackendXFS,
		RootfsArtifactID: "rfs-nourl",
		RequestJSON:      reqWithoutURL,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-nourl", "cubebox", ReplicaStatus{
		NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox",
		Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
	}))

	var gotReq *snapshotv1.ConvertRequest
	stubConvertSeams(t, []convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}}, func(_ context.Context, _ string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		gotReq = req
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})

	// Without a download URL on either the request or the artifact row,
	// conversion must fail rather than creating a READY template pointing to an unimported img-<artifact>.
	_, err := ConvertTemplate(ctx, "tpl-nourl", "cubestor")
	require.Error(t, err)
	require.Nil(t, gotReq)

	// Once the artifact row has a download endpoint + token, conversion hydrates
	// the download annotations automatically and imports img-rfs-nourl.
	require.NoError(t, store.db.Table(constants.RootfsArtifactTableName).
		Where("artifact_id = ?", "rfs-nourl").
		Updates(map[string]any{
			"master_node_ip":  "http://master.example:8089",
			"download_token":  "tok-hydrated",
			"ext4_sha256":     "abc123",
			"ext4_size_bytes": int64(8192),
		}).Error)

	_, err = ConvertTemplate(ctx, "tpl-nourl", "cubestor")
	require.NoError(t, err)
	require.NotNil(t, gotReq)
	require.Equal(t, "img-rfs-nourl", gotReq.GetSharedImageVolume())
	require.Contains(t, gotReq.GetSharedImageAnnotations()[constants.CubeAnnotationRootfsArtifactURL], "artifact_id=rfs-nourl")
	require.Equal(t, "tok-hydrated", gotReq.GetSharedImageAnnotations()[constants.CubeAnnotationRootfsArtifactToken])
}

func TestConvertTemplateJFSFallbackKeepsOriginAlignedWithHostFacts(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:          "tpl-jfs-origin",
		InstanceType:        "cubebox",
		Version:             "v1",
		Status:              StatusReady,
		Kind:                TemplateKindTemplate,
		OriginNodeID:        "node-origin",
		OriginHostFactsJSON: `{"cpuid_hash":"sha256:origin"}`,
		StorageBackend:      constants.SnapshotBackendJFS,
		RequestJSON:         `{"backend":"jfs"}`,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-jfs-origin", "cubebox", ReplicaStatus{
		NodeID: "node-origin", NodeIP: "10.0.0.1", InstanceType: "cubebox",
		Status: ReplicaStatusReady, Phase: ReplicaPhaseReady, TemplateVariantID: "tpl-jfs-origin-v1",
	}))

	stubConvertSeams(t, []convertNode{{NodeID: "node-peer", NodeIP: "10.0.0.2"}}, func(_ context.Context, _ string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		require.Equal(t, "tpl-jfs-origin-v1", req.GetSourceId())
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})

	res, err := ConvertTemplate(ctx, "tpl-jfs-origin", "cubestor")
	require.NoError(t, err)
	require.Equal(t, "node-peer", res.NodeID)

	def, err := GetDefinition(ctx, res.ID)
	require.NoError(t, err)
	require.Equal(t, "node-origin", def.OriginNodeID, "JFS fallback must keep OriginNodeID aligned with OriginHostFactsJSON")
	require.Equal(t, `{"cpuid_hash":"sha256:origin"}`, def.OriginHostFactsJSON)
}

func TestConvertTemplateHostVariants(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-multi", "", `{"backend":"xfs"}`)
	nodes := []convertNode{{"node-1", "10.0.0.1"}, {"node-2", "10.0.0.2"}, {"node-3", "10.0.0.3"}}
	for _, n := range nodes[1:] {
		facts := intelFacts()
		if n.NodeID == "node-3" {
			facts.CPUIDHash = "sha256:amd"
		}
		localcache.SetNodeForTest(&node.Node{InsID: n.NodeID, IP: n.NodeIP, HostFacts: facts})
		require.NoError(t, UpsertReplica(ctx, "tpl-multi", "cubebox", ReplicaStatus{
			NodeID: n.NodeID, NodeIP: n.NodeIP, Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
		}))
	}
	var calls []string
	stubConvertSeams(t, nodes[:2], func(_ context.Context, ip string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		require.Equal(t, "tpl-multi", req.SourceId)
		calls = append(calls, ip+" "+req.TargetId)
		if len(calls) == 2 {
			return nil, errors.New("second group failed")
		}
		return &snapshotv1.ConvertResponse{}, nil
	})
	_, err := ConvertTemplate(ctx, "tpl-multi", "cubestor")
	require.ErrorIs(t, err, ErrConvertNoCompatibleNode)
	require.Empty(t, calls)
	listConvertNodesFn = func(string) []convertNode { return nodes }
	first, err := ConvertTemplate(ctx, "tpl-multi", "cubestor")
	require.ErrorContains(t, err, "second group failed")
	def, err := GetDefinition(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, StatusFailed, def.Status)
	result, err := ConvertTemplate(ctx, "tpl-multi", "cubestor")
	require.NoError(t, err)
	require.Equal(t, first.ID, result.ID)
	intel, _, _ := hostcompat.TemplateVariantID(result.ID, intelFacts().CPUIDHash, intelFacts().HostKernelRelease)
	amd, _, _ := hostcompat.TemplateVariantID(result.ID, "sha256:amd", intelFacts().HostKernelRelease)
	want := []string{"10.0.0.1 " + intel, "10.0.0.3 " + amd}
	require.Equal(t, append(want, want...), calls)
	reps, err := ListReplicas(ctx, result.ID)
	require.NoError(t, err)
	require.Len(t, reps, 2)
	require.Equal(t, intel, reps[0].TemplateVariantID)
	require.Equal(t, amd, reps[1].TemplateVariantID)
	def, err = GetDefinition(ctx, result.ID)
	require.NoError(t, err)
	require.Equal(t, StatusReady, def.Status)
	require.Contains(t, def.RequestJSON, `"`+constants.CubeAnnotationJFSTemplateVariantPolicy+`":"hf1"`)
}

func TestConvertJFSVariantsViaPeer(t *testing.T) {
	peer := convertNode{"peer", "10.0.0.4"}
	rows := []models.TemplateReplica{
		{NodeID: "a", Status: ReplicaStatusReady, TemplateVariantID: "tpl-src-hf1-intel"},
		{NodeID: "b", Status: ReplicaStatusReady, TemplateVariantID: "tpl-src-hf1-amd"},
		{NodeID: "c", Status: ReplicaStatusReady, TemplateVariantID: "tpl-src-hf1-amd"},
	}
	packages, err := templateVariantPackages(context.Background(), constants.SnapshotBackendJFS, "tpl-src", "tpl-dst", peer, []convertNode{peer}, rows)
	require.NoError(t, err)
	require.Len(t, packages, 2)
	for i, p := range packages {
		require.Equal(t, peer, p.executor)
		require.Equal(t, rows[i].NodeID, p.owner.NodeID)
		require.Equal(t, rows[i].TemplateVariantID, p.sourceID)
		require.Equal(t, strings.Replace(p.sourceID, "tpl-src", "tpl-dst", 1), p.targetID)
	}
}

func TestConvertRejectsExpiredDeletion(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-src", "", "{}")
	require.NoError(t, store.db.Create(&models.SnapshotRecord{
		SnapshotID: "snap-src", Status: StatusReady, Backend: constants.SnapshotBackendXFS, RequestJSON: "{}",
	}).Error)
	stubConvertSeams(t, nil, nil)
	listConvertNodesFn = func(string) []convertNode {
		t.Fatal("a deleted target must be rejected before node selection")
		return nil
	}
	tpl := convertedTargetID("tpl-", "tpl-src", constants.SnapshotBackendCubestor)
	snap := convertedTargetID(snapshotIDPrefix, "snap-src", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{TemplateID: tpl}).Error)
	require.NoError(t, store.db.Create(&models.SnapshotRecord{SnapshotID: snap}).Error)
	for _, status := range []string{StatusDeleting, StatusDeleted} {
		old := map[string]any{"status": status, "updated_at": time.Now().Add(-2 * SnapshotOperationTimeout())}
		require.NoError(t, store.db.Table(constants.TemplateDefinitionTableName).Where("template_id = ?", tpl).Updates(old).Error)
		require.NoError(t, store.db.Table(constants.SnapshotTableName).Where("snapshot_id = ?", snap).Updates(old).Error)
		_, err := ConvertTemplate(ctx, "tpl-src", "cubestor")
		require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
		_, err = ConvertSnapshot(ctx, "snap-src", "cubestor")
		require.ErrorIs(t, err, ErrTemplateAttemptInProgress)
	}
}

func TestConvertRetryLosesClaimBeforeDispatch(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-src", "", "{}")
	id := convertedTargetID("tpl-", "tpl-src", constants.SnapshotBackendCubestor)
	require.NoError(t, store.db.Create(&models.TemplateDefinition{TemplateID: id, Status: StatusFailed}).Error)
	nodes := []convertNode{{NodeID: "node-1", NodeIP: "10.0.0.1"}}
	calls := 0
	stubConvertSeams(t, nodes, func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		calls++
		return &snapshotv1.ConvertResponse{}, nil
	})
	// Finish the competing retry after the first read but before the first CAS.
	list := listConvertNodesFn
	listConvertNodesFn = func(string) []convertNode {
		listConvertNodesFn = list
		_, err := ConvertTemplate(ctx, "tpl-src", "cubestor")
		require.NoError(t, err)
		return nodes
	}
	_, err := ConvertTemplate(ctx, "tpl-src", "cubestor")
	require.ErrorIs(t, err, ErrConvertInProgress)
	require.Equal(t, 1, calls)
	row, err := GetDefinition(ctx, id)
	require.NoError(t, err)
	require.Equal(t, StatusReady, row.Status)
}

func TestConvertStaleResultCannotOverwriteNewAttempt(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	row := &models.SnapshotRecord{SnapshotID: "snap-target", Status: StatusCreating}
	require.NoError(t, store.db.Create(row).Error)
	started := row.UpdatedAt
	require.NoError(t, store.db.Model(row).Update("updated_at", started.Add(SnapshotOperationTimeout())).Error)
	err := finishConvert(ctx, row.SnapshotID, started, map[string]any{"status": StatusReady}, ReplicaStatus{NodeID: "stale", Status: ReplicaStatusReady})
	require.ErrorIs(t, err, ErrConvertInProgress)
	replicas, err := ListReplicas(ctx, row.SnapshotID)
	require.NoError(t, err)
	require.Empty(t, replicas)
	markConvertFailed(row.SnapshotID, started, errors.New("late failure"))
	current, err := getSnapshotRecord(ctx, row.SnapshotID)
	require.NoError(t, err)
	require.Equal(t, StatusCreating, current.Status)
}

func TestConvertLeaseRenewal(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	row := &models.TemplateDefinition{TemplateID: "tpl-renew", Status: StatusCreating}
	row.UpdatedAt = time.Now().Truncate(time.Second).Add(-time.Minute)
	require.NoError(t, store.db.Create(row).Error)
	stale := *row
	require.NoError(t, renewConvertLease(ctx, row))
	require.True(t, row.UpdatedAt.After(stale.UpdatedAt))
	require.ErrorIs(t, renewConvertLease(ctx, &stale), ErrConvertInProgress)
	require.ErrorIs(t, finishConvert(ctx, row.TemplateID, stale.UpdatedAt, map[string]any{"status": StatusReady},
		ReplicaStatus{NodeID: "stale", Status: ReplicaStatusReady}), ErrConvertInProgress)
	require.NoError(t, finishConvert(ctx, row.TemplateID, row.UpdatedAt, map[string]any{"status": StatusReady}))
	replicas, err := ListReplicas(ctx, row.TemplateID)
	require.NoError(t, err)
	require.Empty(t, replicas)
}

func TestConvertXFSGroupsByMachineTypeAndFreezesOrigin(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-xfs-mt", "", `{"backend":"xfs"}`)

	n1 := sharedNode("node-1", "6.6.1", "T")
	n1.IP = "10.0.0.1"
	n2 := sharedNode("node-2", "6.6.2", "T")
	n2.IP = "10.0.0.2"
	localcache.SetNodeForTest(n1)
	localcache.SetNodeForTest(n2)
	require.NoError(t, UpsertReplica(ctx, "tpl-xfs-mt", "cubebox", ReplicaStatus{
		NodeID: n2.ID(), NodeIP: n2.IP, Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
	}))

	var targets []string
	stubConvertSeams(t, []convertNode{{n1.ID(), n1.IP}, {n2.ID(), n2.IP}}, func(_ context.Context, _ string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		targets = append(targets, req.GetTargetId())
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 2048}, nil
	})

	res, err := ConvertTemplate(ctx, "tpl-xfs-mt", "cubestor")
	require.NoError(t, err)
	require.Len(t, targets, 1, "same CPU + machine-type across kernels must convert once")

	reps, err := ListReplicas(ctx, res.ID)
	require.NoError(t, err)
	require.Len(t, reps, 1)
	require.Equal(t, "T", reps[0].OriginMachineType)
	require.Contains(t, reps[0].OriginHostFactsJSON, `"cpuid_hash":"cpu"`)
	require.Contains(t, reps[0].OriginHostFactsJSON, `"host_kernel_release":"6.6.1"`)

	// Remove the original builder and verify cross-kernel reuse on a new peer
	// in T, while rejecting a different machine-type or unbound peer.
	localcache.ResetNodeCacheForTest()
	got, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-t", "6.6.9", "T"))
	require.NoError(t, err)
	require.Equal(t, reps[0].TemplateVariantID, got)

	_, err = resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-u", "6.6.1", "U"))
	require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
	_, err = resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-unbound", "6.6.1", ""))
	require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
}

func TestConvertXFSSameKernelDistinctMachineTypesDeterministicDisambiguation(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-xfs-collide", "", `{"backend":"xfs"}`)

	nT := sharedNode("node-1", "6.6.1", "T")
	nT.IP = "10.0.0.1"
	nU := sharedNode("node-2", "6.6.1", "U")
	nU.IP = "10.0.0.2"
	nUnbound := sharedNode("node-3", "6.6.1", "")
	nUnbound.IP = "10.0.0.3"
	for _, n := range []*node.Node{nT, nU, nUnbound} {
		localcache.SetNodeForTest(n)
	}
	for _, n := range []*node.Node{nU, nUnbound} {
		require.NoError(t, UpsertReplica(ctx, "tpl-xfs-collide", "cubebox", ReplicaStatus{
			NodeID: n.ID(), NodeIP: n.IP, Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
		}))
	}

	nodes := []convertNode{{nT.ID(), nT.IP}, {nU.ID(), nU.IP}, {nUnbound.ID(), nUnbound.IP}}
	var firstAttempt, secondAttempt []string
	attempt := 1
	stubConvertSeams(t, nodes, func(_ context.Context, _ string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		if attempt == 1 {
			firstAttempt = append(firstAttempt, req.GetTargetId())
			if len(firstAttempt) == 2 {
				return nil, errors.New("transient convert error")
			}
			return &snapshotv1.ConvertResponse{}, nil
		}
		secondAttempt = append(secondAttempt, req.GetTargetId())
		return &snapshotv1.ConvertResponse{}, nil
	})

	_, err := ConvertTemplate(ctx, "tpl-xfs-collide", "cubestor")
	require.ErrorContains(t, err, "transient convert error")
	require.Len(t, firstAttempt, 2)

	attempt = 2
	res, err := ConvertTemplate(ctx, "tpl-xfs-collide", "cubestor")
	require.NoError(t, err)
	require.Len(t, secondAttempt, 3)
	require.Equal(t, firstAttempt, secondAttempt[:2], "retry must produce identical deterministic target IDs")

	uniqueIDs := map[string]struct{}{}
	for _, id := range secondAttempt {
		uniqueIDs[id] = struct{}{}
	}
	require.Len(t, uniqueIDs, 3, "distinct machine types with same CPU+kernel must not collide")

	idT, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-t", "6.6.9", "T"))
	require.NoError(t, err)
	idU, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-u", "6.6.9", "U"))
	require.NoError(t, err)
	idUnbound, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-0", "6.6.1", ""))
	require.NoError(t, err)
	require.NotEqual(t, idT, idU)
	require.NotEqual(t, idT, idUnbound)
	require.NotEqual(t, idU, idUnbound)

	_, err = resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-0-new-kr", "6.6.2", ""))
	require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
}

func TestConvertXFSRetryAfterGroupRemovalDoesNotReuseOtherGroupID(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	seedConvertTemplate(t, "tpl-xfs-retry-drop", "", `{"backend":"xfs"}`)

	nT := sharedNode("node-1", "6.6.1", "T")
	nT.IP = "10.0.0.1"
	nU := sharedNode("node-2", "6.6.1", "U")
	nU.IP = "10.0.0.2"
	localcache.SetNodeForTest(nT)
	localcache.SetNodeForTest(nU)
	require.NoError(t, UpsertReplica(ctx, "tpl-xfs-retry-drop", "cubebox", ReplicaStatus{
		NodeID: nU.ID(), NodeIP: nU.IP, Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
	}))

	var firstT, firstU, retryU string
	attempt := 1
	stubConvertSeams(t, []convertNode{{nT.ID(), nT.IP}, {nU.ID(), nU.IP}}, func(_ context.Context, ip string, req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		if attempt == 1 {
			if ip == nT.IP {
				firstT = req.GetTargetId()
				return &snapshotv1.ConvertResponse{}, nil
			}
			firstU = req.GetTargetId()
			return nil, errors.New("u failed on attempt 1")
		}
		retryU = req.GetTargetId()
		return &snapshotv1.ConvertResponse{}, nil
	})

	_, err := ConvertTemplate(ctx, "tpl-xfs-retry-drop", "cubestor")
	require.ErrorContains(t, err, "u failed on attempt 1")
	require.NotEmpty(t, firstT)
	require.NotEmpty(t, firstU)
	require.NotEqual(t, firstT, firstU)

	// Remove node-1 (group T) before retrying with only node-2 (group U).
	require.NoError(t, store.db.Unscoped().Where("template_id = ? AND node_id = ?", "tpl-xfs-retry-drop", nT.ID()).Delete(&models.TemplateReplica{}).Error)
	listConvertNodesFn = func(string) []convertNode { return []convertNode{{nU.ID(), nU.IP}} }
	attempt = 2

	res, err := ConvertTemplate(ctx, "tpl-xfs-retry-drop", "cubestor")
	require.NoError(t, err)
	require.Equal(t, firstU, retryU, "retry must keep group U's own target ID")
	require.NotEqual(t, firstT, retryU, "retry must never reuse group T's published target ID")

	gotU, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-u", "6.6.9", "U"))
	require.NoError(t, err)
	require.Equal(t, retryU, gotU)
}

func TestConvertJFSVariantsPreservesOriginAndLegacyFallback(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:     "tpl-jfs-mt",
		InstanceType:   "cubebox",
		Version:        "v1",
		Status:         StatusReady,
		Kind:           TemplateKindTemplate,
		OriginNodeID:   "gone-builder",
		StorageBackend: constants.SnapshotBackendJFS,
		RequestJSON:    `{"backend":"jfs"}`,
	}).Error)

	// 1) Frozen replica with collision suffix whose builder was removed.
	frozenBuilder := sharedNode("gone-builder", "6.6.1", "T")
	baseT, ok := jfsNodeVariantID("tpl-jfs-mt", frozenBuilder)
	require.True(t, ok)
	suffixedT := baseT + "-deadbeef"
	factsT, mtT := freezeReplicaOrigin(frozenBuilder.HostFacts, "T")

	// 2) Legacy replica whose builder is still online with matching CPU+kernel and late-bound label U.
	onlineLegacy := sharedNode("legacy-online", "6.6.1", "U")
	onlineLegacy.HostFacts.CPUIDHash = "cpu-2"
	onlineLegacy.IP = "10.0.0.2"
	localcache.SetNodeForTest(onlineLegacy)
	idLegacyOnline, ok := jfsNodeVariantID("tpl-jfs-mt", onlineLegacy)
	require.True(t, ok)

	// 3) Legacy replica whose builder is completely gone.
	goneLegacy := sharedNode("legacy-gone", "6.6.1", "")
	goneLegacy.HostFacts.CPUIDHash = "cpu-3"
	idLegacyGone, ok := jfsNodeVariantID("tpl-jfs-mt", goneLegacy)
	require.True(t, ok)

	for _, rep := range []ReplicaStatus{
		{
			NodeID: "gone-builder", NodeIP: "10.0.0.9", InstanceType: "cubebox",
			Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
			TemplateVariantID: suffixedT, OriginHostFactsJSON: factsT, OriginMachineType: mtT,
		},
		{
			NodeID: onlineLegacy.ID(), NodeIP: onlineLegacy.IP, InstanceType: "cubebox",
			Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
			TemplateVariantID: idLegacyOnline,
		},
		{
			NodeID: "legacy-gone", NodeIP: "10.0.0.8", InstanceType: "cubebox",
			Status: ReplicaStatusReady, Phase: ReplicaPhaseReady,
			TemplateVariantID: idLegacyGone,
		},
	} {
		require.NoError(t, UpsertReplica(ctx, "tpl-jfs-mt", "cubebox", rep))
	}

	peer := convertNode{NodeID: "node-1", NodeIP: "10.0.0.1"}
	stubConvertSeams(t, []convertNode{peer}, func(_ context.Context, _ string, _ *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})

	res, err := ConvertTemplate(ctx, "tpl-jfs-mt", "cubestor")
	require.NoError(t, err)

	// Frozen builder was gone even before convert; peer in T on new kernel must still resolve.
	gotT, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-t", "6.6.9", "T"))
	require.NoError(t, err)
	require.Equal(t, strings.Replace(suffixedT, "tpl-jfs-mt", res.ID, 1), gotT)

	// Online legacy builder was frozen during convert; remove it now and confirm cross-kernel reuse in U.
	localcache.ResetNodeCacheForTest()
	peerU := sharedNode("peer-u", "6.6.9", "U")
	peerU.HostFacts.CPUIDHash = "cpu-2"
	gotU, err := resolveReadyJFSTemplateVariant(ctx, res.ID, peerU)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(idLegacyOnline, "tpl-jfs-mt", res.ID, 1), gotU)

	// Offline legacy builder stayed legacy: exact CPU+kernel matches, upgraded kernel is rejected.
	peerLegacyExact := sharedNode("peer-l1", "6.6.1", "")
	peerLegacyExact.HostFacts.CPUIDHash = "cpu-3"
	gotLegacy, err := resolveReadyJFSTemplateVariant(ctx, res.ID, peerLegacyExact)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(idLegacyGone, "tpl-jfs-mt", res.ID, 1), gotLegacy)

	peerLegacyUpgraded := sharedNode("peer-l2", "6.6.2", "")
	peerLegacyUpgraded.HostFacts.CPUIDHash = "cpu-3"
	_, err = resolveReadyJFSTemplateVariant(ctx, res.ID, peerLegacyUpgraded)
	require.ErrorIs(t, err, ErrTemplateHasNoReadyReplica)
}

func TestConvertJFSCommittedTemplatePreservesFrozenOrigin(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	factsJSON, _ := freezeReplicaOrigin(sharedNode("node-origin", "6.6.69", "sa5").HostFacts, "sa5")
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:          "tpl-jfs-committed",
		InstanceType:        "cubebox",
		Version:             "v1",
		Status:              StatusReady,
		Kind:                TemplateKindTemplate,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        "node-origin",
		OriginHostFactsJSON: factsJSON,
		StorageBackend:      constants.SnapshotBackendJFS,
		RequestJSON:         `{"backend":"jfs"}`,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-jfs-committed", "cubebox", ReplicaStatus{
		NodeID:              "node-compat",
		NodeIP:              "10.0.0.2",
		InstanceType:        "cubebox",
		Status:              ReplicaStatusReady,
		Phase:               ReplicaPhaseReady,
		OriginHostFactsJSON: factsJSON,
		OriginMachineType:   "sa5",
	}))

	executor := convertNode{NodeID: "node-incompat", NodeIP: "10.0.0.9"}
	var callIP string
	stubConvertSeams(t, []convertNode{executor}, func(_ context.Context, ip string, _ *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		callIP = ip
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})

	res, err := ConvertTemplate(ctx, "tpl-jfs-committed", "cubestor")
	require.NoError(t, err)
	require.Equal(t, executor.NodeIP, callIP)

	reps, err := ListReplicas(ctx, res.ID)
	require.NoError(t, err)
	require.Len(t, reps, 1)
	require.Equal(t, "node-compat", reps[0].NodeID)
	require.Equal(t, "10.0.0.2", reps[0].NodeIP)
	require.Empty(t, reps[0].TemplateVariantID)
	require.Equal(t, factsJSON, reps[0].OriginHostFactsJSON)
	require.Equal(t, "sa5", reps[0].OriginMachineType)
}

func TestConvertXFSCommittedTemplatePreservesFrozenMachineTypeAfterUnbind(t *testing.T) {
	setupConvertTestDB(t)
	ctx := context.Background()

	bound := sharedNode("node-a", "6.6.69", "sa5")
	bound.IP = "10.0.0.1"
	factsJSON, _ := freezeReplicaOrigin(bound.HostFacts, "sa5")
	require.NoError(t, store.db.Create(&models.TemplateDefinition{
		TemplateID:          "tpl-xfs-committed",
		InstanceType:        "cubebox",
		Version:             "v1",
		Status:              StatusReady,
		Kind:                TemplateKindTemplate,
		OriginSandboxID:     "sb-1",
		OriginNodeID:        bound.ID(),
		OriginHostFactsJSON: factsJSON,
		StorageBackend:      constants.SnapshotBackendXFS,
		RequestJSON:         `{"backend":"xfs"}`,
	}).Error)
	require.NoError(t, UpsertReplica(ctx, "tpl-xfs-committed", "cubebox", ReplicaStatus{
		NodeID:              bound.ID(),
		NodeIP:              bound.IP,
		InstanceType:        "cubebox",
		Status:              ReplicaStatusReady,
		Phase:               ReplicaPhaseReady,
		OriginHostFactsJSON: factsJSON,
		OriginMachineType:   "sa5",
	}))
	localcache.SetNodeForTest(bound)
	unbound := sharedNode("node-a", "6.6.69", "")
	unbound.IP = bound.IP
	localcache.SetNodeForTest(unbound)

	stubConvertSeams(t, []convertNode{{bound.ID(), bound.IP}}, func(context.Context, string, *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
		return &snapshotv1.ConvertResponse{RootfsSizeBytes: 4096}, nil
	})

	res, err := ConvertTemplate(ctx, "tpl-xfs-committed", "cubestor")
	require.NoError(t, err)

	reps, err := ListReplicas(ctx, res.ID)
	require.NoError(t, err)
	require.Len(t, reps, 1)
	require.Equal(t, "sa5", reps[0].OriginMachineType)
	require.NotEmpty(t, reps[0].OriginHostFactsJSON)

	localcache.ResetNodeCacheForTest()
	got, err := resolveReadyJFSTemplateVariant(ctx, res.ID, sharedNode("peer-sa5", "6.6.70", "sa5"))
	require.NoError(t, err)
	require.Equal(t, reps[0].TemplateVariantID, got)
}
