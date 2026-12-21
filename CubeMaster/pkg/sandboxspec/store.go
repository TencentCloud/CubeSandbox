// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package sandboxspec persists the canonical create-time spec of a sandbox.
//
// Motivation: when control-plane flows (e.g. snapshot create) need to act on
// a running sandbox, they previously required the caller to re-supply the
// original CreateCubeSandboxReq. That broke encapsulation and pushed easy
// drift onto the caller. Persisting the canonical spec on create-success and
// removing it on destroy-success gives the control plane a single source of
// truth keyed by sandbox_id.
package sandboxspec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	// createdAtCache memoizes the immutable sandbox creation time. Only the
	// read paths fill it, so every value is exactly what the durable row
	// holds; the LRU cap keeps the footprint bounded when a destroy or an
	// out-of-process purge never reaches Delete.
	createdAtCache = newCreatedAtMemo(createdAtCacheSize)

	// ErrSandboxSpecNotFound is returned when no spec is registered for the sandbox.
	ErrSandboxSpecNotFound = errors.New("sandbox spec not found")
	// ErrSandboxSpecStoreNotReady is returned when Init has not been called.
	ErrSandboxSpecStoreNotReady = errors.New("sandbox spec store is not initialized")
	// ErrSandboxNameInUse reports that the requested stable routing name is
	// held by a live sandbox. Wrapped errors carry the owner sandbox_id.
	ErrSandboxNameInUse = errors.New("sandbox name already in use")
)

var (
	dbMu sync.RWMutex
	db   *gorm.DB
)

// Init wires the shared gorm handle and ensures the underlying table exists.
// It is idempotent and safe to call multiple times.
func Init(client *gorm.DB) error {
	if client == nil {
		return errors.New("sandboxspec.Init: nil db")
	}
	// Schema for t_cube_sandbox_spec is owned by pkgs/cubedb/migrate and
	// applied at startup before Init runs; here we only cache the handle.
	dbMu.Lock()
	db = client
	dbMu.Unlock()
	return nil
}

func getDB() *gorm.DB {
	dbMu.RLock()
	defer dbMu.RUnlock()
	return db
}

// IsReady reports whether the store has a usable db handle.
func IsReady() bool {
	return getDB() != nil
}

// PutOptions controls per-record metadata flags. Most callers should
// construct it via PutSandboxSpec; the explicit type makes "backfilled"
// flag impossible to forget.
type PutOptions struct {
	HostID     string
	HostIP     string
	Backfilled bool
}

// Put records (or refreshes) the canonical spec for sandboxID. The request
// is canonicalized before storage to remove transient fields (InsId,
// nested Request envelope) so the stored value is deterministic.
//
// The original sandbox creation flow MUST NOT fail if Put fails - callers
// should log and proceed, as the spec store is recovery-friendly: a missing
// record is later detected and backfilled best-effort.
func Put(ctx context.Context, sandboxID string, req *sandboxtypes.CreateCubeSandboxReq, opts PutOptions) error {
	err := doPut(ctx, sandboxID, req, opts)
	if err != nil {
		recordPersistFailure(persistFailureReason(err))
	}
	return err
}

