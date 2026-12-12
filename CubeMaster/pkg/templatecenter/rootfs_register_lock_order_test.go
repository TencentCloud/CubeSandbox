// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

// twoLayerManifest builds a manifest with two layers so the key ordering
// between a reused layer and a fresh one can be controlled by diffID: blob
// keys are "layer/<converter>/<diffID>", so a lexically smaller diffID sorts
// first among layers (independent of role, since both share the "layer/"
// prefix).
func twoLayerManifest(t *testing.T, artifactID string, metaSHA, diff0, sha0, diff1, sha1, injectSHA string) *rootfsmanifest.Manifest {
	t.Helper()
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, metaSHA)
	require.NoError(t, err)
	layer0Key, err := rootfsmanifest.LayerObjectKey(rootfsmanifest.ConverterID(), diff0, sha0)
	require.NoError(t, err)
	layer1Key, err := rootfsmanifest.LayerObjectKey(rootfsmanifest.ConverterID(), diff1, sha1)
	require.NoError(t, err)
	injectKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleInject, injectSHA)
	require.NoError(t, err)
	m, err := rootfsmanifest.New(rootfsmanifest.ConverterID(),
		rootfsmanifest.Blob{SHA256: metaSHA, Size: 4096, CompressedSize: 1, ObjectKey: metaKey},
		[]rootfsmanifest.Blob{
			{DiffID: diff0, SHA256: sha0, Size: 4096, CompressedSize: 1, ObjectKey: layer0Key},
			{DiffID: diff1, SHA256: sha1, Size: 4096, CompressedSize: 1, ObjectKey: layer1Key},
		},
		rootfsmanifest.Blob{SHA256: injectSHA, Size: 4096, CompressedSize: 1, ObjectKey: injectKey})
	require.NoError(t, err)
	return m
}

// recordRootfsArtifactBlobsTx locks blob rows one key at a time in ascending
// order. This proves a reused row that sorts strictly before a later fresh
// row (diff0 < diff1 lexically, so layer0 is processed first in the loop)
// still registers correctly: the reused row is only locked and verified
// (never inserted), and the fresh row after it is still inserted and linked.
func TestRecordRootfsArtifactBlobsTxHandlesReusedKeyBeforeFreshKey(t *testing.T) {
	db := newRootfsRegisterTestDB(t)
	const artifactID = "art-reused-before-fresh"
	diff0, sha0 := sha64('0'), sha64('1') // smallest hex digits: sorts first among the two layers
	diff1, sha1 := sha64('e'), sha64('f')
	m := twoLayerManifest(t, artifactID, sha64('a'), diff0, sha0, diff1, sha1, sha64('9'))

	layer0Key := LayerBlobKey(m.ConverterID, diff0)
	layer1Key := LayerBlobKey(m.ConverterID, diff1)
	require.True(t, layer0Key < layer1Key, "test setup: layer0's key must sort before layer1's")

	layer0ObjectKey, err := rootfsmanifest.LayerObjectKey(m.ConverterID, diff0, sha0)
	require.NoError(t, err)
	require.NoError(t, db.Create(&models.RootfsBlob{
		BlobKey: layer0Key, Role: "layer", ConverterID: m.ConverterID, DiffID: diff0,
		SHA256: sha0, SizeBytes: 4096, CompressedSizeBytes: 1, ObjectKey: layer0ObjectKey,
		Status: RootfsBlobStatusAvailable,
	}).Error)

	err = db.Transaction(func(tx *gorm.DB) error {
		return recordRootfsArtifactBlobsTx(tx, artifactID, m, []string{diff0}, time.Now())
	})
	require.NoError(t, err)

	require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, layer0Key).Status, "reused row untouched")
	fresh := getRootfsBlobRow(t, db, layer1Key)
	require.Equal(t, RootfsBlobStatusAvailable, fresh.Status)
	require.Equal(t, sha1, fresh.SHA256, "fresh row after the reused one must still be inserted correctly")

	var links []models.RootfsArtifactBlob
	require.NoError(t, db.Where("artifact_id = ?", artifactID).Order("blob_index ASC").Find(&links).Error)
	require.Len(t, links, 4, "meta + 2 layers + inject")
}

