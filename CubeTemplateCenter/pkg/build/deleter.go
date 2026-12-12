// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// This file implements artifact deletion for CubeTemplateCenter.
//
// Boundary: CubeMaster NEVER touches the filesystem or S3. When a template is
// deleted, CubeMaster only removes its own rows (template_definitions,
// template_replicas, image_jobs) and marks the artifact row CLEANUP_PENDING.
// CubeTemplateCenter owns the actual data removal:
//   - the ext4 object in S3/MinIO (if the artifact was uploaded)
//   - the ext4 file on local/shared disk (if present)
//   - the artifact row itself (after the data is gone)
//
// Deletion is triggered two ways (belt and suspenders):
//  1. Immediately, via POST /tc/api/v1/artifact/delete from CubeMaster.
//  2. Lazily, by the reconciler sweeping CLEANUP_PENDING rows whose updated_at
//     is older than a grace period (covers "Master crashed before notifying").
package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

// ArtifactDeleter removes artifact data (S3 object + local ext4) and the
// artifact row. One instance per TC process; safe for concurrent use.
type ArtifactDeleter struct {
	db       *gorm.DB
	s3Client *s3store.Client // nil when S3 is not configured
}

// NewArtifactDeleter builds a deleter. s3Client may be nil (S3 disabled); in
// that case only local files are removed and S3 URLs on the row are ignored
// (they will simply age out via the bucket lifecycle, if any).
func NewArtifactDeleter(db *gorm.DB, s3Client *s3store.Client) *ArtifactDeleter {
	return &ArtifactDeleter{db: db, s3Client: s3Client}
}

// artifactTableName mirrors the constant used elsewhere in TC. Kept as a
// package-level var so tests can stub it if needed.
var artifactTableName = constants.RootfsArtifactTableName

// artifactStatusClaimableForDelete reports whether the deleter may claim a
// row in this status. DELETING is included so a peer can pick up a delete
// whose first owner crashed mid-flight (the reconciler sweeps stale DELETING
// rows for exactly this); the (status, updated_at) CAS makes the handoff
// unambiguous.
func artifactStatusClaimableForDelete(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "CLEANUP_PENDING", "DELETING", "FAILED", "ORPHANED":
		return true
	}
	return false
}

