// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

// retryOnRegisterContention runs fn, retrying it while it returns an error
// classified as errArtifactRegisterRetryable. Two concurrent registrations
// sharing a row can hit a genuine transient deadlock or lock-wait timeout
// (MySQL 1213/1205, the gap-lock cost of INSERT ... ON DUPLICATE KEY on a
// not-yet-existing unique key under concurrent inserts, or the PostgreSQL
// equivalents): that is exactly what registerRemoteBuiltArtifactOnSession
// classifies as retryable, and the real caller (CubeTemplateCenter) is
// expected to retry it the same way.
func retryOnRegisterContention(fn func() error) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = fn()
		if err == nil || !errors.Is(err, errArtifactRegisterRetryable) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

func TestFinalizeRemoteEROFSArtifactMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testFinalizeRemoteEROFSArtifactOnRealSchema(t, db)
}

func TestFinalizeRemoteEROFSArtifactPostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testFinalizeRemoteEROFSArtifactOnRealSchema(t, db)
}

// testFinalizeRemoteEROFSArtifactOnRealSchema registers two artifacts that
// share one layer blob through two concurrent calls to
// registerRemoteBuiltArtifactOnSession against the real migrated schema, on
// both dialects: the shared layer ends up with exactly one row, and both
// artifacts finalize with their own meta/inject plus the shared layer link.
// Each call retries on a transient deadlock/lock-wait classification, the
// same way CubeTemplateCenter is expected to retry a 500 from the live
// callback.
func testFinalizeRemoteEROFSArtifactOnRealSchema(t *testing.T, db *gorm.DB) {
	oldStoreDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldStoreDB })

	sharedLayerDiff := sha64('a')
	sharedLayerSHA := sha64('b')

	buildOne := func(artifactID, metaSHA, injectSHA string) error {
		metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, metaSHA)
		if err != nil {
			return err
		}
		layerKey, err := rootfsmanifest.LayerObjectKey(rootfsmanifest.ConverterID(), sharedLayerDiff, sharedLayerSHA)
		if err != nil {
			return err
		}
		injectKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleInject, injectSHA)
		if err != nil {
			return err
		}
		m, err := rootfsmanifest.New(rootfsmanifest.ConverterID(),
			rootfsmanifest.Blob{SHA256: metaSHA, Size: 4096, CompressedSize: 1, ObjectKey: metaKey},
			[]rootfsmanifest.Blob{{DiffID: sharedLayerDiff, SHA256: sharedLayerSHA, Size: 4096, CompressedSize: 1, ObjectKey: layerKey}},
			rootfsmanifest.Blob{SHA256: injectSHA, Size: 4096, CompressedSize: 1, ObjectKey: injectKey},
		)
		if err != nil {
			return err
		}
		canonical, err := m.Marshal()
		if err != nil {
			return err
		}
		req := &sandboxtypes.CreateTemplateFromImageReq{
			Request:      &sandboxtypes.Request{RequestID: "req-" + artifactID},
			TemplateID:   "tpl-" + artifactID,
			InstanceType: "cubebox",
			RootfsFormat: RootfsFormatEROFS,
			ContainerOverrides: &sandboxtypes.ContainerOverrides{
				Resources: &sandboxtypes.Resource{Cpu: "1000m", Mem: "1024Mi"},
			},
		}
		result := &RemoteBuildResult{
			ArtifactID:              artifactID,
			TemplateSpecFingerprint: "fp-" + artifactID,
			RootfsFormat:            RootfsFormatEROFS,
			RootfsManifest:          string(canonical),
			MasterNodeIP:            "http://cube-master:8089",
			StorageBackend:          "fs",
			ImageConfigJSON:         `{}`,
		}
		return retryOnRegisterContention(func() error {
			_, _, _, err := registerRemoteBuiltArtifactOnSession(context.Background(), db, req, result, DockerImageConfig{})
			return err
		})
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = buildOne("art-concurrent-1", sha64('c'), sha64('d')) }()
	go func() { defer wg.Done(); errs[1] = buildOne("art-concurrent-2", sha64('e'), sha64('f')) }()
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	// The shared layer blob must exist exactly once, AVAILABLE.
	var layerRows []models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", LayerBlobKey(rootfsmanifest.ConverterID(), sharedLayerDiff)).Find(&layerRows).Error)
	require.Len(t, layerRows, 1, "the shared layer must have exactly one row despite two concurrent builds")
	require.Equal(t, RootfsBlobStatusAvailable, layerRows[0].Status)

	// Both artifacts must have finalized with their own meta/inject plus the
	// shared layer link.
	for _, artifactID := range []string{"art-concurrent-1", "art-concurrent-2"} {
		var artifact models.RootfsArtifact
		require.NoError(t, db.Where("artifact_id = ?", artifactID).First(&artifact).Error)
		require.Equal(t, ArtifactStatusReady, artifact.Status)
		var links []models.RootfsArtifactBlob
		require.NoError(t, db.Where("artifact_id = ?", artifactID).Find(&links).Error)
		require.Len(t, links, 3)
	}
}

