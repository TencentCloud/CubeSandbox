// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// errRootfsBlobUnavailable fails the registration of an EROFS artifact when
// one of its blobs cannot be relied on: the blob GC is deleting it, or a
// layer the build reused no longer has a row. The object may be gone, so the
// artifact must not become READY; the build has to run again.
var errRootfsBlobUnavailable = errors.New("rootfs blob unavailable")

// finalizeRemoteEROFSArtifact is finalizeRemoteArtifact for a layered EROFS
// artifact. The row gets the manifest, its digest, Ext4SizeBytes set to the
// composite size and Ext4SHA256 set to the layout digest (never a file
// hash), and no ext4 path, URL or object key. In one transaction it locks
// the artifact row, makes it READY only while it is still BUILDING, and
// records and links every blob (recordRootfsArtifactBlobsTx).
func finalizeRemoteEROFSArtifact(
	ctx context.Context,
	record *models.RootfsArtifact,
	req *types.CreateTemplateFromImageReq,
	result *RemoteBuildResult,
	imageCfg DockerImageConfig,
) (*models.RootfsArtifact, *types.CreateCubeSandboxReq, error) {
	m, err := result.rootfsManifest()
	if err != nil {
		return nil, nil, err
	}
	canonical, err := m.Marshal()
	if err != nil {
		return nil, nil, err
	}
	manifestDigest, err := m.Digest()
	if err != nil {
		return nil, nil, err
	}
	layoutDigest, err := m.CompositeDigest()
	if err != nil {
		return nil, nil, err
	}
	record.SourceImageDigest = result.SourceImageDigest
	record.MasterNodeIP = result.MasterNodeIP
	record.Ext4Path = ""
	record.Ext4SHA256 = layoutDigest
	record.Ext4SizeBytes = m.CompositeSize
	record.ImageConfigJSON = result.ImageConfigJSON
	record.DownloadToken = uuid.New().String()
	record.ArtifactURL = ""
	record.StorageBackend = result.StorageBackend
	record.ObjectKey = ""
	record.Status = ArtifactStatusReady
	record.GCDeadline = time.Now().Add(defaultTemplateArtifactTTL).Unix()
	record.CubeEgressCABaked = result.CubeEgressCABaked
	record.CubeEgressCAFingerprint = result.CubeEgressCAFingerprint
	record.CubeEgressCATargetsWritten = result.CubeEgressCATargets
	record.RootfsFormat = RootfsFormatEROFS
	record.RootfsManifest = string(canonical)
	record.RootfsManifestDigest = manifestDigest

	generatedReq, err := generateTemplateCreateRequest(ctx, withResolvedTemplateUser(req, result.ResolvedUser), record, imageCfg, record.MasterNodeIP)
	if err != nil {
		return nil, nil, fmt.Errorf("generate template create request: %w", err)
	}
	reqPayload, err := json.Marshal(generatedReq)
	if err != nil {
		return nil, nil, err
	}
	record.GeneratedRequestJSON = string(reqPayload)

	now := time.Now()
	finalized := false
	err = store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []models.RootfsArtifact
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Unscoped().
			Table(constants.RootfsArtifactTableName).
			Where("artifact_id = ?", record.ArtifactID).Limit(1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 || rows[0].Status != ArtifactStatusBuilding {
			return nil
		}
		if err := tx.Table(constants.RootfsArtifactTableName).
			Where("artifact_id = ? AND status = ?", record.ArtifactID, ArtifactStatusBuilding).
			Updates(map[string]any{
				"source_image_digest":            record.SourceImageDigest,
				"master_node_ip":                 record.MasterNodeIP,
				"ext4_path":                      record.Ext4Path,
				"ext4_sha256":                    record.Ext4SHA256,
				"ext4_size_bytes":                record.Ext4SizeBytes,
				"image_config_json":              record.ImageConfigJSON,
				"generated_request_json":         record.GeneratedRequestJSON,
				"download_token":                 record.DownloadToken,
				"artifact_url":                   record.ArtifactURL,
				"storage_backend":                record.StorageBackend,
				"object_key":                     record.ObjectKey,
				"status":                         record.Status,
				"gc_deadline":                    record.GCDeadline,
				"last_error":                     "",
				"cube_egress_ca_baked":           record.CubeEgressCABaked,
				"cube_egress_ca_fingerprint":     record.CubeEgressCAFingerprint,
				"cube_egress_ca_targets_written": record.CubeEgressCATargetsWritten,
				"rootfs_format":                  record.RootfsFormat,
				"rootfs_manifest":                record.RootfsManifest,
				"rootfs_manifest_digest":         record.RootfsManifestDigest,
				"updated_at":                     now,
			}).Error; err != nil {
			return err
		}
		if err := recordRootfsArtifactBlobsTx(tx, record.ArtifactID, m, result.ReusedDiffIDs, now); err != nil {
			return err
		}
		finalized = true
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if !finalized {
		return nil, nil, errArtifactFinalizeLostCAS
	}
	latest, err := getRootfsArtifactByID(ctx, record.ArtifactID)
	if err != nil {
		return nil, nil, err
	}
	return latest, generatedReq, nil
}

// recordRootfsArtifactBlobsTx records every blob of an EROFS artifact and
// links them to it in composite order, inside the caller's transaction, which
// must already hold the artifact row lock. Blob rows are then locked one by
// one in ascending key order, the order lease, release and the GC use too.
//
//   - Every object key must be the key the blob's role, ids and sha256
//     dictate, so an object is owned by exactly one blob row.
//   - A layer the build uploaded is inserted unless a row exists; a layer it
//     reused (reusedDiffIDs) must still have its row.
//   - A layer row that exists must describe the same object; meta and inject
//     belong to this artifact and are overwritten by a rebuild.
//   - A DELETING blob fails the registration (the object may already be gone);
//     a DELETE_PENDING one becomes AVAILABLE again.
//
// Recording the same artifact again replaces its links.
func recordRootfsArtifactBlobsTx(tx *gorm.DB, artifactID string, m *rootfsmanifest.Manifest, reusedDiffIDs []string, now time.Time) error {
	reused := make(map[string]bool, len(reusedDiffIDs))
	for _, d := range reusedDiffIDs {
		reused[LayerBlobKey(m.ConverterID, strings.TrimSpace(d))] = true
	}
	extents := m.Extents()
	want := make(map[string]models.RootfsBlob, len(extents))
	links := make([]models.RootfsArtifactBlob, 0, len(extents))
	for i, e := range extents {
		wantKey, err := expectedRootfsObjectKey(artifactID, m.ConverterID, e.Role, e.Blob)
		if err != nil {
			return fmt.Errorf("rootfs blob %s[%d] of artifact %s: %w", e.Role, e.Index, artifactID, err)
		}
		if e.Blob.ObjectKey != wantKey {
			return fmt.Errorf("rootfs blob %s[%d] of artifact %s is stored at %q, want %q",
				e.Role, e.Index, artifactID, e.Blob.ObjectKey, wantKey)
		}
		key := rootfsBlobKey(artifactID, m.ConverterID, e.Role, e.Blob.DiffID)
		want[key] = models.RootfsBlob{
			BlobKey: key, Role: string(e.Role), ConverterID: m.ConverterID, DiffID: e.Blob.DiffID,
			SHA256: e.Blob.SHA256, SizeBytes: e.Blob.Size, CompressedSizeBytes: e.Blob.CompressedSize,
			ObjectKey: e.Blob.ObjectKey, Status: RootfsBlobStatusAvailable,
		}
		links = append(links, models.RootfsArtifactBlob{ArtifactID: artifactID, BlobIndex: i, Role: string(e.Role), BlobKey: key})
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// One key at a time, in ascending order, so this transaction takes its
	// blob row locks in exactly the order lease and release take theirs. A
	// batch insert first and a locking read after would lock every uploaded
	// blob before any reused one: on MySQL the conflict clause of the insert
	// (ON DUPLICATE KEY UPDATE) locks the existing rows it hits.
	byKey := make(map[string]models.RootfsBlob, len(keys))
	for _, k := range keys {
		if !reused[k] {
			row := want[k]
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "blob_key"}}, DoNothing: true}).
				Create(&row).Error; err != nil {
				return fmt.Errorf("record rootfs blob %s of artifact %s: %w", k, artifactID, err)
			}
		}
		var rows []models.RootfsBlob
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("blob_key = ?", k).
			Limit(1).Find(&rows).Error; err != nil {
			return fmt.Errorf("lock rootfs blob %s of artifact %s: %w", k, artifactID, err)
		}
		if len(rows) > 0 {
			byKey[k] = rows[0]
		}
	}
	for _, k := range keys {
		row := want[k]
		existing, ok := byKey[k]
		switch {
		case !ok && reused[k]:
			return fmt.Errorf("%w: layer blob %s the build reused has been deleted; build the template again", errRootfsBlobUnavailable, k)
		case !ok:
			return fmt.Errorf("rootfs blob %s of artifact %s was not recorded", k, artifactID)
		case existing.Status == RootfsBlobStatusDeleting:
			return fmt.Errorf("%w: the blob GC is deleting rootfs blob %s; build the template again", errRootfsBlobUnavailable, k)
		}
		updates := map[string]any{}
		if existing.SHA256 != row.SHA256 || existing.SizeBytes != row.SizeBytes ||
			existing.CompressedSizeBytes != row.CompressedSizeBytes || existing.ObjectKey != row.ObjectKey {
			if row.Role == string(rootfsmanifest.RoleLayer) {
				return fmt.Errorf("rootfs blob %s is recorded as %s (%d bytes, %d stored at %s) but artifact %s reports %s (%d bytes, %d stored at %s)",
					k, existing.SHA256, existing.SizeBytes, existing.CompressedSizeBytes, existing.ObjectKey,
					artifactID, row.SHA256, row.SizeBytes, row.CompressedSizeBytes, row.ObjectKey)
			}
			updates["sha256"], updates["size_bytes"] = row.SHA256, row.SizeBytes
			updates["compressed_size_bytes"], updates["object_key"] = row.CompressedSizeBytes, row.ObjectKey
		}
		if existing.Status != RootfsBlobStatusAvailable || existing.DeletePendingAt != nil {
			updates["status"], updates["delete_pending_at"], updates["delete_attempts"] = RootfsBlobStatusAvailable, nil, 0
		}
		if len(updates) > 0 {
			updates["updated_at"] = now
			if err := tx.Model(&models.RootfsBlob{}).Where("id = ?", existing.ID).Updates(updates).Error; err != nil {
				return fmt.Errorf("update rootfs blob %s: %w", k, err)
			}
		}
	}
	if err := tx.Where("artifact_id = ?", artifactID).Delete(&models.RootfsArtifactBlob{}).Error; err != nil {
		return fmt.Errorf("clear blob links of artifact %s: %w", artifactID, err)
	}
	if err := tx.Create(&links).Error; err != nil {
		return fmt.Errorf("link blobs to artifact %s: %w", artifactID, err)
	}
	return nil
}