func doPut(ctx context.Context, sandboxID string, req *sandboxtypes.CreateCubeSandboxReq, opts PutOptions) error {
	client := getDB()
	if client == nil {
		return ErrSandboxSpecStoreNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" || req == nil {
		return errors.New("sandboxspec.Put: sandbox_id and req are required")
	}
	canonical, err := CanonicalizeRequest(req)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(canonical)
	if err != nil {
		return err
	}
	templateID := ""
	if canonical.Annotations != nil {
		templateID = strings.TrimSpace(canonical.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	}
	backend := ""
	if normalized, ok, err := constants.OptionalSnapshotBackend(canonical.Backend); err == nil && ok {
		backend = normalized
		canonical.Backend = normalized
		if canonical.Annotations == nil {
			canonical.Annotations = map[string]string{}
		}
		canonical.Annotations[constants.CubeAnnotationStorageBackend] = normalized
		payload, err = json.Marshal(canonical)
		if err != nil {
			return err
		}
	}
	rec := &models.SandboxSpec{
		SandboxID:    sandboxID,
		TemplateID:   templateID,
		InstanceType: canonical.InstanceType,
		NetworkType:  canonical.NetworkType,
		HostID:       strings.TrimSpace(opts.HostID),
		HostIP:       strings.TrimSpace(opts.HostIP),
		RequestJSON:  string(payload),
		Backend:      backend,
		Backfilled:   opts.Backfilled,
	}
	// Optional stable routing name (issue #2005). Empty means "not specified"
	// and is stored as NULL so the name_key generated column (and its unique
	// index) never sees empty-string collisions across unnamed sandboxes.
	if name := strings.TrimSpace(canonical.Name); name != "" {
		rec.Name = &name
	}
	// Dialect-safe write: plain INSERT first (one roundtrip on the hot create
	// path), falling back to a targeted UPDATE keyed on sandbox_id when that
	// id already exists. We deliberately avoid GORM's OnConflict here: MySQL
	// ignores Columns and emits INSERT ... ON DUPLICATE KEY UPDATE, which
	// fires on ANY unique-key violation - including uk_sandbox_spec_name - and
	// would silently overwrite the existing owner's row instead of surfacing
	// the name conflict as a duplicate-key error.
	//
	// gorm.Model's auto-managed id/created_at columns are never updated:
	//   - id is preserved on the update path (WHERE sandbox_id = ?),
	//   - created_at is preserved (only set on the initial insert).
	newSession := func() *gorm.DB {
		return client.WithContext(ctx).Table(constants.SandboxSpecTableName)
	}
	err = newSession().Create(rec).Error
	if err == nil {
		return nil
	}
	if isSandboxNameUniqueViolation(err) {
		return fmt.Errorf("%w: %v", ErrSandboxNameInUse, err)
	}
	if !isDuplicateKeyViolation(err) {
		return err
	}
	res := newSession().Where("sandbox_id = ?", sandboxID).Updates(map[string]any{
		"template_id":   rec.TemplateID,
		"instance_type": rec.InstanceType,
		"network_type":  rec.NetworkType,
		"host_id":       rec.HostID,
		"host_ip":       rec.HostIP,
		"request_json":  rec.RequestJSON,
		"backend":       rec.Backend,
		"backfilled":    rec.Backfilled,
		"name":          rec.Name,
		"updated_at":    time.Now(),
	})
	if res.Error != nil {
		if isSandboxNameUniqueViolation(res.Error) {
			return fmt.Errorf("%w: %v", ErrSandboxNameInUse, res.Error)
		}
		return res.Error
	}
	if res.RowsAffected == 0 {
		// MySQL reports 0 when the row exists and the values are unchanged;
		// distinguish that from the row disappearing between INSERT and UPDATE.
		var count int64
		if err := newSession().Where("sandbox_id = ?", sandboxID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			err = newSession().Create(rec).Error
			if err != nil && isSandboxNameUniqueViolation(err) {
				return fmt.Errorf("%w: %v", ErrSandboxNameInUse, err)
			}
			return err
		}
	}
	return nil
}

// isDuplicateKeyViolation reports whether err is a unique/duplicate key
// violation from any supported dialect (MySQL, PostgreSQL, SQLite).
func isDuplicateKeyViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") || strings.Contains(msg, "unique")
}

func isSandboxNameUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "duplicate") && !strings.Contains(msg, "unique") && !strings.Contains(msg, "constraint") {
		return false
	}
	return strings.Contains(msg, "uk_sandbox_spec_name") || strings.Contains(msg, "name_key")
}

// persistFailureReason classifies a Put error into a low-cardinality metric
// label. Unknown errors collapse to "db_error" so the metric never explodes
// in cardinality on transient gorm/network errors.
func persistFailureReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrSandboxSpecStoreNotReady):
		return "store_not_ready"
	case strings.Contains(err.Error(), "sandbox_id and req are required"):
		return "invalid_input"
	case strings.Contains(err.Error(), "json"):
		return "marshal_error"
	default:
		return "db_error"
	}
}

// Get returns a deep copy of the canonical request for sandboxID.
func Get(ctx context.Context, sandboxID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, errors.New("sandboxspec.Get: sandbox_id is required")
	}
	var rec models.SandboxSpec
	if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Where("sandbox_id = ?", sandboxID).First(&rec).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSandboxSpecNotFound
		}
		return nil, err
	}
	return decodeSpec(&rec)
}

