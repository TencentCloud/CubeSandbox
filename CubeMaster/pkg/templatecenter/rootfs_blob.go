// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Rootfs formats of an artifact row. Rows written before the column existed
// read as ext4 (the column defaults to it).
const (
	RootfsFormatExt4  = "ext4"
	RootfsFormatEROFS = "erofs"
)

// Rootfs blob statuses.
//
//	AVAILABLE       at least one artifact links the blob, or a build holds a
//	                lease on it while it registers the artifact that will.
//	DELETE_PENDING  no artifact links it since delete_pending_at. A lease
//	                revives it; after the grace period the blob GC deletes it.
//	DELETING        the blob GC committed to deleting the object. Nothing may
//	                lease or link it; the row goes once the object is gone.
const (
	RootfsBlobStatusAvailable     = "AVAILABLE"
	RootfsBlobStatusDeletePending = "DELETE_PENDING"
	RootfsBlobStatusDeleting      = "DELETING"
)

// LayerBlobKey names the layer blob converterID converted from diffID. Every
// artifact with that layer and converter shares it.
func LayerBlobKey(converterID, diffID string) string {
	return "layer/" + converterID + "/" + diffID
}

// MetaBlobKey names the meta blob of an artifact.
func MetaBlobKey(artifactID string) string { return "meta/" + artifactID }

// InjectBlobKey names the inject blob of an artifact.
func InjectBlobKey(artifactID string) string { return "inject/" + artifactID }

// rootfsBlobKey names the blob of artifactID that plays role: meta and inject
// belong to the artifact, a layer blob to its layer and converter.
func rootfsBlobKey(artifactID, converterID string, role rootfsmanifest.Role, diffID string) string {
	switch role {
	case rootfsmanifest.RoleMeta:
		return MetaBlobKey(artifactID)
	case rootfsmanifest.RoleInject:
		return InjectBlobKey(artifactID)
	default:
		return LayerBlobKey(converterID, diffID)
	}
}

// expectedRootfsObjectKey returns the only object key a blob of artifactID
// that plays role may be stored under. Accepting nothing else keeps every
// object owned by exactly one blob row, so deleting a blob can never delete
// an object another blob still describes.
func expectedRootfsObjectKey(artifactID, converterID string, role rootfsmanifest.Role, b rootfsmanifest.Blob) (string, error) {
	if role == rootfsmanifest.RoleLayer {
		return rootfsmanifest.LayerObjectKey(converterID, b.DiffID, b.SHA256)
	}
	return rootfsmanifest.ArtifactObjectKey(artifactID, role, b.SHA256)
}

// Lease time bounds for LeaseRootfsLayerBlobs, and the most blobs one lease
// or abandon request may name.
const (
	DefaultRootfsBlobLeaseTTL = 2 * time.Hour
	MaxRootfsBlobLeaseTTL     = 24 * time.Hour
	MaxRootfsBlobBatch        = 512
)

// Lease outcomes for one requested layer.
const (
	// RootfsBlobLeaseAvailable: the blob is stored and now held for the
	// caller until LeaseUntil.
	RootfsBlobLeaseAvailable = "available"
	// RootfsBlobLeaseMissing: no blob is recorded; the caller converts and
	// uploads the layer.
	RootfsBlobLeaseMissing = "missing"
	// RootfsBlobLeaseDeleting: the blob GC is deleting the object. The caller
	// must not reuse the blob nor upload to its key until the row is gone.
	RootfsBlobLeaseDeleting = "deleting"
)

// ErrInvalidRootfsBlobRequest reports a malformed lease or abandon request.
var ErrInvalidRootfsBlobRequest = errors.New("invalid rootfs blob request")

// RootfsBlobLease is the outcome of leasing one layer blob.
type RootfsBlobLease struct {
	DiffID string
	Status string
	// Revived reports that the blob was waiting for deletion and the lease
	// made it available again. A delete the GC reported as failed may still
	// have removed the object, so the caller should Stat it before reuse.
	Revived    bool
	Blob       rootfsmanifest.Blob
	LeaseUntil time.Time
}