// abandonUnregisteredRootfsBlobs hands the objects an EROFS build stored for
// result.ArtifactID to the blob GC when that artifact will not be registered
// (the registration failed for good, or a peer's artifact was adopted). The
// layers the build reused are not its objects and are skipped; blobs that
// already have rows are left alone by AbandonRootfsBlobs.
func abandonUnregisteredRootfsBlobs(ctx context.Context, result *RemoteBuildResult) {
	if result == nil || !result.isEROFS() || !isReady() {
		return
	}
	logger := log.G(ctx).WithFields(map[string]any{"artifact_id": result.ArtifactID})
	m, err := result.rootfsManifest()
	if err != nil {
		logger.Warnf("abandon rootfs blobs of unregistered build: %v", err)
		return
	}
	reused := make(map[string]bool, len(result.ReusedDiffIDs))
	for _, d := range result.ReusedDiffIDs {
		reused[strings.TrimSpace(d)] = true
	}
	blobs := make([]AbandonedRootfsBlob, 0, len(m.Layers)+2)
	for _, e := range m.Extents() {
		if e.Role == rootfsmanifest.RoleLayer && reused[e.Blob.DiffID] {
			continue
		}
		blobs = append(blobs, AbandonedRootfsBlob{Role: e.Role, Blob: e.Blob})
	}
	for start := 0; start < len(blobs); start += MaxRootfsBlobBatch {
		end := min(start+MaxRootfsBlobBatch, len(blobs))
		if err := AbandonRootfsBlobs(ctx, store.db, result.ArtifactID, m.ConverterID, blobs[start:end], time.Now()); err != nil {
			logger.Warnf("abandon rootfs blobs of unregistered build: %v", err)
			return
		}
	}
	logger.Infof("handed %d rootfs blob(s) of the unregistered build to the blob GC", len(blobs))
}