// GetCreatedAt returns the durable creation time of the sandbox spec. The
// timestamp is set on first insert and preserved on later upserts, so it
// matches the sandbox creation time for normally-created sandboxes. For
// backfilled specs it is the backfill time.
//
// Reads populate the memo; writes do not, because an upsert cannot tell
// whether it inserted the row or merely refreshed it.
func GetCreatedAt(ctx context.Context, sandboxID string) (time.Time, error) {
	client := getDB()
	if client == nil {
		return time.Time{}, ErrSandboxSpecStoreNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return time.Time{}, errors.New("sandboxspec.GetCreatedAt: sandbox_id is required")
	}
	if ts, ok := createdAtCache.load(sandboxID); ok {
		return ts, nil
	}
	var rec models.SandboxSpec
	if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Select("created_at").Where("sandbox_id = ?", sandboxID).First(&rec).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return time.Time{}, ErrSandboxSpecNotFound
		}
		return time.Time{}, err
	}
	createdAtCache.store(sandboxID, rec.CreatedAt)
	return rec.CreatedAt, nil
}

// GetCreatedAtMany returns the durable creation time for every id that has a
// spec row; ids without one are absent from the result. It exists so the list
// path can carry the same creation time as the detail path without one query
// per sandbox. A query error stops further batches and returns the values
// collected so far together with the error.
func GetCreatedAtMany(ctx context.Context, sandboxIDs []string) (map[string]time.Time, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	ids := uniqueTrimmedIDs(sandboxIDs)
	out := make(map[string]time.Time, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	batchSize := getManyBatchSize
	if batchSize <= 0 {
		batchSize = 500
	}
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		var recs []models.SandboxSpec
		if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
			Select("sandbox_id", "created_at").
			Where("sandbox_id IN ?", ids[start:end]).Find(&recs).Error; err != nil {
			return out, err
		}
		for i := range recs {
			if recs[i].CreatedAt.IsZero() {
				continue
			}
			out[recs[i].SandboxID] = recs[i].CreatedAt
			createdAtCache.store(recs[i].SandboxID, recs[i].CreatedAt)
		}
	}
	return out, nil
}

// getManyBatchSize bounds one IN list. Tests lower it to exercise batching.
var getManyBatchSize = 500

// GetMany returns the canonical requests for the given sandbox ids. Ids
// without a spec are absent from the result; a row that fails to decode is
// skipped rather than failing the whole batch. A query error stops further
// batches and returns the rows already decoded together with the error.
func GetMany(ctx context.Context, sandboxIDs []string) (map[string]*sandboxtypes.CreateCubeSandboxReq, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	ids := uniqueTrimmedIDs(sandboxIDs)
	out := make(map[string]*sandboxtypes.CreateCubeSandboxReq, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	batchSize := getManyBatchSize
	if batchSize <= 0 {
		batchSize = 500
	}
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		var recs []models.SandboxSpec
		if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
			Where("sandbox_id IN ?", ids[start:end]).Find(&recs).Error; err != nil {
			return out, err
		}
		for i := range recs {
			req, err := decodeSpec(&recs[i])
			if err != nil {
				continue
			}
			out[recs[i].SandboxID] = req
		}
	}
	return out, nil
}

func uniqueTrimmedIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func decodeSpec(rec *models.SandboxSpec) (*sandboxtypes.CreateCubeSandboxReq, error) {
	if rec == nil {
		return nil, errors.New("sandboxspec: nil record")
	}
	out := &sandboxtypes.CreateCubeSandboxReq{}
	if err := json.Unmarshal([]byte(rec.RequestJSON), out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Backend) == "" && strings.TrimSpace(rec.Backend) != "" {
		out.Backend = rec.Backend
	}
	return out, nil
}

// GetAnnotations returns a copy of the persisted request annotations without
// decoding the rest of the sandbox create request.
func GetAnnotations(ctx context.Context, sandboxID string) (map[string]string, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, errors.New("sandboxspec.GetAnnotations: sandbox_id is required")
	}
	var rec struct {
		RequestJSON string `gorm:"column:request_json"`
	}
	if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Select("request_json").Where("sandbox_id = ?", sandboxID).First(&rec).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSandboxSpecNotFound
		}
		return nil, err
	}
	var stored struct {
		Annotations map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal([]byte(rec.RequestJSON), &stored); err != nil {
		return nil, err
	}
	if len(stored.Annotations) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(stored.Annotations))
	for key, value := range stored.Annotations {
		out[key] = value
	}
	return out, nil
}