// recordRootfsBlobKeys records, in statement order, every blob key bound into
// a statement on the rootfs blob table. Blob keys are the only bound values
// that start with "inject/", "layer/" or "meta/"; object keys start with
// "erofs/" and diff ids with "sha256:".
func recordRootfsBlobKeys(t *testing.T, db *gorm.DB) *[]string {
	t.Helper()
	var keys []string
	var collect func(v any)
	collect = func(v any) {
		switch x := v.(type) {
		case string:
			if strings.HasPrefix(x, "inject/") || strings.HasPrefix(x, "layer/") || strings.HasPrefix(x, "meta/") {
				keys = append(keys, x)
			}
		case []string:
			for _, item := range x {
				collect(item)
			}
		case []any:
			for _, item := range x {
				collect(item)
			}
		}
	}
	record := func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != constants.RootfsBlobTableName {
			return
		}
		for _, v := range tx.Statement.Vars {
			collect(v)
		}
	}
	cb := db.Callback()
	require.NoError(t, cb.Create().After("gorm:create").Register("test:rootfs_blob_keys_create", record))
	require.NoError(t, cb.Query().After("gorm:query").Register("test:rootfs_blob_keys_query", record))
	require.NoError(t, cb.Update().After("gorm:update").Register("test:rootfs_blob_keys_update", record))
	require.NoError(t, cb.Delete().After("gorm:delete").Register("test:rootfs_blob_keys_delete", record))
	require.NoError(t, cb.Raw().After("gorm:raw").Register("test:rootfs_blob_keys_raw", record))
	return &keys
}

// recordRootfsArtifactBlobsTx must take its blob row locks in the order lease
// and release take theirs: ascending blob key, one key at a time. Every
// statement it runs on the blob table is recorded, and the blob keys they
// carry must never go backwards. Inserting every uploaded blob first and
// locking all blobs afterwards revisits the smallest key after the largest
// and fails this test. The manifest mixes uploaded and reused layers on both
// sides of each other, with the meta and inject blobs at either end of the
// key range.
func TestRecordRootfsArtifactBlobsTxTouchesBlobRowsInAscendingKeyOrder(t *testing.T) {
	db := newRootfsRegisterTestDB(t)
	const artifactID = "art-lock-order"
	conv := rootfsmanifest.ConverterID()
	type layer struct {
		diff, sha string
		reused    bool
		pending   bool
	}
	layers := []layer{
		{diff: sha64('9'), sha: sha64('a'), reused: true, pending: true},
		{diff: sha64('e'), sha: sha64('b')},
		{diff: sha64('0'), sha: sha64('c'), reused: true},
		{diff: sha64('5'), sha: sha64('d')},
	}
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, sha64('1'))
	require.NoError(t, err)
	injectKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleInject, sha64('2'))
	require.NoError(t, err)
	var blobs []rootfsmanifest.Blob
	var reusedDiffs []string
	wantKeys := map[string]bool{MetaBlobKey(artifactID): true, InjectBlobKey(artifactID): true}
	pendingAt := time.Now().Add(-time.Hour)
	for _, l := range layers {
		objectKey, err := rootfsmanifest.LayerObjectKey(conv, l.diff, l.sha)
		require.NoError(t, err)
		blobs = append(blobs, rootfsmanifest.Blob{DiffID: l.diff, SHA256: l.sha, Size: 4096, CompressedSize: 1, ObjectKey: objectKey})
		wantKeys[LayerBlobKey(conv, l.diff)] = true
		if !l.reused {
			continue
		}
		reusedDiffs = append(reusedDiffs, l.diff)
		row := models.RootfsBlob{
			BlobKey: LayerBlobKey(conv, l.diff), Role: "layer", ConverterID: conv, DiffID: l.diff,
			SHA256: l.sha, SizeBytes: 4096, CompressedSizeBytes: 1, ObjectKey: objectKey,
			Status: RootfsBlobStatusAvailable,
		}
		if l.pending {
			row.Status, row.DeletePendingAt = RootfsBlobStatusDeletePending, &pendingAt
		}
		require.NoError(t, db.Create(&row).Error)
	}
	m, err := rootfsmanifest.New(conv,
		rootfsmanifest.Blob{SHA256: sha64('1'), Size: 4096, CompressedSize: 1, ObjectKey: metaKey},
		blobs,
		rootfsmanifest.Blob{SHA256: sha64('2'), Size: 4096, CompressedSize: 1, ObjectKey: injectKey})
	require.NoError(t, err)

	keys := recordRootfsBlobKeys(t, db)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return recordRootfsArtifactBlobsTx(tx, artifactID, m, reusedDiffs, time.Now())
	}))

	require.NotEmpty(t, *keys)
	seen := map[string]bool{}
	for i, k := range *keys {
		seen[k] = true
		if i > 0 {
			require.GreaterOrEqual(t, k, (*keys)[i-1],
				"blob key order went backwards at statement value %d: %v", i, *keys)
		}
	}
	require.Equal(t, wantKeys, seen, "every blob of the artifact must be locked")

	for k := range wantKeys {
		require.Equal(t, RootfsBlobStatusAvailable, getRootfsBlobRow(t, db, k).Status, k)
	}
	var links int64
	require.NoError(t, db.Model(&models.RootfsArtifactBlob{}).Where("artifact_id = ?", artifactID).Count(&links).Error)
	require.EqualValues(t, len(layers)+2, links)
}

