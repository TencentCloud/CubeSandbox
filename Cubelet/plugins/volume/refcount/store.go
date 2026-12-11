// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package refcount implements a persistent reference-count store for
// plugin_volume mounts.
//
// A single host-level plugin volume can be concurrently attached to multiple
// sandbox instances.  The ref-count tracks how many live sandboxes are using
// each (namespace, volumeID) pair and is persisted to bbolt so that a
// cubelet restart does not lose the count.
//
// # Key design
//
//   - Bucket:  "volume_refcounts"
//   - Key:     "<namespace>\x00<volumeID>"   (null byte separator)
//   - Value:   JSON-encoded RefCountRecord
//
// volumeID is the CubeMaster VolumeRecord identifier. It is the correct identifier
// for cross-sandbox deduplication: multiple sandboxes may mount the same
// physical volume under different Volume.name strings, but they all share
// the same volumeID.
//
// # RefCount semantics
//
// The count exposed to plugins follows a "before/after" model:
//
//   - Mount: plugin receives the count BEFORE this sandbox is added.
//     0 → first attach; plugin should perform host-level setup.
//   - Unmount: plugin receives the count AFTER this sandbox is removed.
//     0 → last detach; plugin should tear down host-level resources.
//
// This makes 0 the consistent "boundary" sentinel in both directions.
//
// # Thread safety
//
// Exported methods rely on bbolt's transaction serialisation (one writer,
// concurrent readers).  No outer Go mutex is needed.
//
// # Recovery after restart
//
// Call RecoverRefCounts with all StorageInfo records loaded from the sandbox
// DB on startup to reconcile any mismatch between persisted ref-counts and
// the actual set of live sandboxes.  Sandboxes whose StorageInfo is gone are
// removed from every record; records that reach zero are deleted.  Holders
// that survive a host reboot are kept; the record's BootID tells Acquire that
// their host mount is gone and must be set up again.
package refcount

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	bolt "go.etcd.io/bbolt"
)

const (
	// BucketName is the bbolt bucket used to store all ref-count records.
	BucketName = "volume_refcounts"

	// keySep separates namespace from volumeID inside the bbolt key.
	keySep = "\x00"

	bootIDPath = "/proc/sys/kernel/random/boot_id"
)

// RefCountRecord is the value stored per volume.
type RefCountRecord struct {
	// Count is the number of live sandbox references.
	Count int64 `json:"count"`

	// SandboxIDs is the set of sandbox IDs currently holding this volume.
	// Used during recovery to detect and remove stale entries.
	SandboxIDs map[string]struct{} `json:"sandbox_ids"`

	// Driver is stored for informational / recovery purposes.
	Driver string `json:"driver"`

	// ReportPending starts true and becomes false when a successful Create
	// claims the +1. Nil identifies a legacy mount.
	ReportPending *bool `json:"report_pending,omitempty"`

	// ReportRequestID records the request that claimed the +1 so a status
	// probe for the same request can replay the event if its reply was lost.
	ReportRequestID string `json:"report_request_id,omitempty"`

	// BootID is the host boot of the last successful plugin Attach. Host
	// mounts do not survive a reboot, so a record from an earlier boot must
	// not tell the plugin the volume is already mounted. Records written
	// before this field existed have none and are trusted as before.
	BootID string `json:"boot_id,omitempty"`
}

// Store is a persistent reference-count store backed by a bbolt database.
// Obtain one via New; share a single instance across the whole cubelet process.
type Store struct {
	db     *bolt.DB
	bootID string
}

// New opens (or creates) the bbolt bucket inside the given *bolt.DB.
// The caller owns the DB lifetime; close the DB externally on shutdown.
func New(db *bolt.DB) (*Store, error) {
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists([]byte(BucketName))
		return err
	}); err != nil {
		return nil, fmt.Errorf("refcount: create bucket: %w", err)
	}
	return &Store{db: db, bootID: currentBootID()}, nil
}