// Delete removes the artifact identified by artifactID.
//
// Idempotent: deleting an already-deleted artifact returns nil. Concurrent
// deletes: the row status transition to DELETING acts as the claim. The
// allow-list deliberately includes DELETING so a peer can pick up a delete
// whose first owner crashed mid-flight; the data deletes are idempotent and
// the final row DELETE is guarded on status=DELETING, so only the current
// owner actually removes the row.
//
// Failure handling: if a data-delete step fails (S3 object, local file), the
// row is NOT removed. It is flipped back to CLEANUP_PENDING with the error
// recorded in last_error, so the reconciler's backstop sweep retries it after
// the grace period instead of the leak becoming invisible. Destroying the row
// to unblock a same-spec rebuild would orphan the very data the row was the
// only record of; rebuilds are unblocked by the claim path instead (a new
// build mints a fresh artifact_id — see buildArtifactID's UUID suffix).
func (d *ArtifactDeleter) Delete(ctx context.Context, artifactID string) error {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return fmt.Errorf("artifact_id is required")
	}
	if d.db == nil {
		return fmt.Errorf("artifact deleter has no db handle")
	}
	logger := log.G(ctx).WithFields(map[string]any{"artifact_id": artifactID, "component": "artifact_delete"})

	// Claim the row with a CAS on (status, updated_at): read first, then flip
	// to DELETING only if the row is still exactly as read. The previous
	// status-only UPDATE could not tell "row gone" from "matched but
	// unchanged" — MySQL reports RowsAffected=0 for a same-value update
	// (DELETING -> DELETING), which the old code misread as "a peer owns it"
	// and returned success without deleting anything.
	var artifact models.RootfsArtifact
	if err := d.db.WithContext(ctx).Table(artifactTableName).
		Where("artifact_id = ?", artifactID).First(&artifact).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Infof("artifact already deleted, skipping")
			return nil
		}
		return fmt.Errorf("load artifact row: %w", err)
	}
	if !artifactStatusClaimableForDelete(artifact.Status) {
		// Live (READY/BUILDING) or otherwise not the deleter's to take.
		logger.Infof("artifact status %s is not deletable, skipping", artifact.Status)
		return nil
	}
	tx := d.db.WithContext(ctx).Table(artifactTableName).
		Where("artifact_id = ?", artifactID).
		Where("status = ?", artifact.Status).
		Where("updated_at = ?", artifact.UpdatedAt).
		Updates(map[string]any{"status": "DELETING", "last_error": "", "updated_at": time.Now()})
	if tx.Error != nil {
		return fmt.Errorf("claim artifact row: %w", tx.Error)
	}
	if tx.RowsAffected == 0 {
		// Lost the race: a peer re-claimed the row (or CubeMaster resurrected
		// it) between our read and our CAS. InnoDB re-evaluates the WHERE on
		// the latest committed version after waiting on the row lock, so this
		// is unambiguous.
		logger.Infof("artifact claim lost to a peer, skipping")
		return nil
	}

	// Delete the S3 object when the artifact was uploaded. A layered EROFS
	// artifact has no single object: its blobs are shared and belong to
	// CubeMaster's blob GC, which releases them when the row goes.
	var dataErrs []error
	if d.s3Client != nil && templatecenter.ArtifactUsesObjectStore(&artifact) && !isEROFSArtifactRow(&artifact) {
		if err := d.s3Client.Delete(ctx, artifact.ArtifactID); err != nil {
			logger.Warnf("delete s3 object fail: %v", err)
			dataErrs = append(dataErrs, fmt.Errorf("delete s3 object: %w", err))
		} else {
			logger.Infof("deleted s3 object for artifact")
		}
	}

	// Delete the local/shared ext4 file. Only when it sits inside a managed
	// artifact root (path-traversal guard).
	if artifact.Ext4Path != "" {
		if err := deleteLocalExt4(artifact.Ext4Path); err != nil {
			logger.Warnf("delete local ext4 fail: %v", err)
			dataErrs = append(dataErrs, fmt.Errorf("delete local ext4: %w", err))
		} else {
			logger.Infof("deleted local ext4 %s", artifact.Ext4Path)
		}
	}

	if len(dataErrs) > 0 {
		// Fail closed: restore the row as a retryable CLEANUP_PENDING marker
		// (with the error recorded) instead of deleting it and orphaning the
		// data it describes. updated_at restarts the reconciler's grace
		// period, so the backstop sweep retries instead of wedging.
		dataErr := errors.Join(dataErrs...)
		if uerr := d.db.WithContext(ctx).Table(artifactTableName).
			Where("artifact_id = ?", artifactID).
			Where("status = ?", "DELETING").
			Updates(map[string]any{
				"status":     "CLEANUP_PENDING",
				"last_error": dataErr.Error(),
				"updated_at": time.Now(),
			}).Error; uerr != nil {
			return errors.Join(dataErr, fmt.Errorf("restore cleanup-pending marker: %w", uerr))
		}
		return fmt.Errorf("artifact data delete incomplete; row kept for retry: %w", dataErr)
	}

	// Finally remove the row. Hard delete: the row carries no history worth
	// keeping, and soft-deleting would keep the fingerprint reuse check alive.
	// The status predicate is a CAS: we only delete the row while we still own
	// it. A concurrent CubeMaster claim that flipped it back to BUILDING must
	// win — deleting the row out from under a live build loses its only
	// record.
	res := d.db.WithContext(ctx).Table(artifactTableName).
		Where("artifact_id = ?", artifactID).
		Where("status = ?", "DELETING").
		Delete(nil)
	if res.Error != nil {
		return fmt.Errorf("delete artifact row: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		logger.Warnf("artifact row left DELETING by this delete was reclaimed by a concurrent claim; keeping the row")
		return nil
	}
	logger.Infof("artifact deleted")
	return nil
}

// ErrInvalidRootfsBlobObjectKey reports a rootfs blob delete for a key that is
// not a layered EROFS blob object key.
var ErrInvalidRootfsBlobObjectKey = errors.New("not a rootfs blob object key")

// ErrArtifactObjectStoreNotConfigured reports a rootfs blob delete on a TC
// without an artifact object store. Layered EROFS blobs only exist in one.
var ErrArtifactObjectStoreNotConfigured = errors.New("artifact object store is not configured")