// LeaseRootfsLayerBlobs looks up the layer blobs converterID converted from
// diffIDs and holds every stored one for ttl, so a build that skips
// converting those layers cannot lose them to the blob GC before it
// registers its artifact. A blob waiting for deletion is made available
// again. Repeating the call renews the lease; a lease never shortens.
//
// The rows are locked in key order, the order every other writer of blob
// rows uses, in one transaction.
func LeaseRootfsLayerBlobs(ctx context.Context, db *gorm.DB, converterID string, diffIDs []string, ttl time.Duration, now time.Time) ([]RootfsBlobLease, error) {
	converterID = strings.TrimSpace(converterID)
	if !rootfsmanifest.IsConverterID(converterID) {
		return nil, fmt.Errorf("%w: malformed converter id %q", ErrInvalidRootfsBlobRequest, converterID)
	}
	if len(diffIDs) == 0 || len(diffIDs) > MaxRootfsBlobBatch {
		return nil, fmt.Errorf("%w: between 1 and %d diff ids are required", ErrInvalidRootfsBlobRequest, MaxRootfsBlobBatch)
	}
	if ttl <= 0 {
		ttl = DefaultRootfsBlobLeaseTTL
	}
	if ttl > MaxRootfsBlobLeaseTTL {
		ttl = MaxRootfsBlobLeaseTTL
	}
	out := make([]RootfsBlobLease, len(diffIDs))
	keyOf := make(map[string]string, len(diffIDs))
	for i, d := range diffIDs {
		d = strings.TrimSpace(d)
		if !rootfsmanifest.IsDigest(d) {
			return nil, fmt.Errorf("%w: malformed diff id %q", ErrInvalidRootfsBlobRequest, d)
		}
		out[i] = RootfsBlobLease{DiffID: d, Status: RootfsBlobLeaseMissing}
		keyOf[d] = LayerBlobKey(converterID, d)
	}
	keys := make([]string, 0, len(keyOf))
	for _, k := range keyOf {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	leaseUntil := now.Add(ttl)
	byKey := map[string]models.RootfsBlob{}
	revived := map[string]bool{}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []models.RootfsBlob
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("blob_key IN ?", keys).Order("blob_key ASC").Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			updates := map[string]any{}
			switch row.Status {
			case RootfsBlobStatusDeleting:
				byKey[row.BlobKey] = row
				continue
			case RootfsBlobStatusDeletePending:
				updates["status"] = RootfsBlobStatusAvailable
				updates["delete_pending_at"] = nil
				updates["delete_attempts"] = 0
				revived[row.BlobKey] = true
				row.Status = RootfsBlobStatusAvailable
			case RootfsBlobStatusAvailable:
			default:
				return fmt.Errorf("rootfs blob %s has unknown status %q", row.BlobKey, row.Status)
			}
			if row.LeaseUntil == nil || row.LeaseUntil.Before(leaseUntil) {
				updates["lease_until"] = leaseUntil
				row.LeaseUntil = &leaseUntil
			}
			if len(updates) > 0 {
				if err := tx.Model(&models.RootfsBlob{}).Where("id = ?", row.ID).Updates(updates).Error; err != nil {
					return err
				}
			}
			byKey[row.BlobKey] = row
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("lease rootfs layer blobs of converter %s: %w", converterID, err)
	}
	for i := range out {
		row, ok := byKey[keyOf[out[i].DiffID]]
		if !ok {
			continue
		}
		if row.Status == RootfsBlobStatusDeleting {
			out[i].Status = RootfsBlobLeaseDeleting
			continue
		}
		out[i].Status = RootfsBlobLeaseAvailable
		out[i].Revived = revived[row.BlobKey]
		out[i].Blob = rootfsmanifest.Blob{
			DiffID: row.DiffID, SHA256: row.SHA256, Size: row.SizeBytes,
			CompressedSize: row.CompressedSizeBytes, ObjectKey: row.ObjectKey,
		}
		if row.LeaseUntil != nil {
			out[i].LeaseUntil = *row.LeaseUntil
		}
	}
	return out, nil
}

// AbandonedRootfsBlob is an object a failed EROFS build may have stored (its
// upload may also have failed part way).
type AbandonedRootfsBlob struct {
	Role rootfsmanifest.Role
	Blob rootfsmanifest.Blob
}

