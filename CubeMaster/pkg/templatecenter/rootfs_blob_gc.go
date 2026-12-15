// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/tcclient"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// DefaultRootfsBlobGCGrace is how long a blob no artifact links waits
	// before the blob GC deletes its object. A build that reuses the blob in
	// the meantime revives it.
	DefaultRootfsBlobGCGrace = 24 * time.Hour
	envRootfsBlobGCGrace     = "CUBE_MASTER_ROOTFS_BLOB_GC_GRACE"

	rootfsBlobGCMaxPerPass = 100
	// rootfsBlobDeleteMaxAttempts failed object deletes in a row send a blob
	// back to DELETE_PENDING (with an alarm) instead of keeping it DELETING,
	// so builds can reuse an object the store refuses to delete.
	rootfsBlobDeleteMaxAttempts = 5
	rootfsBlobDeleteBackoffBase = 5 * time.Minute
	rootfsBlobDeleteBackoffMax  = 2 * time.Hour
	rootfsBlobDeleteTimeout     = 30 * time.Second
	// rootfsBlobGCMaxDeleteFailures consecutive failed object deletes end a
	// pass early: CubeTemplateCenter or the store is most likely down, and
	// waiting out a delete timeout per remaining blob would stall the
	// artifact GC loop.
	rootfsBlobGCMaxDeleteFailures = 3
)

// rootfsBlobGCGrace returns the grace period, from the environment when it
// holds a positive duration.
func rootfsBlobGCGrace() time.Duration {
	raw := strings.TrimSpace(os.Getenv(envRootfsBlobGCGrace))
	if raw == "" {
		return DefaultRootfsBlobGCGrace
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultRootfsBlobGCGrace
	}
	return d
}

// rootfsBlobDeleteBackoff is how long a DELETING blob whose object delete
// failed attempts times waits before the next attempt.
func rootfsBlobDeleteBackoff(attempts int) time.Duration {
	if attempts <= 0 {
		return rootfsBlobDeleteBackoffBase
	}
	d := rootfsBlobDeleteBackoffBase
	for i := 1; i < attempts && d < rootfsBlobDeleteBackoffMax; i++ {
		d *= 2
	}
	if d > rootfsBlobDeleteBackoffMax {
		d = rootfsBlobDeleteBackoffMax
	}
	return d
}

// rootfsBlobObjectDeleter deletes one stored object. Deleting an object that
// is already gone succeeds.
type rootfsBlobObjectDeleter func(ctx context.Context, objectKey string) error

// deleteRootfsBlobObject asks CubeTemplateCenter, the only component that
// writes or removes stored objects, to delete one blob object. It is a seam
// so tests can stub the network call.
var deleteRootfsBlobObject rootfsBlobObjectDeleter = func(ctx context.Context, objectKey string) error {
	endpoint := ""
	if cfg := config.GetConfig(); cfg != nil {
		endpoint = cfg.TemplateCenterAddr()
	}
	if endpoint == "" {
		return fmt.Errorf("template center endpoint is not configured")
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rootfsBlobDeleteTimeout)
	defer cancel()
	return tcclient.NewClient(endpoint).DeleteRootfsBlobObject(callCtx, objectKey)
}

// runRootfsBlobGC is the blob stage of an artifact GC pass. It runs after the
// artifact candidates, so blobs an artifact deleted in this pass released
// start their grace period now.
func runRootfsBlobGC(ctx context.Context) {
	if !isReady() {
		return
	}
	logger := log.G(ctx).WithFields(map[string]any{"component": "rootfs_blob_gc"})
	now := time.Now()
	if n, err := releaseOrphanedRootfsArtifactBlobs(ctx, store.db, now, rootfsBlobGCMaxPerPass); err != nil {
		logger.Warnf("rootfs blob gc: release links of deleted artifacts: %v", err)
	} else if n > 0 {
		logger.Infof("rootfs blob gc: released the blobs of %d deleted artifact(s)", n)
	}
	if n, err := expireUnlinkedRootfsBlobs(ctx, store.db, now, rootfsBlobGCMaxPerPass); err != nil {
		logger.Warnf("rootfs blob gc: expire unlinked blobs: %v", err)
	} else if n > 0 {
		logger.Infof("rootfs blob gc: %d unlinked blob(s) whose lease expired now wait for deletion", n)
	}
	n, err := reclaimRootfsBlobs(ctx, store.db, now, rootfsBlobGCGrace(), rootfsBlobGCMaxPerPass, deleteRootfsBlobObject)
	if err != nil {
		logger.Warnf("rootfs blob gc: reclaim: %v", err)
	}
	if n > 0 {
		logger.Infof("rootfs blob gc: deleted %d blob(s)", n)
	}
}