// BootID returns the host boot id read at startup, or "" if it was unreadable.
func (s *Store) BootID() string { return s.bootID }

func currentBootID() string {
	b, err := os.ReadFile(bootIDPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// staleMount reports whether rec's host mount belongs to an earlier boot.
func (s *Store) staleMount(rec RefCountRecord) bool {
	return rec.Count > 0 && rec.BootID != "" && s.bootID != "" && rec.BootID != s.bootID
}

// key encodes the (namespace, volumeID) pair as a bbolt key.
// volumeID is the CubeMaster VolumeRecord identifier, not the Volume.name.
func key(namespace, volumeID string) []byte {
	return []byte(namespace + keySep + volumeID)
}

func getRecord(b *bolt.Bucket, k []byte) (RefCountRecord, error) {
	var rec RefCountRecord
	v := b.Get(k)
	if v == nil {
		rec.SandboxIDs = make(map[string]struct{})
		return rec, nil
	}
	if err := json.Unmarshal(v, &rec); err != nil {
		return rec, fmt.Errorf("refcount: unmarshal %q: %w", k, err)
	}
	if rec.SandboxIDs == nil {
		rec.SandboxIDs = make(map[string]struct{})
	}
	return rec, nil
}

func putRecord(b *bolt.Bucket, k []byte, rec RefCountRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("refcount: marshal: %w", err)
	}
	return b.Put(k, data)
}

// AcquireResult is returned by Acquire.
type AcquireResult struct {
	// Before is the ref-count BEFORE this sandbox was added.
	// 0 means the plugin must set up the host mount: either this is the first
	// sandbox to attach the volume, or the existing holders' mount was made
	// before the last host reboot and is gone.
	Before int64
	// After is the ref-count AFTER this sandbox was added (always ≥ 1).
	After int64
	// AlreadyHeld is true when sandboxID was already in the set (idempotent call).
	AlreadyHeld bool
}

// Acquire registers sandboxID as a holder of (namespace, volumeID).
// It is idempotent: calling Acquire again for the same sandboxID returns
// AlreadyHeld=true and the unchanged counts.
//
// The caller should pass Before to the plugin as MountRequest.RefCount so
// the plugin can detect first-attach (Before == 0).
func (s *Store) Acquire(namespace, volumeID, sandboxID, driver string) (AcquireResult, error) {
	pending := true
	return s.acquire(namespace, volumeID, sandboxID, driver, &pending, nil)
}

// Restore undoes a failed Detach without starting a new report obligation.
// bootID is ReleaseResult.BootID: a rollback mounts nothing, so the record
// keeps the boot of its last mount instead of being stamped with this one.
func (s *Store) Restore(namespace, volumeID, sandboxID, driver string, reportPending *bool, bootID string) error {
	_, err := s.acquire(namespace, volumeID, sandboxID, driver, reportPending, &bootID)
	return err
}

func (s *Store) acquire(namespace, volumeID, sandboxID, driver string, reportPending *bool, restoreBootID *string) (AcquireResult, error) {
	var res AcquireResult
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		k := key(namespace, volumeID)
		rec, err := getRecord(b, k)
		if err != nil {
			return err
		}

		// A mount from an earlier boot is gone: have the plugin mount again,
		// but keep the old BootID until MarkMounted so a failed remount is
		// retried. CubeMaster reporting still follows rec.Count.
		stale := s.staleMount(rec)
		res.Before = rec.Count
		if stale {
			res.Before = 0
		}

		// Idempotent: already registered.
		if _, already := rec.SandboxIDs[sandboxID]; already {
			res.After = rec.Count
			res.AlreadyHeld = true
			return nil
		}

		rec.SandboxIDs[sandboxID] = struct{}{}
		if rec.Count == 0 {
			rec.ReportPending = reportPending
		}
		switch {
		case restoreBootID != nil:
			// Rollback of a Detach: put back the boot of the last mount.
			if rec.BootID == "" {
				rec.BootID = *restoreBootID
			}
		case !stale && s.bootID != "":
			// An unreadable current boot id must not wipe the stored one.
			rec.BootID = s.bootID
		}
		rec.Count = int64(len(rec.SandboxIDs))
		rec.Driver = driver
		res.After = rec.Count
		return putRecord(b, k, rec)
	})
	return res, err
}