// GetByName returns the live spec holding the given stable routing name
// (issue #2005), or ErrSandboxSpecNotFound when the name is free. GORM's
// soft-delete scoping hides tombstones automatically, so a destroyed
// sandbox's name reads as available here even before the tombstone purge
// runs; concurrent creates are still serialized by the name_key unique
// index at write time.
func GetByName(ctx context.Context, name string) (*models.SandboxSpec, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("sandboxspec.GetByName: name is required")
	}
	var rec models.SandboxSpec
	err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Where("name = ?", name).
		First(&rec).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSandboxSpecNotFound
		}
		return nil, err
	}
	return &rec, nil
}

// Delete removes the spec record for sandboxID. Missing records are a no-op.
func Delete(ctx context.Context, sandboxID string) error {
	client := getDB()
	if client == nil {
		return ErrSandboxSpecStoreNotReady
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return errors.New("sandboxspec.Delete: sandbox_id is required")
	}
	err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Where("sandbox_id = ?", sandboxID).
		Delete(&models.SandboxSpec{}).Error
	if err == nil {
		createdAtCache.delete(sandboxID)
	}
	return err
}

// CanonicalizeRequest strips transient fields that are not part of the
// long-term spec (debug host pinning, request envelope). Timeout is kept:
// the never-timeout marker (-1) is the only signal that can distinguish a
// true never-timeout from a failed deadline lookup on the query path, and
// callers must treat it as create-time state - when the sandbox's timeout
// later changes, the persisted value goes stale and degrades any derived
// answer to the safe "unknown".
// Annotation/label maps are forced to non-nil so JSON encoding is stable.
//
// SnapshotDir is preserved: it influences how cubelet persists snapshot
// metadata and downstream snapshot-create flows need it to round-trip.
//
// v4: per-invocation runtime snapshot/AppSnapshot physical-binding annotations
// are stripped before persisting. These are populated on the wire when the
// caller asks to restore-from-snapshot or restore-from-template (cubelet is
// the authority for the underlying physical refs); they MUST NOT bleed into
// later snapshots taken of the resulting sandbox or into stored template
// requests, otherwise the next snapshot would carry a stale physical binding
// that no longer matches the new sandbox's catalog entry.
func CanonicalizeRequest(req *sandboxtypes.CreateCubeSandboxReq) (*sandboxtypes.CreateCubeSandboxReq, error) {
	if req == nil {
		return nil, errors.New("nil req")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	out := &sandboxtypes.CreateCubeSandboxReq{}
	if err := json.Unmarshal(payload, out); err != nil {
		return nil, err
	}
	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	out.InsId = ""
	out.InsIp = ""
	out.Request = nil
	stripTransientSnapshotAnnotations(out.Annotations)
	// Never persist plugin private_data in the canonical spec; create/resume resolves it from the volume record.
	delete(out.Annotations, cubeboxv1.AnnotationPluginVolumeSources)
	return out, nil
}

// stripTransientSnapshotAnnotations removes runtime-only snapshot binding
// annotations from a canonicalized request. Logical id markers
// (CubeAnnotationAppSnapshotTemplateID) are intentionally retained because
// they describe the long-term provenance of the sandbox; only per-invocation
// transient binding values are stripped.
//
// v5: physical memory volume annotations (CubeAnnotation{App,Runtime}Snapshot*MemoryVol/MemoryKind/MemoryDev)
// no longer exist as constants — Cubelet's local snapshot catalog is the
// single source of truth for physical refs and is keyed by logical id.
func stripTransientSnapshotAnnotations(annotations map[string]string) {
	if annotations == nil {
		return
	}
	delete(annotations, constants.CubeAnnotationDesiredSandboxID)
	delete(annotations, constants.CubeAnnotationRuntimeSnapshotID)
	delete(annotations, constants.CubeAnnotationRuntimeSnapshotAttachedAt)
	// Cross-node rebuild markers are per-invocation. The durable restart
	// bookkeeping lives in t_cube_sandbox_status, so keeping them here would
	// make the next evacuation replay a stale generation.
	delete(annotations, constants.CubeAnnotationRootfsGeneration)
	delete(annotations, constants.CubeAnnotationRestoreRootfsOnly)
}

// UpdatePlacement rewrites the node recorded for a sandbox that moved without
// a create, so the node-sandbox inventory reads where it actually runs.
// Missing rows are not an error; a later Put backfills.
func UpdatePlacement(ctx context.Context, sandboxID, hostID, hostIP string) error {
	client := getDB()
	if client == nil {
		return ErrSandboxSpecStoreNotReady
	}
	return updatePlacementWithDB(ctx, client, sandboxID, hostID, hostIP)
}

// UpdatePlacementTx applies UpdatePlacement on a caller-owned transaction.
func UpdatePlacementTx(ctx context.Context, tx *gorm.DB, sandboxID, hostID, hostIP string) error {
	if tx == nil {
		return ErrSandboxSpecStoreNotReady
	}
	return updatePlacementWithDB(ctx, tx, sandboxID, hostID, hostIP)
}

func updatePlacementWithDB(ctx context.Context, db *gorm.DB, sandboxID, hostID, hostIP string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return errors.New("sandboxspec.UpdatePlacement: sandbox_id is required")
	}
	return db.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Where("sandbox_id = ?", sandboxID).
		Updates(map[string]any{
			"host_id": strings.TrimSpace(hostID),
			"host_ip": strings.TrimSpace(hostIP),
		}).Error
}

