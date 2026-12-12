// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

func newRootfsRegisterTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newMigrateSharedStoreTestDB(t)
	require.NoError(t, db.AutoMigrate(&models.RootfsBlob{}, &models.RootfsArtifactBlob{}, &models.TemplateImageJob{}, &models.TemplateReplica{}, &models.SnapshotRecord{}))
	return db
}

// testEROFSManifest builds a real, valid manifest for artifactID using the
// pinned ConverterID and real object keys, so expectedRootfsObjectKey checks
// pass exactly as they would for a genuine report.
func testEROFSManifest(t *testing.T, artifactID string, metaSHA, layerDiff, layerSHA, injectSHA string) *rootfsmanifest.Manifest {
	t.Helper()
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, metaSHA)
	require.NoError(t, err)
	layerKey, err := rootfsmanifest.LayerObjectKey(rootfsmanifest.ConverterID(), layerDiff, layerSHA)
	require.NoError(t, err)
	injectKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleInject, injectSHA)
	require.NoError(t, err)
	m, err := rootfsmanifest.New(rootfsmanifest.ConverterID(),
		rootfsmanifest.Blob{SHA256: metaSHA, Size: 4096, CompressedSize: 1, ObjectKey: metaKey},
		[]rootfsmanifest.Blob{{DiffID: layerDiff, SHA256: layerSHA, Size: 4096, CompressedSize: 1, ObjectKey: layerKey}},
		rootfsmanifest.Blob{SHA256: injectSHA, Size: 4096, CompressedSize: 1, ObjectKey: injectKey},
	)
	require.NoError(t, err)
	return m
}

func TestRemoteBuildResultValidateEROFS(t *testing.T) {
	m := testEROFSManifest(t, "art-validate", sha64('a'), sha64('b'), sha64('c'), sha64('d'))
	canonical, err := m.Marshal()
	require.NoError(t, err)

	base := func() *RemoteBuildResult {
		return &RemoteBuildResult{
			RootfsFormat:   RootfsFormatEROFS,
			ArtifactID:     "art-validate",
			RootfsManifest: string(canonical),
			MasterNodeIP:   "http://master:8080",
			StorageBackend: "fs",
		}
	}
	require.NoError(t, base().Validate(), "a complete EROFS result must validate without ext4 fields")

	noArtifact := base()
	noArtifact.ArtifactID = ""
	require.Error(t, noArtifact.Validate())

	noManifest := base()
	noManifest.RootfsManifest = ""
	require.Error(t, noManifest.Validate())

	badManifest := base()
	badManifest.RootfsManifest = "{not json"
	require.Error(t, badManifest.Validate(), "an unparsable manifest must fail validation")

	noMasterIP := base()
	noMasterIP.MasterNodeIP = ""
	require.Error(t, noMasterIP.Validate())

	noBackend := base()
	noBackend.StorageBackend = ""
	require.Error(t, noBackend.Validate())

	// ext4 fields are never required for EROFS.
	erofs := base()
	erofs.Ext4Path, erofs.Ext4SHA256, erofs.Ext4SizeBytes = "", "", 0
	require.NoError(t, erofs.Validate())
}

func TestRemoteBuildResultIsEROFSAndBuiltFormat(t *testing.T) {
	require.False(t, (&RemoteBuildResult{}).isEROFS())
	require.False(t, (&RemoteBuildResult{RootfsFormat: "ext4"}).isEROFS())
	require.True(t, (&RemoteBuildResult{RootfsFormat: " EROFS "}).isEROFS())
	require.Equal(t, RootfsFormatExt4, (&RemoteBuildResult{}).builtRootfsFormat())
	require.Equal(t, RootfsFormatEROFS, (&RemoteBuildResult{RootfsFormat: "erofs"}).builtRootfsFormat())
}