// releaseOrphanedRootfsArtifactBlobs releases, as of now, the blob links of
// up to limit artifacts whose rows no longer exist (deleted by
// CubeTemplateCenter, for example by its CLEANUP_PENDING backstop, before
// cleanupArtifactFully released them). Soft-deleted rows still exist and keep
// their links. Registration writes an artifact row and its links in one
// transaction, so links without a row are never a registration in flight.
func releaseOrphanedRootfsArtifactBlobs(ctx context.Context, db *gorm.DB, now time.Time, limit int) (int, error) {
	var orphans []string
	if err := db.WithContext(ctx).Table(constants.RootfsArtifactBlobTableName+" AS ab").
		Joins("LEFT JOIN "+constants.RootfsArtifactTableName+" AS a ON a.artifact_id = ab.artifact_id").
		Where("a.artifact_id IS NULL").Distinct().Limit(limit).
		Pluck("ab.artifact_id", &orphans).Error; err != nil {
		return 0, fmt.Errorf("list blob links of deleted artifacts: %w", err)
	}
	released := 0
	var errs []error
	for _, id := range orphans {
		orphaned := false
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var n int64
			if err := tx.Table(constants.RootfsArtifactTableName).Where("artifact_id = ?", id).Count(&n).Error; err != nil {
				return err
			}
			if orphaned = n == 0; !orphaned {
				return nil
			}
			return releaseRootfsArtifactBlobsTx(tx, id, now)
		})
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("release blobs of deleted artifact %s: %w", id, err))
		case orphaned:
			released++
		}
	}
	return released, errors.Join(errs...)
}

// expireUnlinkedRootfsBlobs moves AVAILABLE blobs that no artifact links and
// no lease holds to DELETE_PENDING as of now. They are blobs a lease revived
// for a build that never registered its artifact.
func expireUnlinkedRootfsBlobs(ctx context.Context, db *gorm.DB, now time.Time, limit int) (int, error) {
	var keys []string
	if err := db.WithContext(ctx).Model(&models.RootfsBlob{}).
		Where("status = ? AND (lease_until IS NULL OR lease_until < ?)", RootfsBlobStatusAvailable, now).
		Where("NOT EXISTS (SELECT 1 FROM "+constants.RootfsArtifactBlobTableName+" ab WHERE ab.blob_key = "+
			constants.RootfsBlobTableName+".blob_key)").
		Order("blob_key ASC").Limit(limit).Pluck("blob_key", &keys).Error; err != nil {
		return 0, fmt.Errorf("list unlinked rootfs blobs: %w", err)
	}
	expired := 0
	var errs []error
	for _, key := range keys {
		marked := false
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			b, ok, err := lockRootfsBlobTx(tx, key)
			if err != nil || !ok {
				return err
			}
			if b.Status != RootfsBlobStatusAvailable || (b.LeaseUntil != nil && !b.LeaseUntil.Before(now)) {
				return nil
			}
			linked, err := rootfsBlobLinkedTx(tx, key)
			if err != nil || linked {
				return err
			}
			marked = true
			return tx.Model(&models.RootfsBlob{}).Where("id = ?", b.ID).
				Updates(map[string]any{"status": RootfsBlobStatusDeletePending, "delete_pending_at": now, "updated_at": now}).Error
		})
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("expire rootfs blob %s: %w", key, err))
		case marked:
			expired++
		}
	}
	return expired, errors.Join(errs...)
}