// SpecRow is the control-plane inventory projection of one sandbox spec.
type SpecRow struct {
	SandboxID    string
	TemplateID   string
	InstanceType string
	HostID       string
	HostIP       string
	Backend      string
}

// ListByHost returns every spec attributed to a node, ordered by creation
// time. It backs the node-sandbox inventory and the evacuator's plan.
func ListByHost(ctx context.Context, hostID string) ([]SpecRow, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	var recs []models.SandboxSpec
	if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Where("host_id = ?", strings.TrimSpace(hostID)).
		Order("created_at ASC").
		Find(&recs).Error; err != nil {
		return nil, err
	}
	out := make([]SpecRow, 0, len(recs))
	for i := range recs {
		out = append(out, SpecRow{
			SandboxID:    recs[i].SandboxID,
			TemplateID:   recs[i].TemplateID,
			InstanceType: recs[i].InstanceType,
			HostID:       recs[i].HostID,
			HostIP:       recs[i].HostIP,
			Backend:      recs[i].Backend,
		})
	}
	return out, nil
}

// Placement is the node recorded for a spec row.
type Placement struct {
	HostID string
	HostIP string
	Found  bool
}

// GetPlacement returns the node recorded for a sandbox without decoding its
// request. It is the cheap read the ownership batch and inventory use.
func GetPlacement(ctx context.Context, sandboxID string) (Placement, error) {
	client := getDB()
	if client == nil {
		return Placement{}, ErrSandboxSpecStoreNotReady
	}
	var rec models.SandboxSpec
	err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Select("host_id", "host_ip").
		Where("sandbox_id = ?", strings.TrimSpace(sandboxID)).
		First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Placement{}, nil
	}
	if err != nil {
		return Placement{}, err
	}
	return Placement{HostID: rec.HostID, HostIP: rec.HostIP, Found: true}, nil
}

// BatchGetPlacement returns the recorded placement for each sandbox in
// sandboxIDs in a single query.
func BatchGetPlacement(ctx context.Context, sandboxIDs []string) (map[string]Placement, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	out := make(map[string]Placement, len(sandboxIDs))
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	var recs []models.SandboxSpec
	if err := client.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Select("sandbox_id", "host_id", "host_ip").
		Where("sandbox_id IN ?", sandboxIDs).
		Find(&recs).Error; err != nil {
		return nil, err
	}
	for i := range recs {
		out[recs[i].SandboxID] = Placement{
			HostID: recs[i].HostID,
			HostIP: recs[i].HostIP,
			Found:  true,
		}
	}
	return out, nil
}