// DeleteRootfsBlobObject removes one stored object of a layered EROFS rootfs
// blob. CubeMaster's blob GC requests it after committing the blob row to
// DELETING; CubeMaster owns the blob rows, TC only removes the object.
// Deleting an object that is already gone succeeds. Only keys under the
// erofs/ root are accepted, so the endpoint cannot remove ext4 artifacts or
// anything else in the store.
func (d *ArtifactDeleter) DeleteRootfsBlobObject(ctx context.Context, objectKey string) error {
	objectKey = strings.TrimSpace(objectKey)
	if !rootfsmanifest.IsObjectKey(objectKey) {
		return fmt.Errorf("%w: %q", ErrInvalidRootfsBlobObjectKey, objectKey)
	}
	if d.s3Client == nil {
		return ErrArtifactObjectStoreNotConfigured
	}
	// The inject-path capture stored next to a layer blob goes with it. It
	// is deleted first so a failure leaves the blob, and with it the retry.
	if captureKey, ok := erofs.LayerCaptureObjectKey(objectKey); ok {
		if err := d.s3Client.DeleteKey(ctx, captureKey); err != nil {
			return fmt.Errorf("delete layer capture object %s: %w", captureKey, err)
		}
	}
	if err := d.s3Client.DeleteKey(ctx, objectKey); err != nil {
		return fmt.Errorf("delete rootfs blob object %s: %w", objectKey, err)
	}
	log.G(ctx).WithFields(map[string]any{"component": "rootfs_blob_delete", "object_key": objectKey}).
		Infof("deleted rootfs blob object")
	return nil
}

// deleteLocalExt4 removes the ext4 file's parent directory (the whole
// artifact dir) after verifying the path is inside a managed artifact root.
// The root check mirrors Master's validateExt4PathWithinStore so a tampered
// ext4_path in the DB cannot be used to delete arbitrary files.
func deleteLocalExt4(ext4Path string) error {
	abs, err := filepath.Abs(ext4Path)
	if err != nil {
		return fmt.Errorf("resolve ext4 path: %w", err)
	}
	dir := filepath.Dir(abs)
	if !managedArtifactDir(dir) {
		return fmt.Errorf("ext4 path %q is outside managed artifact roots; refusing to delete", ext4Path)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove artifact dir %s: %w", dir, err)
	}
	return nil
}

// managedArtifactDir reports whether dir is inside one of the artifact roots
// TC writes to: the work dir, the store dir, or the fallback store dir.
func managedArtifactDir(dir string) bool {
	_, ok := managedArtifactDirCanonical(dir)
	return ok
}

// managedArtifactDirCanonical is managedArtifactDir plus the canonical form of
// dir, so a caller can act on exactly the path the check approved.
//
// Both sides are compared after resolving symlinks. A directory under a root
// that symlinks OUTSIDE it must not count as managed: unlinking a path through
// that directory deletes a file TC does not own, and TC runs as root, so the
// lexical check alone is not a safety boundary. Conversely a root that is
// itself reached through a symlink (a /data -> /mnt/data mount, a PV) must
// still match, so roots are canonicalized too.
//
// Path components that do not exist are kept lexically, because both callers
// legitimately compare paths that are already gone: an artifact dir a previous
// purge removed, or a root this process has not created yet.
func managedArtifactDirCanonical(dir string) (string, bool) {
	dirAbs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	canonicalDir := canonicalPath(dirAbs)
	for _, root := range artifactRoots() {
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rootCanonical := canonicalPath(rootAbs)
		// Strictly BELOW the root only. dir == root would make
		// deleteLocalExt4's RemoveAll(dir) wipe the ENTIRE store (every
		// artifact on the node), and the callback-side path validator accepts
		// exactly such top-level paths (it only rejects escapes via
		// filepath.Rel), so equality must fail here.
		if canonicalDir != rootCanonical &&
			strings.HasPrefix(canonicalDir, rootCanonical+string(os.PathSeparator)) {
			return canonicalDir, true
		}
	}
	return "", false
}

// artifactRoots lists the directories TC is allowed to write artifacts into.
func artifactRoots() []string {
	roots := []string{image.ArtifactWorkRootDir(), image.ArtifactStoreRootDir()}
	if strings.TrimSpace(os.Getenv("CUBEMASTER_ROOTFS_ARTIFACT_STORE_DIR")) == "" {
		roots = append(roots, image.ArtifactFallbackStoreRootDir())
	}
	return roots
}

// canonicalPath resolves symlinks in the longest existing prefix of p and
// re-appends the rest lexically. filepath.EvalSymlinks fails outright on a path
// that does not exist, which is the common case for a root that has not been
// created yet and for an artifact dir that was just reclaimed.
func canonicalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(canonicalPath(parent), filepath.Base(p))
}