// reclaimRootfsBlobs deletes up to limit blobs and returns how many it
// deleted. It retries DELETING blobs whose backoff has passed first, then
// takes DELETE_PENDING blobs that have waited longer than grace and whose
// lease has expired.
//
// Two-phase delete, without holding a row lock while the object is deleted:
//  1. Under the row lock, re-check the blob and commit DELETING (a blob that
//     is linked again goes back to AVAILABLE instead).
//  2. Ask CubeTemplateCenter to delete the object; a slow store cannot make
//     a build wait on the lock.
//  3. Delete the row if it is still DELETING. A failed delete counts an
//     attempt and leaves the row DELETING until its backoff passes; after
//     rootfsBlobDeleteMaxAttempts it raises an alarm and goes back to
//     DELETE_PENDING with a fresh grace period.
//
// rootfsBlobGCMaxDeleteFailures failed deletes in a row end the pass; the
// remaining blobs wait for the next one.
//
// Leases and links refuse DELETING blobs, so nobody starts using the object
// while it is being deleted. Every claim is a re-check under the row lock,
// so CubeMaster instances running the GC at once do not delete twice.
func reclaimRootfsBlobs(ctx context.Context, db *gorm.DB, now time.Time, grace time.Duration, limit int, deleteObject rootfsBlobObjectDeleter) (int, error) {
	var deleting []models.RootfsBlob
	if err := db.WithContext(ctx).Where("status = ?", RootfsBlobStatusDeleting).
		Order("updated_at ASC").Limit(limit).Find(&deleting).Error; err != nil {
		return 0, fmt.Errorf("list rootfs blobs being deleted: %w", err)
	}
	keys := make([]string, 0, limit)
	for _, b := range deleting {
		if rootfsBlobDeleteDue(b, now) {
			keys = append(keys, b.BlobKey)
		}
	}
	if rest := limit - len(keys); rest > 0 {
		var pending []string
		if err := db.WithContext(ctx).Model(&models.RootfsBlob{}).
			Where("status = ? AND delete_pending_at < ? AND (lease_until IS NULL OR lease_until < ?)",
				RootfsBlobStatusDeletePending, now.Add(-grace), now).
			Order("delete_pending_at ASC").Limit(rest).Pluck("blob_key", &pending).Error; err != nil {
			return 0, fmt.Errorf("list expired rootfs blobs: %w", err)
		}
		keys = append(keys, pending...)
	}
	deleted, failures := 0, 0
	var errs []error
	for _, key := range keys {
		gone, deleteFailed, err := reclaimRootfsBlob(ctx, db, key, now, grace, deleteObject)
		if deleteFailed {
			failures++
		} else if err == nil {
			failures = 0
		}
		if err != nil {
			errs = append(errs, err)
		}
		if gone {
			deleted++
		}
		if failures >= rootfsBlobGCMaxDeleteFailures {
			errs = append(errs, fmt.Errorf("%d object deletes failed in a row; the remaining blobs wait for the next pass", failures))
			break
		}
	}
	return deleted, errors.Join(errs...)
}

// rootfsBlobDeleteDue reports whether a DELETING blob may be attempted again:
// its last attempt started (updated_at) at least one backoff ago.
func rootfsBlobDeleteDue(b models.RootfsBlob, now time.Time) bool {
	return !b.UpdatedAt.After(now.Add(-rootfsBlobDeleteBackoff(b.DeleteAttempts)))
}

// reclaimRootfsBlob claims and deletes one blob. gone reports that the row
// was deleted; deleteFailed that the object delete itself failed.
func reclaimRootfsBlob(ctx context.Context, db *gorm.DB, key string, now time.Time, grace time.Duration, deleteObject rootfsBlobObjectDeleter) (gone, deleteFailed bool, err error) {
	b, ok, err := claimRootfsBlobForDelete(ctx, db, key, now, grace)
	if err != nil {
		return false, false, fmt.Errorf("reclaim rootfs blob %s: %w", key, err)
	}
	if !ok {
		return false, false, nil
	}
	if delErr := deleteObject(ctx, b.ObjectKey); delErr != nil {
		if err := recordRootfsBlobDeleteFailure(ctx, db, b, now, delErr); err != nil {
			return false, true, fmt.Errorf("reclaim rootfs blob %s: delete object %s: %v; record failure: %w", key, b.ObjectKey, delErr, err)
		}
		return false, true, fmt.Errorf("reclaim rootfs blob %s: delete object %s: %w", key, b.ObjectKey, delErr)
	}
	res := db.WithContext(ctx).Where("id = ? AND status = ?", b.ID, RootfsBlobStatusDeleting).Delete(&models.RootfsBlob{})
	if res.Error != nil {
		return false, false, fmt.Errorf("reclaim rootfs blob %s: delete row: %w", key, res.Error)
	}
	return res.RowsAffected > 0, false, nil
}