// MarkMounted stamps (namespace, volumeID) with the current boot after the
// plugin has mounted it.
func (s *Store) MarkMounted(namespace, volumeID string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		k := key(namespace, volumeID)
		rec, err := getRecord(b, k)
		if err != nil || rec.Count == 0 || s.bootID == "" || rec.BootID == s.bootID {
			return err
		}
		rec.BootID = s.bootID
		return putRecord(b, k, rec)
	})
}

// TakeCreateReports claims the pending transitions for a successful holder.
func (s *Store) TakeCreateReports(namespace, sandboxID string, volumeIDs []string) ([]string, error) {
	return s.TakeCreateReportsForRequest(namespace, sandboxID, "", volumeIDs)
}

// TakeCreateReportsForRequest claims pending +1 transitions and replays the
// claim when the same requestID retries after a lost reply.
func (s *Store) TakeCreateReportsForRequest(namespace, sandboxID, requestID string, volumeIDs []string) ([]string, error) {
	requestID = strings.TrimSpace(requestID)
	var reports []string
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		for _, id := range volumeIDs {
			k := key(namespace, id)
			rec, err := getRecord(b, k)
			if err != nil {
				return err
			}
			if _, held := rec.SandboxIDs[sandboxID]; !held {
				return fmt.Errorf("refcount: successful sandbox %q does not hold volume %q", sandboxID, id)
			}
			if rec.ReportPending != nil && *rec.ReportPending {
				*rec.ReportPending = false
				if requestID != "" {
					rec.ReportRequestID = requestID
				}
				if err := putRecord(b, k, rec); err != nil {
					return err
				}
				reports = append(reports, id)
			} else if requestID != "" && rec.ReportRequestID == requestID {
				reports = append(reports, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reports, nil
}

// ReleaseResult is returned by Release.
type ReleaseResult struct {
	// After is the ref-count AFTER this sandbox was removed (≥ 0).
	// 0 means this was the last sandbox; host-level cleanup is appropriate.
	After int64
	// NotHeld is true when sandboxID was not in the set (idempotent call).
	NotHeld       bool
	ReportPending *bool
	// BootID is the record's boot id before the release; pass it to Restore.
	BootID string
}

func (r ReleaseResult) LastReportedDetach() bool {
	return r.After == 0 && !r.NotHeld && (r.ReportPending == nil || !*r.ReportPending)
}

// Release removes sandboxID from the holder set of (namespace, volumeID).
// It is idempotent: calling Release for an unknown sandboxID returns
// NotHeld=true and the unchanged count.
//
// When After reaches 0 the record is deleted from the store.
// The caller should pass After to the plugin as UnmountRequest.RefCount so
// the plugin can detect last-detach (After == 0).
func (s *Store) Release(namespace, volumeID, sandboxID string) (ReleaseResult, error) {

	var res ReleaseResult
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		k := key(namespace, volumeID)
		rec, err := getRecord(b, k)
		if err != nil {
			return err
		}

		// Idempotent: not a current holder.
		if _, present := rec.SandboxIDs[sandboxID]; !present {
			res.After = rec.Count
			res.NotHeld = true
			return nil
		}

		delete(rec.SandboxIDs, sandboxID)
		res.ReportPending = rec.ReportPending
		res.BootID = rec.BootID
		rec.Count = int64(len(rec.SandboxIDs))
		res.After = rec.Count

		if rec.Count == 0 {
			return b.Delete(k)
		}
		return putRecord(b, k, rec)
	})
	return res, err
}

// Get returns the current ref-count for (namespace, volumeID).
// Returns 0 if no record exists (not an error).
func (s *Store) Get(namespace, volumeID string) (int64, error) {

	var count int64
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		k := key(namespace, volumeID)
		rec, err := getRecord(b, k)
		if err != nil {
			return err
		}
		count = rec.Count
		return nil
	})
	return count, err
}