// registerRemoteBuiltArtifactOnSession must classify a MySQL deadlock
// (1213), a MySQL lock-wait timeout (1205), or the PostgreSQL equivalents
// (40P01, 55P03) surfaced from the claim/finalize step as
// errArtifactRegisterRetryable, so the caller defers instead of failing the
// build. finalizeRemoteArtifact is stubbed to inject each error without
// needing a real deadlock.
func TestRegisterRemoteBuiltArtifactOnSessionClassifiesDeadlocksAsRetryable(t *testing.T) {
	cases := map[string]error{
		"mysql deadlock":              &mysql.MySQLError{Number: 1213, Message: "Deadlock found"},
		"mysql lock wait timeout":     &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"},
		"postgres deadlock_detected":  &pgconn.PgError{Code: "40P01", Message: "deadlock detected"},
		"postgres lock_not_available": &pgconn.PgError{Code: "55P03", Message: "lock not available"},
	}
	for name, driverErr := range cases {
		t.Run(name, func(t *testing.T) {
			db := newRootfsRegisterTestDB(t)
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(finalizeRemoteArtifact, func(context.Context, *models.RootfsArtifact, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult, DockerImageConfig) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, error) {
				return nil, nil, driverErr
			})

			const artifactID = "art-deadlock-classify"
			req := &sandboxtypes.CreateTemplateFromImageReq{
				Request: &sandboxtypes.Request{RequestID: "req-" + artifactID}, TemplateID: "tpl-" + artifactID,
			}
			result := &RemoteBuildResult{ArtifactID: artifactID, TemplateSpecFingerprint: "fp-" + artifactID, RootfsFormat: RootfsFormatEROFS}
			_, _, _, err := registerRemoteBuiltArtifactOnSession(context.Background(), db, req, result, DockerImageConfig{})
			require.ErrorIs(t, err, errArtifactRegisterRetryable)
		})
	}
}

// The reconcile path (leaveBuiltOnRegisterError=false) must still defer, not
// fail, when the register error is classified as retryable: the job stays
// BUILT for the next reconcile pass, and no blob is abandoned.
func TestPrepareAfterRemoteBuildOnDeadlockLeavesJobBuiltOnReconcilePath(t *testing.T) {
	var updates []map[string]any
	patchRemoteBuildPrepareDependencies(t, &updates, JobStatusBuilt, JobPhaseReady)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	abandonCalls := 0
	patches.ApplyFunc(abandonUnregisteredRootfsBlobs, func(context.Context, *RemoteBuildResult) { abandonCalls++ })
	patches.ApplyFunc(updateTemplateImageJob, func(context.Context, string, map[string]any) error {
		t.Fatal("a retryable register error must not update the job status")
		return nil
	})

	result := validRemoteBuildResultForCallbackTest(t)
	registrar := func(context.Context, *sandboxtypes.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *sandboxtypes.CreateCubeSandboxReq, bool, error) {
		return nil, nil, false, errors.Join(errArtifactRegisterRetryable, &mysql.MySQLError{Number: 1213, Message: "Deadlock found"})
	}
	_, err := prepareTemplateImageJobAfterRemoteBuild(context.Background(), "job-1", result, registrar, false)
	require.Error(t, err)
	require.ErrorIs(t, err, errArtifactRegisterRetryable)
	require.Zero(t, abandonCalls)
}