// claimRootfsBlobForDelete is phase 1: under the row lock it re-checks the
// blob and commits DELETING, or claims a due retry of a DELETING blob by
// restarting its attempt clock. It returns false when the blob must not be
// deleted now.
func claimRootfsBlobForDelete(ctx context.Context, db *gorm.DB, key string, now time.Time, grace time.Duration) (models.RootfsBlob, bool, error) {
	var claimed models.RootfsBlob
	ok := false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		b, found, err := lockRootfsBlobTx(tx, key)
		if err != nil || !found {
			return err
		}
		switch b.Status {
		case RootfsBlobStatusDeleting:
			if !rootfsBlobDeleteDue(b, now) {
				return nil
			}
		case RootfsBlobStatusDeletePending:
			if b.DeletePendingAt == nil || !b.DeletePendingAt.Before(now.Add(-grace)) ||
				(b.LeaseUntil != nil && !b.LeaseUntil.Before(now)) {
				return nil
			}
			linked, err := rootfsBlobLinkedTx(tx, key)
			if err != nil {
				return err
			}
			if linked {
				return tx.Model(&models.RootfsBlob{}).Where("id = ?", b.ID).
					Updates(map[string]any{"status": RootfsBlobStatusAvailable, "delete_pending_at": nil, "updated_at": now}).Error
			}
			if err := tx.Model(&models.RootfsBlob{}).Where("id = ?", b.ID).
				Updates(map[string]any{"status": RootfsBlobStatusDeleting, "delete_attempts": 0, "updated_at": now}).Error; err != nil {
				return err
			}
			b.Status, b.DeleteAttempts = RootfsBlobStatusDeleting, 0
			claimed, ok = b, true
			return nil
		default:
			return nil
		}
		if err := tx.Model(&models.RootfsBlob{}).Where("id = ?", b.ID).Update("updated_at", now).Error; err != nil {
			return err
		}
		claimed, ok = b, true
		return nil
	})
	if err != nil {
		return models.RootfsBlob{}, false, err
	}
	return claimed, ok, nil
}

// recordRootfsBlobDeleteFailure counts a failed object delete of a DELETING
// blob. At rootfsBlobDeleteMaxAttempts it raises an alarm and sends the blob
// back to DELETE_PENDING with a fresh grace period.
func recordRootfsBlobDeleteFailure(ctx context.Context, db *gorm.DB, b models.RootfsBlob, now time.Time, cause error) error {
	attempts := b.DeleteAttempts + 1
	if attempts < rootfsBlobDeleteMaxAttempts {
		return db.WithContext(ctx).Model(&models.RootfsBlob{}).
			Where("id = ? AND status = ?", b.ID, RootfsBlobStatusDeleting).
			Updates(map[string]any{"delete_attempts": attempts, "updated_at": now}).Error
	}
	log.G(ctx).WithFields(map[string]any{"component": "rootfs_blob_gc", "blob_key": b.BlobKey, "object_key": b.ObjectKey}).
		Errorf("rootfs blob gc: deleting object %s failed %d times, last error: %v; the blob waits for deletion again and builds may reuse it",
			b.ObjectKey, attempts, cause)
	return db.WithContext(ctx).Model(&models.RootfsBlob{}).
		Where("id = ? AND status = ?", b.ID, RootfsBlobStatusDeleting).
		Updates(map[string]any{
			"status": RootfsBlobStatusDeletePending, "delete_pending_at": now,
			"delete_attempts": 0, "updated_at": now,
		}).Error
}

// lockRootfsBlobTx reads one blob row FOR UPDATE; found is false when it does
// not exist.
func lockRootfsBlobTx(tx *gorm.DB, key string) (models.RootfsBlob, bool, error) {
	var rows []models.RootfsBlob
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("blob_key = ?", key).
		Limit(1).Find(&rows).Error; err != nil {
		return models.RootfsBlob{}, false, err
	}
	if len(rows) == 0 {
		return models.RootfsBlob{}, false, nil
	}
	return rows[0], true, nil
}