func TestFinalizeRemoteEROFSArtifactViaRegister(t *testing.T) {
	db := newRootfsRegisterTestDB(t)
	ctx := context.Background()
	const artifactID = "art-finalize-erofs"
	m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
	canonical, err := m.Marshal()
	require.NoError(t, err)
	layoutDigest, err := m.CompositeDigest()
	require.NoError(t, err)
	manifestDigest, err := m.Digest()
	require.NoError(t, err)

	req := &sandboxtypes.CreateTemplateFromImageReq{
		Request:      &sandboxtypes.Request{RequestID: "req-erofs-finalize"},
		TemplateID:   "tpl-erofs-finalize",
		InstanceType: "cubebox",
		RootfsFormat: RootfsFormatEROFS,
		ContainerOverrides: &sandboxtypes.ContainerOverrides{
			Resources: &sandboxtypes.Resource{Cpu: "1000m", Mem: "1024Mi"},
		},
	}
	result := &RemoteBuildResult{
		ArtifactID:              artifactID,
		TemplateSpecFingerprint: "fp-erofs-finalize",
		RootfsFormat:            RootfsFormatEROFS,
		RootfsManifest:          string(canonical),
		MasterNodeIP:            "http://cube-master:8089",
		StorageBackend:          "fs",
		ImageConfigJSON:         `{}`,
	}

	record, generatedReq, adopted, err := registerRemoteBuiltArtifactOnSession(ctx, db, req, result, DockerImageConfig{})
	require.NoError(t, err)
	require.False(t, adopted)
	require.NotNil(t, generatedReq)

	require.Equal(t, ArtifactStatusReady, record.Status)
	require.Equal(t, RootfsFormatEROFS, record.RootfsFormat)
	require.JSONEq(t, string(canonical), record.RootfsManifest)
	require.Equal(t, manifestDigest, record.RootfsManifestDigest)
	require.Equal(t, layoutDigest, record.Ext4SHA256)
	require.True(t, rootfsmanifest.IsLayoutDigest(record.Ext4SHA256))
	require.Equal(t, m.CompositeSize, record.Ext4SizeBytes)
	require.Empty(t, record.Ext4Path)
	require.Empty(t, record.ObjectKey)

	var links []models.RootfsArtifactBlob
	require.NoError(t, db.Where("artifact_id = ?", artifactID).Order("blob_index ASC").Find(&links).Error)
	require.Len(t, links, 3, "meta + 1 layer + inject")
	require.Equal(t, "meta", links[0].Role)
	require.Equal(t, "layer", links[1].Role)
	require.Equal(t, "inject", links[2].Role)

	var blobCount int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("status = ?", RootfsBlobStatusAvailable).Count(&blobCount).Error)
	require.EqualValues(t, 3, blobCount)
}

func TestRecordRootfsArtifactBlobsTxStateMachine(t *testing.T) {
	now := time.Now()

	t.Run("deleting blob fails", func(t *testing.T) {
		db := newRootfsRegisterTestDB(t)
		const artifactID = "art-deleting"
		m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
		layerKey := LayerBlobKey(m.ConverterID, sha64('b'))
		require.NoError(t, db.Create(&models.RootfsBlob{BlobKey: layerKey, Status: RootfsBlobStatusDeleting}).Error)
		err := db.Transaction(func(tx *gorm.DB) error {
			return recordRootfsArtifactBlobsTx(tx, artifactID, m, nil, now)
		})
		require.ErrorIs(t, err, errRootfsBlobUnavailable)
	})

	t.Run("missing row for a reused layer fails", func(t *testing.T) {
		db := newRootfsRegisterTestDB(t)
		const artifactID = "art-reused-missing"
		m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
		err := db.Transaction(func(tx *gorm.DB) error {
			return recordRootfsArtifactBlobsTx(tx, artifactID, m, []string{sha64('b')}, now)
		})
		require.ErrorIs(t, err, errRootfsBlobUnavailable)
	})

	t.Run("delete pending layer revives to available", func(t *testing.T) {
		db := newRootfsRegisterTestDB(t)
		const artifactID = "art-revive"
		m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
		layerKey := LayerBlobKey(m.ConverterID, sha64('b'))
		pendingAt := now.Add(-time.Hour)
		layerObjectKey, err := rootfsmanifest.LayerObjectKey(m.ConverterID, sha64('b'), sha64('c'))
		require.NoError(t, err)
		require.NoError(t, db.Create(&models.RootfsBlob{
			BlobKey: layerKey, Role: "layer", ConverterID: m.ConverterID, DiffID: sha64('b'),
			SHA256: sha64('c'), SizeBytes: 4096, CompressedSizeBytes: 1, ObjectKey: layerObjectKey,
			Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pendingAt, DeleteAttempts: 2,
		}).Error)
		err = db.Transaction(func(tx *gorm.DB) error {
			return recordRootfsArtifactBlobsTx(tx, artifactID, m, []string{sha64('b')}, now)
		})
		require.NoError(t, err)
		row := getRootfsBlobRow(t, db, layerKey)
		require.Equal(t, RootfsBlobStatusAvailable, row.Status)
		require.Nil(t, row.DeletePendingAt)
		require.Zero(t, row.DeleteAttempts)
	})

	t.Run("object key mismatch fails", func(t *testing.T) {
		db := newRootfsRegisterTestDB(t)
		const artifactID = "art-badkey"
		m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
		m.Meta.ObjectKey = "erofs/artifacts/" + artifactID + "/meta-WRONG.erofs.zst"
		err := db.Transaction(func(tx *gorm.DB) error {
			return recordRootfsArtifactBlobsTx(tx, artifactID, m, nil, now)
		})
		require.Error(t, err)
		require.NotErrorIs(t, err, errRootfsBlobUnavailable, "a malformed object key is a different failure than an unavailable blob")
	})

	t.Run("layer sha conflict with existing row fails", func(t *testing.T) {
		db := newRootfsRegisterTestDB(t)
		const artifactID = "art-layer-conflict"
		m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
		layerKey := LayerBlobKey(m.ConverterID, sha64('b'))
		conflictingObjectKey, err := rootfsmanifest.LayerObjectKey(m.ConverterID, sha64('b'), sha64('e'))
		require.NoError(t, err)
		require.NoError(t, db.Create(&models.RootfsBlob{
			BlobKey: layerKey, Role: "layer", ConverterID: m.ConverterID, DiffID: sha64('b'),
			SHA256: sha64('e'), SizeBytes: 8192, CompressedSizeBytes: 1, ObjectKey: conflictingObjectKey,
			Status: RootfsBlobStatusAvailable,
		}).Error)
		err = db.Transaction(func(tx *gorm.DB) error {
			return recordRootfsArtifactBlobsTx(tx, artifactID, m, []string{sha64('b')}, now)
		})
		require.Error(t, err)
		require.NotErrorIs(t, err, errRootfsBlobUnavailable, "a content conflict is a hard failure, not a retryable availability issue")
	})

	t.Run("meta and inject mismatches are overwritten, not rejected", func(t *testing.T) {
		db := newRootfsRegisterTestDB(t)
		const artifactID = "art-meta-overwrite"
		m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
		metaKey := MetaBlobKey(artifactID)
		staleObjectKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, sha64('f'))
		require.NoError(t, err)
		require.NoError(t, db.Create(&models.RootfsBlob{
			BlobKey: metaKey, Role: "meta", SHA256: sha64('f'), SizeBytes: 999, CompressedSizeBytes: 1,
			ObjectKey: staleObjectKey, Status: RootfsBlobStatusAvailable,
		}).Error)
		err = db.Transaction(func(tx *gorm.DB) error {
			return recordRootfsArtifactBlobsTx(tx, artifactID, m, nil, now)
		})
		require.NoError(t, err, "a rebuild's meta blob must overwrite the stale row rather than fail")
		row := getRootfsBlobRow(t, db, metaKey)
		require.Equal(t, sha64('a'), row.SHA256)
	})
}