// GetRecord returns the full RefCountRecord for (namespace, volumeID).
// ok is false if the record does not exist.
func (s *Store) GetRecord(namespace, volumeID string) (RefCountRecord, bool, error) {

	var rec RefCountRecord
	var exists bool
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		k := key(namespace, volumeID)
		v := b.Get(k)
		if v == nil {
			return nil
		}
		exists = true
		if err := json.Unmarshal(v, &rec); err != nil {
			return fmt.Errorf("refcount: unmarshal: %w", err)
		}
		if rec.SandboxIDs == nil {
			rec.SandboxIDs = make(map[string]struct{})
		}
		return nil
	})
	return rec, exists, err
}

// SandboxRecord describes a volume held by a sandbox.
type SandboxRecord struct {
	Namespace string
	VolumeID  string
	RefCount  int64
}

// ListForSandbox returns all (namespace, volumeID) pairs where sandboxID
// appears in the SandboxIDs set.  Used during recovery.
func (s *Store) ListForSandbox(sandboxID string) ([]SandboxRecord, error) {

	var result []SandboxRecord
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec RefCountRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			if rec.SandboxIDs == nil {
				return nil
			}
			if _, ok := rec.SandboxIDs[sandboxID]; ok {
				parts := strings.SplitN(string(k), keySep, 2)
				ns, volID := "", string(k)
				if len(parts) == 2 {
					ns, volID = parts[0], parts[1]
				}
				result = append(result, SandboxRecord{
					Namespace: ns,
					VolumeID:  volID,
					RefCount:  rec.Count,
				})
			}
			return nil
		})
	})
	return result, err
}

// RecoverResult is a summary of what RecoverRefCounts did.
type RecoverResult struct {
	RecordsScanned   int
	StaleRefsRemoved int
	RecordsDeleted   int
}

// RecoverRefCounts reconciles the persisted ref-count store against the set of
// actually-live sandbox IDs.  Call this once on cubelet startup, after loading
// all StorageInfo records from the sandbox DB.
//
// Any sandboxID that appears in the store but is absent from liveSandboxIDs is
// treated as dead and removed.  Records that reach 0 refs are deleted.
func (s *Store) RecoverRefCounts(liveSandboxIDs map[string]struct{}) (RecoverResult, error) {

	var res RecoverResult

	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		if b == nil {
			return nil
		}

		type kv struct {
			k []byte
			r RefCountRecord
		}
		var all []kv
		if err := b.ForEach(func(k, v []byte) error {
			var rec RefCountRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			if rec.SandboxIDs == nil {
				rec.SandboxIDs = make(map[string]struct{})
			}
			kc := make([]byte, len(k))
			copy(kc, k)
			all = append(all, kv{k: kc, r: rec})
			return nil
		}); err != nil {
			return err
		}

		res.RecordsScanned = len(all)

		for _, item := range all {
			rec := item.r
			changed := false
			for sid := range rec.SandboxIDs {
				if _, live := liveSandboxIDs[sid]; !live {
					delete(rec.SandboxIDs, sid)
					res.StaleRefsRemoved++
					changed = true
				}
			}
			if !changed {
				continue
			}
			rec.Count = int64(len(rec.SandboxIDs))
			if rec.Count == 0 {
				if err := b.Delete(item.k); err != nil {
					return err
				}
				res.RecordsDeleted++
			} else {
				if err := putRecord(b, item.k, rec); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return res, err
}

// AllRecords returns all records in the store.  Primarily for diagnostics.
func (s *Store) AllRecords() (map[string]RefCountRecord, error) {

	result := make(map[string]RefCountRecord)
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BucketName))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec RefCountRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			if rec.SandboxIDs == nil {
				rec.SandboxIDs = make(map[string]struct{})
			}
			result[string(k)] = rec
			return nil
		})
	})
	return result, err
}