// AbandonRootfsBlobs hands the objects a failed build of artifactID stored to
// the blob GC: each one without a blob row is recorded as waiting for
// deletion since now, exactly like a blob a deleted artifact released.
//
// A blob that already has a row is left alone: another build registered (or
// is reusing) the object under the same key, and its lifecycle belongs to
// that registration and the GC. A failed build never deletes objects itself,
// so it cannot remove one a concurrent build reuses. Every object key must
// be the key the blob's role, ids and sha256 dictate.
func AbandonRootfsBlobs(ctx context.Context, db *gorm.DB, artifactID, converterID string, blobs []AbandonedRootfsBlob, now time.Time) error {
	artifactID = strings.TrimSpace(artifactID)
	converterID = strings.TrimSpace(converterID)
	if artifactID == "" || converterID == "" {
		return fmt.Errorf("%w: artifact id and converter id are required", ErrInvalidRootfsBlobRequest)
	}
	if len(blobs) > MaxRootfsBlobBatch {
		return fmt.Errorf("%w: at most %d blobs per request, got %d", ErrInvalidRootfsBlobRequest, MaxRootfsBlobBatch, len(blobs))
	}
	rows := make([]models.RootfsBlob, 0, len(blobs))
	seen := make(map[string]bool, len(blobs))
	for _, b := range blobs {
		switch b.Role {
		case rootfsmanifest.RoleMeta, rootfsmanifest.RoleLayer, rootfsmanifest.RoleInject:
		default:
			return fmt.Errorf("%w: unknown blob role %q", ErrInvalidRootfsBlobRequest, b.Role)
		}
		want, err := expectedRootfsObjectKey(artifactID, converterID, b.Role, b.Blob)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidRootfsBlobRequest, err)
		}
		if b.Blob.ObjectKey != want {
			return fmt.Errorf("%w: %s blob object key %q, want %q", ErrInvalidRootfsBlobRequest, b.Role, b.Blob.ObjectKey, want)
		}
		if b.Blob.Size <= 0 || b.Blob.CompressedSize <= 0 {
			return fmt.Errorf("%w: %s blob %s has size %d and compressed size %d, both must be positive",
				ErrInvalidRootfsBlobRequest, b.Role, b.Blob.ObjectKey, b.Blob.Size, b.Blob.CompressedSize)
		}
		key := rootfsBlobKey(artifactID, converterID, b.Role, b.Blob.DiffID)
		if seen[key] {
			continue
		}
		seen[key] = true
		pendingAt := now
		rows = append(rows, models.RootfsBlob{
			BlobKey: key, Role: string(b.Role), ConverterID: converterID, DiffID: b.Blob.DiffID,
			SHA256: b.Blob.SHA256, SizeBytes: b.Blob.Size, CompressedSizeBytes: b.Blob.CompressedSize,
			ObjectKey: b.Blob.ObjectKey, Status: RootfsBlobStatusDeletePending, DeletePendingAt: &pendingAt,
		})
	}
	if len(rows) == 0 {
		return nil
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].BlobKey < rows[j].BlobKey })
	if err := db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "blob_key"}}, DoNothing: true}).
		Create(&rows).Error; err != nil {
		return fmt.Errorf("record the objects of failed build %s for deletion: %w", artifactID, err)
	}
	return nil
}

// releaseRootfsArtifactBlobsTx drops the blob links of an artifact that is
// being deleted, inside the caller's transaction, and marks every blob no
// other artifact links as waiting for deletion since now. The blob rows are
// locked first, in key order, so a build linking one of them either commits
// before (and keeps it available) or after (and revives it).
func releaseRootfsArtifactBlobsTx(tx *gorm.DB, artifactID string, now time.Time) error {
	var keys []string
	if err := tx.Model(&models.RootfsArtifactBlob{}).Where("artifact_id = ?", artifactID).
		Distinct().Pluck("blob_key", &keys).Error; err != nil {
		return fmt.Errorf("list blob links of artifact %s: %w", artifactID, err)
	}
	if len(keys) == 0 {
		return nil
	}
	var blobs []models.RootfsBlob
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("blob_key IN ?", keys).
		Order("blob_key ASC").Find(&blobs).Error; err != nil {
		return fmt.Errorf("lock blobs of artifact %s: %w", artifactID, err)
	}
	if err := tx.Where("artifact_id = ?", artifactID).Delete(&models.RootfsArtifactBlob{}).Error; err != nil {
		return fmt.Errorf("drop blob links of artifact %s: %w", artifactID, err)
	}
	for _, b := range blobs {
		if b.Status != RootfsBlobStatusAvailable {
			continue
		}
		linked, err := rootfsBlobLinkedTx(tx, b.BlobKey)
		if err != nil {
			return err
		}
		if linked {
			continue
		}
		if err := tx.Model(&models.RootfsBlob{}).Where("id = ?", b.ID).
			Updates(map[string]any{"status": RootfsBlobStatusDeletePending, "delete_pending_at": now}).Error; err != nil {
			return fmt.Errorf("mark rootfs blob %s for deletion: %w", b.BlobKey, err)
		}
	}
	return nil
}

func rootfsBlobLinkedTx(tx *gorm.DB, blobKey string) (bool, error) {
	var n int64
	if err := tx.Model(&models.RootfsArtifactBlob{}).Where("blob_key = ?", blobKey).Count(&n).Error; err != nil {
		return false, fmt.Errorf("count links of rootfs blob %s: %w", blobKey, err)
	}
	return n > 0, nil
}