func TestRootfsRegisterReusedBeforeFreshWithConcurrentLeaseMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	db := openMigratedMySQLGORM(t, env)
	testRootfsRegisterReusedBeforeFreshWithConcurrentLease(t, db)
}

func TestRootfsRegisterReusedBeforeFreshWithConcurrentLeasePostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	db := openMigratedPostgresGORM(t, env)
	testRootfsRegisterReusedBeforeFreshWithConcurrentLease(t, db)
}

// testRootfsRegisterReusedBeforeFreshWithConcurrentLease registers a second
// artifact that reuses an already-AVAILABLE layer blob whose key sorts
// before this artifact's own (fresh) meta/inject keys, while a concurrent
// LeaseRootfsLayerBlobs call locks that same layer row. Against the real
// migrated schema on both dialects: both operations must succeed, and the
// lease must observe the blob (not "missing") once it has landed.
func testRootfsRegisterReusedBeforeFreshWithConcurrentLease(t *testing.T, db *gorm.DB) {
	oldStoreDB := store.db
	store.db = db
	t.Cleanup(func() { store.db = oldStoreDB })

	reusedDiff := sha64('0')
	reusedSHA := sha64('1')
	const seedArtifactID = "art-reuse-seed"

	seedKey, err := rootfsmanifest.ArtifactObjectKey(seedArtifactID, rootfsmanifest.RoleMeta, sha64('2'))
	require.NoError(t, err)
	layerKey, err := rootfsmanifest.LayerObjectKey(rootfsmanifest.ConverterID(), reusedDiff, reusedSHA)
	require.NoError(t, err)
	seedInjectKey, err := rootfsmanifest.ArtifactObjectKey(seedArtifactID, rootfsmanifest.RoleInject, sha64('3'))
	require.NoError(t, err)
	seedManifest, err := rootfsmanifest.New(rootfsmanifest.ConverterID(),
		rootfsmanifest.Blob{SHA256: sha64('2'), Size: 4096, CompressedSize: 1, ObjectKey: seedKey},
		[]rootfsmanifest.Blob{{DiffID: reusedDiff, SHA256: reusedSHA, Size: 4096, CompressedSize: 1, ObjectKey: layerKey}},
		rootfsmanifest.Blob{SHA256: sha64('3'), Size: 4096, CompressedSize: 1, ObjectKey: seedInjectKey})
	require.NoError(t, err)
	seedCanonical, err := seedManifest.Marshal()
	require.NoError(t, err)
	seedReq := &sandboxtypes.CreateTemplateFromImageReq{
		Request:      &sandboxtypes.Request{RequestID: "req-" + seedArtifactID},
		TemplateID:   "tpl-" + seedArtifactID,
		InstanceType: "cubebox",
		RootfsFormat: RootfsFormatEROFS,
		ContainerOverrides: &sandboxtypes.ContainerOverrides{
			Resources: &sandboxtypes.Resource{Cpu: "1000m", Mem: "1024Mi"},
		},
	}
	seedResult := &RemoteBuildResult{
		ArtifactID:              seedArtifactID,
		TemplateSpecFingerprint: "fp-" + seedArtifactID,
		RootfsFormat:            RootfsFormatEROFS,
		RootfsManifest:          string(seedCanonical),
		MasterNodeIP:            "http://cube-master:8089",
		StorageBackend:          "fs",
		ImageConfigJSON:         `{}`,
	}
	require.NoError(t, retryOnRegisterContention(func() error {
		_, _, _, err := registerRemoteBuiltArtifactOnSession(context.Background(), db, seedReq, seedResult, DockerImageConfig{})
		return err
	}))

	const reuserArtifactID = "art-reuse-consumer"
	reuserMetaKey, err := rootfsmanifest.ArtifactObjectKey(reuserArtifactID, rootfsmanifest.RoleMeta, sha64('4'))
	require.NoError(t, err)
	reuserInjectKey, err := rootfsmanifest.ArtifactObjectKey(reuserArtifactID, rootfsmanifest.RoleInject, sha64('5'))
	require.NoError(t, err)
	// layer/... sorts before meta/... lexically ('l' < 'm'), so the reused
	// key is locked before the fresh meta key is inserted.
	reuserManifest, err := rootfsmanifest.New(rootfsmanifest.ConverterID(),
		rootfsmanifest.Blob{SHA256: sha64('4'), Size: 4096, CompressedSize: 1, ObjectKey: reuserMetaKey},
		[]rootfsmanifest.Blob{{DiffID: reusedDiff, SHA256: reusedSHA, Size: 4096, CompressedSize: 1, ObjectKey: layerKey}},
		rootfsmanifest.Blob{SHA256: sha64('5'), Size: 4096, CompressedSize: 1, ObjectKey: reuserInjectKey})
	require.NoError(t, err)
	reuserCanonical, err := reuserManifest.Marshal()
	require.NoError(t, err)
	reuserReq := &sandboxtypes.CreateTemplateFromImageReq{
		Request:      &sandboxtypes.Request{RequestID: "req-" + reuserArtifactID},
		TemplateID:   "tpl-" + reuserArtifactID,
		InstanceType: "cubebox",
		RootfsFormat: RootfsFormatEROFS,
		ContainerOverrides: &sandboxtypes.ContainerOverrides{
			Resources: &sandboxtypes.Resource{Cpu: "1000m", Mem: "1024Mi"},
		},
	}
	reuserResult := &RemoteBuildResult{
		ArtifactID:              reuserArtifactID,
		TemplateSpecFingerprint: "fp-" + reuserArtifactID,
		RootfsFormat:            RootfsFormatEROFS,
		RootfsManifest:          string(reuserCanonical),
		ReusedDiffIDs:           []string{reusedDiff},
		MasterNodeIP:            "http://cube-master:8089",
		StorageBackend:          "fs",
		ImageConfigJSON:         `{}`,
	}

	var wg sync.WaitGroup
	var registerErr, leaseErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		registerErr = retryOnRegisterContention(func() error {
			_, _, _, err := registerRemoteBuiltArtifactOnSession(context.Background(), db, reuserReq, reuserResult, DockerImageConfig{})
			return err
		})
	}()
	go func() {
		defer wg.Done()
		for attempt := 0; attempt < 5; attempt++ {
			_, leaseErr = LeaseRootfsLayerBlobs(context.Background(), db, rootfsmanifest.ConverterID(), []string{reusedDiff}, time.Minute, time.Now())
			if leaseErr == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	wg.Wait()
	require.NoError(t, registerErr)
	require.NoError(t, leaseErr)

	var layerRows []models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", LayerBlobKey(rootfsmanifest.ConverterID(), reusedDiff)).Find(&layerRows).Error)
	require.Len(t, layerRows, 1)
	require.Equal(t, RootfsBlobStatusAvailable, layerRows[0].Status)

	var artifact models.RootfsArtifact
	require.NoError(t, db.Where("artifact_id = ?", reuserArtifactID).First(&artifact).Error)
	require.Equal(t, ArtifactStatusReady, artifact.Status)
}