func TestAbandonUnregisteredRootfsBlobsSkipsReusedLayers(t *testing.T) {
	db := newRootfsRegisterTestDB(t)
	ctx := context.Background()
	const artifactID = "art-abandon-unregistered"
	m := testEROFSManifest(t, artifactID, sha64('a'), sha64('b'), sha64('c'), sha64('d'))
	canonical, err := m.Marshal()
	require.NoError(t, err)

	result := &RemoteBuildResult{
		ArtifactID:     artifactID,
		RootfsFormat:   RootfsFormatEROFS,
		RootfsManifest: string(canonical),
		ReusedDiffIDs:  []string{sha64('b')}, // the layer was reused, not uploaded by this build
	}
	abandonUnregisteredRootfsBlobs(ctx, result)

	// The reused layer must not be recorded as abandoned (no row at all: its
	// lifecycle belongs to whatever registered it originally, not this build).
	var layerCount int64
	require.NoError(t, db.Model(&models.RootfsBlob{}).Where("blob_key = ?", LayerBlobKey(m.ConverterID, sha64('b'))).Count(&layerCount).Error)
	require.Zero(t, layerCount)

	// Meta and inject (this build's own objects) must be recorded DELETE_PENDING.
	metaRow := getRootfsBlobRow(t, db, MetaBlobKey(artifactID))
	require.Equal(t, RootfsBlobStatusDeletePending, metaRow.Status)
	injectRow := getRootfsBlobRow(t, db, InjectBlobKey(artifactID))
	require.Equal(t, RootfsBlobStatusDeletePending, injectRow.Status)
}

func TestAbandonUnregisteredRootfsBlobsNoopForNonEROFS(t *testing.T) {
	newRootfsRegisterTestDB(t)
	// Must not panic and must not touch the db for a non-EROFS (or nil) result.
	require.NotPanics(t, func() { abandonUnregisteredRootfsBlobs(context.Background(), nil) })
	require.NotPanics(t, func() { abandonUnregisteredRootfsBlobs(context.Background(), &RemoteBuildResult{}) })
}