// VolumeIDs returns the plugin volume names a stored create request references,
// de-duplicated and sorted. It is best-effort: a volume we cannot prove stays
// out of the list, so callers must not treat an empty result as proof that the
// sandbox holds no volumes.
func VolumeIDs(spec *sandboxtypes.CreateCubeSandboxReq) []string {
	if spec == nil {
		return nil
	}
	const pluginVolumeMountsAnnotation = "plugin-volume-mounts"
	var ids []string
	var mounts []struct {
		Name string `json:"name"`
	}
	if raw := strings.TrimSpace(spec.Annotations[pluginVolumeMountsAnnotation]); raw != "" {
		if json.Unmarshal([]byte(raw), &mounts) == nil {
			for _, m := range mounts {
				if name := strings.TrimSpace(m.Name); name != "" {
					ids = append(ids, name)
				}
			}
		}
	}
	for _, v := range spec.Volumes {
		if v != nil && (v.VolumeSource == nil || v.VolumeSource.PluginVolume != nil) {
			if name := strings.TrimSpace(v.Name); name != "" {
				ids = append(ids, name)
			}
		}
	}
	sort.Strings(ids)
	out := ids[:0]
	for _, id := range ids {
		if len(out) == 0 || out[len(out)-1] != id {
			out = append(out, id)
		}
	}
	return out
}

// UnreferencedVolumeIDs returns candidates no remaining spec on hostID references;
// ignoredSandboxIDs skip sandboxes, ignoredVolumes skip specific volumes.
func UnreferencedVolumeIDs(ctx context.Context, hostID string, candidates, ignoredSandboxIDs []string, ignoredVolumes map[string]map[string]struct{}) ([]string, error) {
	client := getDB()
	if client == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	return unreferencedVolumeIDs(ctx, client, hostID, candidates, ignoredSandboxIDs, ignoredVolumes)
}

// LockHostSpecsTx locks the spec rows attributed to hostID until tx ends.
// Movers take it before updating their own row, so release decisions serialize.
func LockHostSpecsTx(ctx context.Context, tx *gorm.DB, hostID string) error {
	if tx == nil {
		return ErrSandboxSpecStoreNotReady
	}
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return nil
	}
	var rows []models.SandboxSpec
	return tx.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("sandbox_id").
		Where("host_id = ? AND deleted_at IS NULL", hostID).
		Order("sandbox_id").
		Find(&rows).Error
}

// UnreferencedVolumeIDsTx is UnreferencedVolumeIDs on a caller-owned transaction.
func UnreferencedVolumeIDsTx(ctx context.Context, tx *gorm.DB, hostID string, candidates, ignoredSandboxIDs []string, ignoredVolumes map[string]map[string]struct{}) ([]string, error) {
	if tx == nil {
		return nil, ErrSandboxSpecStoreNotReady
	}
	return unreferencedVolumeIDs(ctx, tx, hostID, candidates, ignoredSandboxIDs, ignoredVolumes)
}

func unreferencedVolumeIDs(ctx context.Context, db *gorm.DB, hostID string, candidates, ignoredSandboxIDs []string, ignoredVolumes map[string]map[string]struct{}) ([]string, error) {
	hostID = strings.TrimSpace(hostID)
	candidates = uniqueTrimmedIDs(candidates)
	if hostID == "" || len(candidates) == 0 {
		return nil, nil
	}
	var rows []models.SandboxSpec
	if err := db.WithContext(ctx).Table(constants.SandboxSpecTableName).
		Where("host_id = ? AND deleted_at IS NULL", hostID).Find(&rows).Error; err != nil {
		return nil, err
	}
	ignored := make(map[string]struct{}, len(ignoredSandboxIDs))
	for _, id := range ignoredSandboxIDs {
		if id = strings.TrimSpace(id); id != "" {
			ignored[id] = struct{}{}
		}
	}
	referenced := make(map[string]struct{})
	for i := range rows {
		id := rows[i].SandboxID
		if _, skip := ignored[id]; skip {
			continue
		}
		req, err := decodeSpec(&rows[i])
		if err != nil {
			return nil, fmt.Errorf("sandboxspec.UnreferencedVolumeIDs: unreadable spec %s on %s", id, hostID)
		}
		for _, vol := range VolumeIDs(req) {
			if _, skip := ignoredVolumes[id][vol]; skip {
				continue
			}
			referenced[vol] = struct{}{}
		}
	}
	out := make([]string, 0, len(candidates))
	for _, id := range candidates {
		if _, ok := referenced[id]; !ok {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}