// A BUILT report that fails validation can never be registered by replaying
// it, so on both paths the job fails, the build's objects go to the blob GC,
// and the error is a rejection the callback answers with 409.
func TestPrepareAfterRemoteBuildRejectsInvalidReport(t *testing.T) {
	for _, tc := range []struct {
		name       string
		leaveBuilt bool
		result     *RemoteBuildResult
	}{
		// EROFS result with no manifest.
		{name: "erofs live callback", leaveBuilt: true, result: &RemoteBuildResult{ArtifactID: "art-x", RootfsFormat: RootfsFormatEROFS}},
		{name: "erofs reconcile", leaveBuilt: false, result: &RemoteBuildResult{ArtifactID: "art-x", RootfsFormat: RootfsFormatEROFS}},
		// ext4 result with no ext4 path, sha256 or size.
		{name: "ext4 live callback", leaveBuilt: true, result: &RemoteBuildResult{ArtifactID: "art-y", MasterNodeIP: "http://master:8089"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var updates []map[string]any
			patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			abandonCalls := 0
			patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
			var jobUpdates []map[string]any
			patches.ApplyFunc(updateTemplateImageJob, func(_ context.Context, _ string, values map[string]any) error {
				jobUpdates = append(jobUpdates, values)
				return nil
			})

			registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
				t.Fatal("registrar must not be called when Validate fails")
				return nil, nil, false, nil
			}
			_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", tc.result, registrar, tc.leaveBuilt)
			require.ErrorIs(t, err, ErrRemoteBuildResultRejected)
			require.Contains(t, err.Error(), "missing required field")
			require.Equal(t, 1, abandonCalls)
			require.Len(t, jobUpdates, 1)
			require.Equal(t, JobStatusFailed, jobUpdates[0]["status"])
		})
	}
}

func TestPrepareAfterRemoteBuildAbandonsOnNonRetryableRegisterFailure(t *testing.T) {
	var updates []map[string]any
	patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	abandonCalls := 0
	patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
	patches.ApplyFunc(updateTemplateImageJob, func(context.Context, string, map[string]any) error { return nil })

	result := validRemoteBuildResultForCallbackTest(t)
	registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
		return nil, nil, false, errors.New("registration failed for good")
	}
	_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result, registrar, false)
	require.Error(t, err)
	require.Equal(t, 1, abandonCalls)
}

// A register failure TC retries (the live callback answers 500 and keeps its
// build lock) must keep the build's objects: the retry registers them.
func TestPrepareAfterRemoteBuildKeepsObjectsOnRetriedRegisterFailure(t *testing.T) {
	var updates []map[string]any
	patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	abandonCalls := 0
	patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
	patches.ApplyFunc(updateTemplateImageJob, func(context.Context, string, map[string]any) error { return nil })

	result := validRemoteBuildResultForCallbackTest(t)
	registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
		return nil, nil, false, errors.New("lock contention")
	}
	_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result, registrar, true)
	require.Error(t, err)
	require.Zero(t, abandonCalls)

	_, err = prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result,
		func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
			return nil, nil, false, fmt.Errorf("%w: busy", errArtifactRegisterRetryable)
		}, false)
	require.Error(t, err)
	require.Zero(t, abandonCalls, "a retryable register error defers to the next reconcile pass")
}

func TestPrepareAfterRemoteBuildAbandonsOnAdoptedDifferentArtifactID(t *testing.T) {
	var updates []map[string]any
	patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	abandonCalls := 0
	patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
	patches.ApplyFunc(claimTemplateImageJobDistribution, func(context.Context, string, map[string]any) (bool, error) { return true, nil })

	result := validRemoteBuildResultForCallbackTest(t)
	winnerID := "art-winner-different"
	registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
		return &models.RootfsArtifact{ArtifactID: winnerID, TemplateSpecFingerprint: result.TemplateSpecFingerprint, Status: ArtifactStatusReady},
			&sandboxtypes.CreateCubeSandboxReq{}, true, nil
	}
	_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result, registrar, true)
	require.NoError(t, err)
	require.Equal(t, 1, abandonCalls, "adopting a peer's different artifact must abandon this build's own objects")
}

func TestPrepareAfterRemoteBuildNoAbandonOnSuccess(t *testing.T) {
	var updates []map[string]any
	patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	abandonCalls := 0
	patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
	patches.ApplyFunc(claimTemplateImageJobDistribution, func(context.Context, string, map[string]any) (bool, error) { return true, nil })

	result := validRemoteBuildResultForCallbackTest(t)
	registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
		return &models.RootfsArtifact{ArtifactID: result.ArtifactID, TemplateSpecFingerprint: result.TemplateSpecFingerprint, Status: ArtifactStatusReady},
			&sandboxtypes.CreateCubeSandboxReq{}, false, nil
	}
	_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result, registrar, true)
	require.NoError(t, err)
	require.Zero(t, abandonCalls)
}
