// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/remotestatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	DefaultTemplateVersion              = "v2"
	snapshotRuntimeRefReleasedByDestroy = "sandbox destroyed"

	StatusPending        = "PENDING"
	StatusReady          = "READY"
	StatusPartiallyReady = "PARTIALLY_READY"
	StatusFailed         = "FAILED"
	StatusCreating       = "CREATING"
	StatusDeleting       = "DELETING"
	StatusDeleted        = "DELETED"

	TemplateKindTemplate = "template"
	TemplateKindSnapshot = "snapshot"

	StorageBackendCow = "cubecow"

	ReplicaStatusReady  = "READY"
	ReplicaStatusFailed = "FAILED"

	ReplicaPhasePending      = "PENDING"
	ReplicaPhaseDistributing = "DISTRIBUTING"
	ReplicaPhaseDistributed  = "DISTRIBUTED"
	ReplicaPhaseSnapshotting = "SNAPSHOTTING"
	ReplicaPhaseReady        = "READY"
	ReplicaPhaseFailed       = "FAILED"
	ReplicaPhaseCleaning     = "CLEANING"

	CompatStatusOK      = "OK"
	CompatStatusStale   = "STALE"
	CompatStatusUnknown = "UNKNOWN"
	CompatStatusMissing = "MISSING"

	CompatPolicyStrict    = "STRICT"
	CompatPolicyGuestOnly = "GUEST_ONLY"
)

var (
	ErrTemplateStoreNotInitialized = errors.New("template store is not initialized")
	ErrTemplateNotFound            = errors.New("template not found")
	// ErrTemplateImageJobNotFound is the domain-level "no such build job".
	// Handlers must be able to answer NotFound without importing gorm, so the
	// repository translates gorm.ErrRecordNotFound into this.
	ErrTemplateImageJobNotFound  = errors.New("template image job not found")
	ErrTemplateIDRequired        = errors.New("template id is required")
	ErrInvalidCommitOverride     = errors.New("invalid commit create_request override")
	ErrTemplateHasNoReadyReplica = sandbox.ErrTemplateHasNoReadyReplica
	ErrNoTemplateNodes           = errors.New("no healthy nodes available for template creation")
	ErrDuplicateTemplate         = errors.New("template already exists")
	ErrTemplateAttemptInProgress = errors.New("template attempt is already in progress")
	// ErrSnapshotExpired rejects new use (fork/rollback) of a TTL-expired
	// snapshot before the reconciler tombstones it.
	ErrSnapshotExpired              = errors.New("snapshot has expired")
	ErrAliasNotApplicableToSnapshot = errors.New("alias is not applicable to snapshot")
	ErrInvalidAlias                 = errors.New("alias is invalid")
	ErrInvalidSnapshotName          = errors.New("snapshot name is invalid")
	ErrTemplateNotReady             = errors.New("template is not ready")
	// ErrFilesystemOnlyRollback rejects a rollback whose target snapshot has no
	// guest memory. Rollback restores memory, so the artifact cannot satisfy
	// it; creating a new sandbox from the snapshot is the supported path.
	ErrFilesystemOnlyRollback = errors.New("snapshot is filesystem-only and cannot be rolled back")
	// ErrFilesystemOnlySharedVolume rejects an fs-only snapshot of a sandbox
	// with writable plugin volumes: the snapshot only contains the rootfs.
	ErrFilesystemOnlySharedVolume = errors.New("filesystem-only snapshots do not support writable plugin volumes")
)

type localStore struct {
	db     *gorm.DB
	dbAddr string
}

var (
	store     = &localStore{}
	storeOnce sync.Once
)

// ReplicaStatus is the master-side, control-plane view of a template replica
// on a given node. v5: physical fields (rootfs_vol, memory_vol, snapshot_path,
// meta_dir, build_rootfs_vol, rootfs_kind, memory_kind, rootfs_dev,
// memory_dev) were removed because Cubelet's local snapshot catalog is the
// single source of truth, queried by templateID/snapshotID at restore/cleanup
// time.
type ReplicaStatus struct {
	buildTail *buildTail // transient until the terminal job update

	NodeID              string `json:"node_id"`
	NodeIP              string `json:"node_ip"`
	OriginHostFactsJSON string `json:"-"`
	OriginMachineType   string `json:"-"`
	TemplateVariantID   string `json:"template_variant_id,omitempty"`
	InstanceType        string `json:"instance_type,omitempty"`
	Spec                string `json:"spec,omitempty"`
	Status              string `json:"status"`
	Phase               string `json:"phase,omitempty"`
	ArtifactID          string `json:"artifact_id,omitempty"`
	LastJobID           string `json:"last_job_id,omitempty"`
	LastErrorPhase      string `json:"last_error_phase,omitempty"`
	CleanupRequired     bool   `json:"cleanup_required,omitempty"`
	ErrorMessage        string `json:"error_message,omitempty"`
	GuestImageVersion   string `json:"guest_image_version,omitempty"`
	AgentVersion        string `json:"agent_version,omitempty"`
	KernelVersion       string `json:"kernel_version,omitempty"`
	ShimVersion         string `json:"shim_version,omitempty"`
	CompatStatus        string `json:"compat_status,omitempty"`
	CompatPolicy        string `json:"compat_policy,omitempty"`
	CompatCheckedUnix   int64  `json:"compat_checked_unix,omitempty"`
}

type TemplateInfo struct {
	TemplateID                string          `json:"template_id"`
	InstanceType              string          `json:"instance_type,omitempty"`
	Version                   string          `json:"version,omitempty"`
	Status                    string          `json:"status"`
	Kind                      string          `json:"kind,omitempty"`
	OriginSandboxID           string          `json:"origin_sandbox_id,omitempty"`
	OriginNodeID              string          `json:"origin_node_id,omitempty"`
	OriginHostFactsJSON       string          `json:"origin_host_facts_json,omitempty"`
	DisplayName               string          `json:"display_name,omitempty"`
	StorageBackend            string          `json:"storage_backend,omitempty"`
	Backend                   string          `json:"backend,omitempty"`
	RootfsSizeBytesAtSnapshot uint64          `json:"rootfs_size_bytes_at_snapshot,omitempty"`
	LastError                 string          `json:"last_error,omitempty"`
	CreatedAt                 string          `json:"created_at,omitempty"`
	ImageInfo                 string          `json:"image_info,omitempty"`
	JobID                     string          `json:"job_id,omitempty"`
	Replicas                  []ReplicaStatus `json:"replicas,omitempty"`
	ConfiguredQos             *qos.Config     `json:"configured_qos,omitempty"`

	// CubeEgress CA bake metadata, surfaced for ops triage. Populated
	// from the RootfsArtifact row pointed to by the first replica.
	// All replicas of one template share the same artifact, so a
	// single lookup covers them. Empty/zero on legacy templates that
	// were built before the CA feature existed.
	CubeEgressCABaked          bool   `json:"cube_egress_ca_baked,omitempty"`
	CubeEgressCAFingerprint    string `json:"cube_egress_ca_fingerprint,omitempty"`
	CubeEgressCATargetsWritten int    `json:"cube_egress_ca_targets_written,omitempty"`
}

func templateInfoFromDefinition(def models.TemplateDefinition) TemplateInfo {
	info := TemplateInfo{
		TemplateID:                def.TemplateID,
		InstanceType:              def.InstanceType,
		Version:                   def.Version,
		Status:                    def.Status,
		Kind:                      def.Kind,
		OriginSandboxID:           def.OriginSandboxID,
		OriginNodeID:              def.OriginNodeID,
		OriginHostFactsJSON:       def.OriginHostFactsJSON,
		DisplayName:               def.DisplayName,
		StorageBackend:            def.StorageBackend,
		Backend:                   def.StorageBackend,
		RootfsSizeBytesAtSnapshot: def.RootfsSizeBytesAtSnapshot,
		LastError:                 def.LastError,
	}
	info.ConfiguredQos = configuredQosFromCreateRequestJSON(def.RequestJSON)
	return info
}

type replicaRunOptions struct {
	variantID  string
	ArtifactID string
	JobID      string
	TrackBuild bool // only the active create/redo owner, never background repair
}

type definitionCreateOptions struct {
	Kind                      string
	OriginSandboxID           string
	OriginNodeID              string
	OriginHostFactsJSON       string
	DisplayName               string
	StorageBackend            string
	RootfsSizeBytesAtSnapshot uint64
}

// TemplateListOptions controls pagination of ListTemplatesWithOptions.
// A zero value returns the full list (backwards compatible).
type TemplateListOptions struct {
	Limit  int
	Offset int
}

// TemplateListResult carries the requested page plus the total entry count
// measured before slicing, so paged clients can compute page counts.
type TemplateListResult struct {
	Templates []TemplateInfo
	Total     int
}

// ListTemplates returns all templates (backwards compatible).
func ListTemplates(ctx context.Context) ([]TemplateInfo, error) {
	result, err := ListTemplatesWithOptions(ctx, TemplateListOptions{})
	if err != nil {
		return nil, err
	}
	return result.Templates, nil
}

// ListTemplatesWithOptions returns templates with optional limit/offset paging
// over a totally ordered list, so pages concatenate to the unpaged result.
func ListTemplatesWithOptions(ctx context.Context, opts TemplateListOptions) (*TemplateListResult, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	infos, err := listTemplatesCached(ctx)
	if err != nil {
		return nil, err
	}
	total := len(infos)
	if opts.Limit <= 0 && opts.Offset <= 0 {
		return &TemplateListResult{Templates: infos, Total: total}, nil
	}
	return &TemplateListResult{Templates: sliceTemplateInfos(infos, opts), Total: total}, nil
}

// listTemplatesCached serves the aggregate list from the query cache on a hit
// and falls back to the DB query, which re-populates the cache.
func listTemplatesCached(ctx context.Context) ([]TemplateInfo, error) {
	if cached, ok := getCachedTemplateList(); ok {
		return cached, nil
	}
	return listTemplatesFromDB(ctx)
}

// sliceTemplateInfos clamps offset/limit so out-of-range paging returns an
// empty page instead of erroring; a non-positive limit keeps the tail intact.
func sliceTemplateInfos(infos []TemplateInfo, opts TemplateListOptions) []TemplateInfo {
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= len(infos) {
		return []TemplateInfo{}
	}
	infos = infos[offset:]
	if opts.Limit > 0 && opts.Limit < len(infos) {
		infos = infos[:opts.Limit]
	}
	return infos
}

// listTemplatesFromDB is the uncached ListTemplates implementation. Called by
// ListTemplates on a cache miss and by the backstop refresh goroutine (which
// must bypass the cache to avoid a self-hit). Re-caches the result before
// returning so the next read hits the cache.
func listTemplatesFromDB(ctx context.Context) ([]TemplateInfo, error) {
	var defs []models.TemplateDefinition
	if err := store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).
		Order("updated_at desc, template_id asc").Find(&defs).Error; err != nil {
		return nil, err
	}
	// Only CREATE/REDO jobs carry the source image identity used for display.
	// A COMMIT/MIGRATE/snapshot row carries no source image ref, and a MIGRATE
	// row would otherwise win the attempt_no ordering and blank image_info.
	var jobs []models.TemplateImageJob
	if err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("operation IN ?", createRedoJobOperations).
		Order("template_id asc, attempt_no desc, id desc").Find(&jobs).Error; err != nil {
		return nil, err
	}
	latestJobByTemplateID := make(map[string]*models.TemplateImageJob, len(jobs))
	for i := range jobs {
		job := &jobs[i]
		if _, exists := latestJobByTemplateID[job.TemplateID]; exists {
			continue
		}
		latestJobByTemplateID[job.TemplateID] = job
	}

	hiddenIDs, err := hiddenSnapshotIDs(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]TemplateInfo, 0, len(defs))
	for _, def := range defs {
		// Pause-produced snaps are internal Resume artifacts (Kind=pause_snapshot).
		// Keep them out of template/snapshot list surfaces.
		if strings.EqualFold(strings.TrimSpace(def.Kind), pausesnap.KindPauseSnapshot) {
			continue
		}
		if _, skip := hiddenIDs[def.TemplateID]; skip {
			continue
		}
		imageInfo := extractImageInfoFromRequestJSON(def.RequestJSON)
		if latestJob := latestJobByTemplateID[def.TemplateID]; latestJob != nil {
			if jobImageInfo := composeImageInfo(latestJob.SourceImageRef, latestJob.SourceImageDigest); jobImageInfo != "" {
				imageInfo = jobImageInfo
			}
		}
		info := templateInfoFromDefinition(def)
		info.CreatedAt = formatUTCRFC3339(def.CreatedAt)
		info.ImageInfo = imageInfo
		if latestJob := latestJobByTemplateID[def.TemplateID]; latestJob != nil {
			info.JobID = latestJobIDFromJob(latestJob)
		}
		out = append(out, info)
	}
	seen := make(map[string]struct{}, len(out))
	for _, item := range out {
		seen[item.TemplateID] = struct{}{}
	}
	for _, job := range jobs {
		if _, ok := seen[job.TemplateID]; ok {
			continue
		}
		if _, skip := hiddenIDs[job.TemplateID]; skip {
			continue
		}
		out = append(out, templateInfoFromJob(&job))
		seen[job.TemplateID] = struct{}{}
	}
	setTemplateListCache(out)
	return out, nil
}

// hiddenSnapshotIDs returns DELETED/DELETING snapshot IDs so ListTemplates
// can omit leftover definition or job rows for the same id.
func hiddenSnapshotIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := listSnapshotRecordsByStatus(ctx, StatusDeleted, StatusDeleting)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(rows))
	for _, rec := range rows {
		out[rec.SnapshotID] = struct{}{}
	}
	return out, nil
}

// errIfHiddenSnapshot returns ErrTemplateNotFound when a snapshot row exists
// and rejects new use. Missing rows and an uninitialized store are ignored
// so definition/job fallbacks still run.
func errIfHiddenSnapshot(ctx context.Context, templateID string) error {
	rec, err := getSnapshotRecord(ctx, templateID)
	if err != nil {
		if errors.Is(err, ErrSnapshotNotFound) || errors.Is(err, ErrTemplateStoreNotInitialized) {
			return nil
		}
		return err
	}
	if rec != nil && snapshotRejectsNewUse(rec.Status) {
		return ErrTemplateNotFound
	}
	return nil
}

// Init boots templatecenter for CubeMaster (the in-process monolith case).
// It wires BOTH snapshot-side and template-side concerns — see
// docs/dev/templatecenter-design.md §2.3 for the ownership split.
//
// When the standalone CubeTemplateCenter process calls Init, it gets
// snapshot hooks it does not own (sandbox.SetAfterDestroySandboxSuccessHook
// etc.) which only CubeMaster should set. Use InitForTemplateCenter instead
// for that process.
func Init(ctx context.Context) error {
	return initCommon(ctx, true /* includeSnapshotSide */)
}

// InitForTemplateCenter boots templatecenter for the standalone
// CubeTemplateCenter process. Skips snapshot-side wiring (snapshot
// runtime-ref hooks, sandboxspec hooks, sandboxspec init, snapshot
// reconciler) — those belong to CubeMaster and would otherwise double-register
// hooks or leak goroutines that only CubeMaster should own.
//
// Template-side wiring kept here:
//   - store.db (the canonical handle for template_* tables)
//   - compat hooks (template compat table maintenance)
//   - warm ready template locality (so CreateSandbox can hit locality quickly)
//   - initial compat scan
//
// Artifact GC is deliberately NOT started here: its passes destroy artifacts
// on nodes over the worker (cubelet) grpc pool, which only CubeMaster
// initializes. Running it on TC would strand every candidate in
// CLEANUP_PENDING and let the reconciler backstop drop the rows while the
// node-side ext4 files leak. CubeMaster runs the GC; TC's reconciler keeps
// only the data-deletion backstop for rows CubeMaster already marked.
func InitForTemplateCenter(ctx context.Context) error {
	return initCommon(ctx, false /* includeSnapshotSide */)
}

func initCommon(ctx context.Context, includeSnapshotSide bool) error {
	_ = ctx
	if config.GetDbConfig() == nil {
		return ErrTemplateStoreNotInitialized
	}
	var initErr error
	storeOnce.Do(func() {
		// Schema is owned by pkgs/cubedb/migrate and applied in main.go
		// before any business package Init runs; here we only attach to
		// the existing *gorm.DB.
		store.db = db.Init(config.GetDbConfig())
		store.dbAddr = config.GetDbConfig().Addr
		if includeSnapshotSide {
			if initErr = sandboxspec.Init(store.db); initErr != nil {
				return
			}
			if initErr = sandboxstatus.Init(store.db); initErr != nil {
				return
			}
			if initErr = snapshotsource.Init(store.db); initErr != nil {
				return
			}
			configureSnapshotRuntimeRefHooks()
			configureSandboxSpecHooks()
			sandbox.SetJFSTemplateVariantResolver(resolveReadyJFSTemplateVariant)
			sandbox.SetTemplateReplicaComponentResolver(resolveReadyTemplateReplicaComponents)
		}
		if includeSnapshotSide {
			pausesnap.Init(store.db)
		}
		configureCompatHooks()
		localcache.OnNodeRemoved = func(nodeID, nodeIP string) {
			evictSnapshotStorageState(nodeID, nodeIP)
			InvalidateCachesForDeletedNode(nodeID)
		}
		_ = localcache.RegisterTemplateCacheInvalidated(invalidateTemplateCaches)
		if warmErr := warmReadyTemplateLocality(ctx); warmErr != nil {
			log.G(ctx).Warnf("warm ready template locality fail:%v", warmErr)
		}
		if includeSnapshotSide {
			startSnapshotReconciler(ctx)
			// CubeMaster only. The stuck-job sweep replays the post-build
			// pipeline (artifact registration + distribution + template
			// definition), which is CubeMaster's responsibility -- the
			// standalone CubeTemplateCenter process must never write that
			// state, so it does not run this.
			startImageJobReconciler(ctx)
			remotestatus.Start(ctx, store.db)
			// CubeMaster only: backstop refresh for the template query caches
			// so a missed write-path invalidation never leaves stale data for
			// longer than one refresh period.
			startTemplateQueryCacheRefresh(ctx)
			// CubeMaster only: artifact GC destroys node-side ext4 files over
			// the worker (cubelet) grpc pool, which TC never initializes. See
			// InitForTemplateCenter.
			startArtifactGC(ctx)
		}
		scheduleInitialCompatScan(ctx)
	})
	return initErr
}

func resolveReadyTemplateReplicaComponents(
	ctx context.Context, templateID, nodeID, variantID string, allowAnyReady bool,
) (sandbox.ReplicaComponentVersions, bool, error) {
	if !isReady() {
		return sandbox.ReplicaComponentVersions{}, false, nil
	}
	templateID = strings.TrimSpace(templateID)
	nodeID = strings.TrimSpace(nodeID)
	variantID = strings.TrimSpace(variantID)
	query := func(extra string, args ...any) (sandbox.ReplicaComponentVersions, bool, error) {
		var r models.TemplateReplica
		q := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
			Select("guest_image_version, agent_version, kernel_version, shim_version").
			Where("template_id = ? AND status = ? AND cleanup_required = ?",
				templateID, ReplicaStatusReady, false)
		if extra != "" {
			q = q.Where(extra, args...)
		}
		err := q.Order("node_id asc").First(&r).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return sandbox.ReplicaComponentVersions{}, false, nil
		}
		if err != nil {
			return sandbox.ReplicaComponentVersions{}, false, err
		}
		return sandbox.ReplicaComponentVersions{
			GuestImage: r.GuestImageVersion,
			Agent:      r.AgentVersion,
			Kernel:     r.KernelVersion,
			Shim:       r.ShimVersion,
		}, true, nil
	}
	if variantID != "" {
		return query("template_variant_id = ?", variantID)
	}
	if nodeID != "" {
		if v, ok, err := query("node_id = ?", nodeID); err != nil || ok {
			return v, ok, err
		}
	}
	if allowAnyReady {
		return query("")
	}
	return sandbox.ReplicaComponentVersions{}, false, nil
}

func configureSnapshotRuntimeRefHooks() {
	releaseBySandboxID := func(ctx context.Context, sandboxID string) error {
		// Look up the ref before releasing so we can trigger the tombstone
		// finalizer for that snapshot afterward.
		ref, refErr := GetActiveSnapshotRuntimeRefBySandbox(ctx, sandboxID)
		if refErr != nil && !errors.Is(refErr, gorm.ErrRecordNotFound) {
			log.G(ctx).Warnf("lookup snapshot runtime ref before destroy release failed: %v", refErr)
		}
		errReleasingRefs := ReleaseSnapshotRuntimeRefsBySandbox(ctx, sandboxID, snapshotRuntimeRefReleasedByDestroy)
		errDeletingSpec := sandboxspec.Delete(ctx, sandboxID)
		// Status is best-effort. A missing row must not fail destroy.
		if errDeletingStatus := sandboxstatus.SoftDelete(ctx, sandboxID); errDeletingStatus != nil {
			log.G(ctx).Warnf("sandbox status soft delete %s: %v", sandboxID, errDeletingStatus)
		}
		if ref != nil && strings.TrimSpace(ref.SnapshotID) != "" {
			maybeFinalizeTombstone(ctx, ref.SnapshotID)
		}
		if errReleasingRefs != nil && errDeletingSpec != nil {
			return errors.Join(errReleasingRefs, errDeletingSpec)
		}
		if errReleasingRefs != nil {
			return errReleasingRefs
		}
		if errDeletingSpec != nil && !errors.Is(errDeletingSpec, sandboxspec.ErrSandboxSpecNotFound) {
			return errDeletingSpec
		}
		return nil
	}
	sandbox.SetAfterDestroySandboxSuccessHook(releaseBySandboxID)
	task.SetAfterDestroyTaskSuccessHook(releaseBySandboxID)
}

// configureSandboxSpecHooks wires sandbox create success to the canonical
// spec store. Failures are swallowed by the sandbox layer (logged only); we
// still surface them here so future callers of the hook can react.
func configureSandboxSpecHooks() {
	sandbox.SetAfterCreateSandboxSuccessHook(func(ctx context.Context, sandboxID, hostID, hostIP string, req *sandboxtypes.CreateCubeSandboxReq) error {
		if sandbox.IsEvacuationReplay(ctx) {
			// Keep the original launch source for later fallback.
			return nil
		}
		storedReq, err := cloneCreateRequest(req)
		if err != nil {
			return err
		}
		delete(storedReq.Annotations, sandbox.AnnotationPluginVolumeSources)
		return sandboxspec.Put(ctx, sandboxID, storedReq, sandboxspec.PutOptions{
			HostID: hostID,
			HostIP: hostIP,
		})
	})
	sandbox.SetTemplateQosLookupHook(func(ctx context.Context, templateID string) (*qos.Config, error) {
		req, err := GetTemplateRequest(ctx, templateID)
		if err != nil {
			return nil, err
		}
		return qos.ParseAnnotations(
			req.Annotations[constants.CubeAnnotationsNetWork],
			req.Annotations[constants.CubeAnnotationsBlkQos],
		)
	})
}

func isReady() bool {
	return store.db != nil
}

// IsReady reports whether the templatecenter store has been initialized.
// Exported so the standalone CubeTemplateCenter process can use it in
// its /health endpoint without probing via ListTemplates.
func IsReady() bool {
	return isReady()
}

// GetDB exposes the initialized gorm handle. The standalone
// CubeTemplateCenter process needs it for the DB session locks used by its
// background reconciler (design §7.2 / §9.3). Returns nil before Init.
func GetDB() *gorm.DB {
	return store.db
}

func NormalizeRequest(req *sandboxtypes.CreateCubeSandboxReq) (*sandboxtypes.CreateCubeSandboxReq, string, error) {
	if req == nil {
		return nil, "", errors.New("request is nil")
	}
	cloned, err := cloneCreateRequest(req)
	if err != nil {
		return nil, "", err
	}
	if cloned.Annotations == nil {
		cloned.Annotations = make(map[string]string)
	}
	if cloned.Labels == nil {
		cloned.Labels = make(map[string]string)
	}
	templateID := strings.TrimSpace(cloned.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	if templateID == "" {
		templateID = generateTemplateID()
	} else if !hasValidTemplateIDPrefix(templateID) {
		// Defensive guard: template IDs must start with "tpl-" (templates
		// created from images or imports) or "snap-" (snapshot-kind templates).
		// Reaching this branch means an external caller injected a non-standard
		// template ID via the annotation. Reject it explicitly rather than
		// silently accepting it, so the caller can be fixed.
		return nil, "", fmt.Errorf("invalid template ID %q from annotation %s: must start with 'tpl-' or 'snap-' and include a non-empty suffix",
			templateID, constants.CubeAnnotationAppSnapshotTemplateID)
	}
	cloned.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = templateID
	cloned.Annotations[constants.CubeAnnotationsAppSnapshotCreate] = "true"
	if cloned.InstanceType == "" {
		cloned.InstanceType = cubeboxv1.InstanceType_cubebox.String()
	}
	if err := validateTemplateCubeNetworkConfig(cloned.CubeNetworkConfig); err != nil {
		return nil, "", err
	}
	version := constants.GetAppSnapshotVersion(cloned.Annotations)
	if version == "" {
		version = DefaultTemplateVersion
	}
	constants.SetAppSnapshotVersion(cloned.Annotations, version)
	return cloned, templateID, nil
}

func generateTemplateID() string {
	return "tpl-" + strings.ReplaceAll(uuid.New().String(), "-", "")[:24]
}

func hasValidTemplateIDPrefix(templateID string) bool {
	for _, prefix := range []string{"tpl-", "snap-"} {
		if strings.HasPrefix(templateID, prefix) {
			return len(templateID) > len(prefix)
		}
	}
	return false
}

// GenerateTemplateID returns a new unique template ID with "tpl-" prefix.
// Exported for use by HTTP handlers (e.g. template commit) that need to
// generate a template ID before calling NormalizeRequest.
func GenerateTemplateID() string {
	return generateTemplateID()
}

func normalizeStoredTemplateRequest(req *sandboxtypes.CreateCubeSandboxReq, enableJFSVariants bool) (*sandboxtypes.CreateCubeSandboxReq, error) {
	cloned, templateID, err := NormalizeRequest(req)
	if err != nil {
		return nil, err
	}
	jfsVariantTemplate := enableJFSVariants && constants.IsSharedRemoteBackend(storageBackendFromCreate(cloned))
	delete(cloned.Annotations, constants.CubeAnnotationsAppSnapshotCreate)
	delete(cloned.Annotations, constants.CubeAnnotationJFSTemplateVariantID)
	// Runtime plugin metadata may contain opaque provider state. Persist only
	// the stable volume IDs/mount declarations and resolve current metadata
	// from t_cube_volume for every restore.
	delete(cloned.Annotations, sandbox.AnnotationPluginVolumeSources)
	cloned.SnapshotDir = ""
	cloned.Timeout = nil
	cloned.InsId = ""
	cloned.InsIp = ""
	cloned.Request = nil
	// v4+: runtime-binding annotations are per-invocation and owned by
	// cubelet's local catalog. Strip them from the stored template request
	// so future restores/snapshots cannot drag a stale logical id or
	// attachment timestamp into the new sandbox's request envelope. Physical
	// memory-vol annotations were removed entirely in v5 (the constants no
	// longer exist).
	delete(cloned.Annotations, constants.CubeAnnotationDesiredSandboxID)
	delete(cloned.Annotations, constants.CubeAnnotationRuntimeSnapshotID)
	delete(cloned.Annotations, constants.CubeAnnotationRuntimeSnapshotAttachedAt)
	cloned.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = templateID
	if jfsVariantTemplate {
		cloned.Annotations[constants.CubeAnnotationJFSTemplateVariantPolicy] = hostcompat.VariantPolicyV1
	} else {
		delete(cloned.Annotations, constants.CubeAnnotationJFSTemplateVariantPolicy)
	}
	for _, c := range cloned.Containers {
		if c != nil && c.Image != nil && c.Image.Annotations != nil {
			delete(c.Image.Annotations, constants.CubeAnnotationRootfsArtifactDirectURL)
		}
	}
	return cloned, nil
}

func CreateTemplate(ctx context.Context, req *sandboxtypes.CreateCubeSandboxReq) (info *TemplateInfo, err error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	createReq, templateID, err := NormalizeRequest(req)
	if err != nil {
		return nil, err
	}
	storedReq, err := normalizeStoredTemplateRequest(req, true)
	if err != nil {
		return nil, err
	}
	definitionCreated := false
	defer func() {
		if err == nil || !definitionCreated {
			return
		}
		if cleanupErr := cleanupTemplateReplicas(ctx, templateID); cleanupErr != nil {
			log.G(ctx).Errorf("cleanup failed template replicas fail, template=%s err=%v", templateID, cleanupErr)
			err = errors.Join(err, cleanupErr)
		}
		if cleanupErr := cleanupTemplateMetadata(ctx, templateID); cleanupErr != nil {
			log.G(ctx).Errorf("cleanup failed template metadata fail, template=%s err=%v", templateID, cleanupErr)
			err = errors.Join(err, cleanupErr)
		}
		invalidateTemplateCaches(templateID)
	}()
	if err = withTemplateWriteLock(templateID, func() error {
		if err := createDefinition(ctx, templateID, storedReq, createReq.InstanceType,
			constants.GetAppSnapshotVersion(createReq.Annotations)); err != nil {
			return err
		}
		definitionCreated = true
		if cacheErr := setTemplateRequestCache(templateID, storedReq); cacheErr != nil {
			log.G(ctx).Warnf("set template request cache fail, template=%s err=%v", templateID, cacheErr)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	nodes, err := resolveTemplateNodes(createReq.InstanceType, createReq.DistributionScope)
	if err != nil {
		return nil, err
	}

	replicas, persistErr := createTemplateReplicasOnNodes(ctx, templateID, createReq, nodes, replicaRunOptions{})
	if persistErr != nil {
		return nil, persistErr
	}
	// The synchronous CreateCubeSandboxReq path carries no template alias (that
	// is exclusive to CreateTemplateFromImageReq), so no alias is claimed here.
	info, _, finalizeErr := finalizeTemplateReplicas(ctx, templateID, "", createReq.InstanceType, constants.GetAppSnapshotVersion(createReq.Annotations), replicas)
	return info, finalizeErr
}

func hasSharedImageVolume(req *sandboxtypes.CreateCubeSandboxReq) bool {
	if req == nil {
		return false
	}
	for _, c := range req.Containers {
		if c != nil && c.Image != nil && strings.TrimSpace(c.Image.Annotations[constants.CubeAnnotationRootfsImageVolume]) != "" {
			return true
		}
	}
	return false
}

func sharedImageCleanupInfo(requestJSON string) (bool, string) {
	if strings.TrimSpace(requestJSON) == "" {
		return false, ""
	}
	var stored sandboxtypes.CreateCubeSandboxReq
	if err := json.Unmarshal([]byte(requestJSON), &stored); err != nil {
		return false, ""
	}
	tagged := hasSharedImageVolume(&stored) ||
		strings.TrimSpace(stored.Annotations[constants.CubeAnnotationRootfsImageVolume]) != ""
	return tagged, strings.TrimSpace(stored.InstanceType)
}

// markArtifactCubestorSharedImage persists the Cubestor shared image marker on
// a reused artifact's GeneratedRequestJSON and records the cubestor:shared
// sentinel placement row so TC's backstop never sweeps the artifact before the
// shared volume is cleaned up or explicitly deferred.
func markArtifactCubestorSharedImage(ctx context.Context, artifact *models.RootfsArtifact, instanceType string) error {
	if artifact == nil || store.db == nil {
		return nil
	}
	return markArtifactCubestorSharedImageTx(ctx, store.db, artifact, instanceType)
}

// markArtifactCubestorSharedImageTx runs markArtifactCubestorSharedImage using
// the provided DB handle or transaction so callers can commit the marker and
// cubestor:shared sentinel atomically with the referencing row.
func markArtifactCubestorSharedImageTx(ctx context.Context, tx *gorm.DB, artifact *models.RootfsArtifact, instanceType string) error {
	if artifact == nil {
		return nil
	}
	if tx == nil {
		return errors.New("db transaction is nil")
	}
	volName := cubestorSharedImageVolumeName(artifact.ArtifactID)
	if volName == "" {
		return nil
	}
	tagged, storedInstType := sharedImageCleanupInfo(artifact.GeneratedRequestJSON)
	instType := strings.TrimSpace(instanceType)
	if instType == "" {
		instType = storedInstType
	}
	if !tagged {
		var stored sandboxtypes.CreateCubeSandboxReq
		if strings.TrimSpace(artifact.GeneratedRequestJSON) != "" {
			if err := json.Unmarshal([]byte(artifact.GeneratedRequestJSON), &stored); err != nil {
				return fmt.Errorf("unmarshal generated_request_json for artifact %s: %w", artifact.ArtifactID, err)
			}
		}
		if stored.Annotations == nil {
			stored.Annotations = map[string]string{}
		}
		stored.Annotations[constants.CubeAnnotationRootfsImageVolume] = volName
		if strings.TrimSpace(stored.InstanceType) == "" && instType != "" {
			stored.InstanceType = instType
		}
		raw, err := json.Marshal(&stored)
		if err != nil {
			return fmt.Errorf("marshal generated_request_json for artifact %s: %w", artifact.ArtifactID, err)
		}
		if err := tx.WithContext(ctx).Table(constants.RootfsArtifactTableName).
			Where("artifact_id = ?", artifact.ArtifactID).
			Update("generated_request_json", string(raw)).Error; err != nil {
			return fmt.Errorf("mark cubestor shared image on artifact %s: %w", artifact.ArtifactID, err)
		}
		artifact.GeneratedRequestJSON = string(raw)
	}
	if err := upsertArtifactNodePlacementTx(tx.WithContext(ctx), artifact.ArtifactID, cubestorSharedPlacementNodeID, "", instType); err != nil {
		return fmt.Errorf("record cubestor shared placement for artifact %s: %w", artifact.ArtifactID, err)
	}
	return nil
}

func requestJSONUsesSharedImageVolume(requestJSON string) bool {
	ok, _ := sharedImageCleanupInfo(requestJSON)
	return ok
}

func healthyTemplateNodes(instanceType string) []*node.Node {
	nodes := localcache.GetHealthyNodesByInstanceType(-1, instanceType)
	out := make([]*node.Node, 0, nodes.Len())
	for i := range nodes {
		out = append(out, nodes[i])
	}
	return out
}

func createTemplateReplicasOnNodes(ctx context.Context, templateID string, req *sandboxtypes.CreateCubeSandboxReq, targets []*node.Node, opts replicaRunOptions) ([]ReplicaStatus, error) {
	ctx, endReplicate := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateReplicate,
		telemetry.Str(telemetry.AttrTemplateID, templateID),
		telemetry.Str(telemetry.AttrJobID, opts.JobID),
		telemetry.Str(telemetry.AttrArtifactID, opts.ArtifactID),
	)
	variantBuild := strings.EqualFold(
		strings.TrimSpace(req.Annotations[constants.CubeAnnotationsAppSnapshotCreate]), "true",
	)
	backend := storageBackendFromCreate(req)
	targets = templateBuildTargets(backend, variantBuild, targets)
	var planned map[*node.Node]string
	if constants.IsSharedRemoteBackend(backend) && variantBuild {
		var existing []models.TemplateReplica
		if isReady() {
			if err := store.db.WithContext(ctx).Model(&models.TemplateReplica{}).Select("template_variant_id").Where("template_id = ?", templateID).Find(&existing).Error; err != nil {
				endReplicate(err)
				return nil, err
			}
		}
		planned = planPhysicalVariants(templateID, targets, existing)
	}
	replicas := make([]ReplicaStatus, 0, len(targets))
	envdVersions := make([]nodeEnvdVersion, 0, len(targets))
	var lock sync.Mutex
	var persistErr error
	// Node failures affect span status; only persistence failures abort finalization.
	var spanErr error
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	defer func() { endReplicate(spanErr) }()

	// On multi-variant Cubestor builds, finish the first node so it imports
	// img-<artifactID> once and remaining variants reuse the shared baseline.
	serializeFirst := len(targets) > 1 && constants.IsCubestorBackend(backend) && hasSharedImageVolume(req)
	for _, target := range targets {
		target := target
		if target == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, endSlot := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateNodeSlot,
				telemetry.Str(telemetry.AttrNodeID, target.ID()),
				telemetry.Str(telemetry.AttrJobID, opts.JobID),
				telemetry.Str(telemetry.AttrTemplateID, templateID),
			)
			sem <- struct{}{}
			endSlot(nil)
			defer func() { <-sem }()

			nodeOpts := opts
			nodeOpts.variantID = planned[target]
			replica, envdVersion := createReplicaOnNode(ctx, target, templateID, req, nodeOpts)
			lock.Lock()
			replicas = append(replicas, replica)
			envdVersions = append(envdVersions, nodeEnvdVersion{
				NodeID:  target.ID(),
				Version: envdVersion,
			})
			lock.Unlock()

			if upsertErr := UpsertReplica(ctx, templateID, req.InstanceType, replica); upsertErr != nil {
				if replica.TemplateVariantID != "" {
					cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
					cleanupErr := cleanupTemplateReplicasWithLocators(
						cleanupCtx,
						templateID,
						[]templateCleanupLocator{{
							NodeID:            target.ID(),
							NodeIP:            target.HostIP(),
							TemplateVariantID: replica.TemplateVariantID,
						}},
						backend,
					)
					cancel()
					if cleanupErr != nil {
						upsertErr = errors.Join(upsertErr,
							fmt.Errorf("cleanup untracked template variant %s: %w", replica.TemplateVariantID, cleanupErr))
					}
				}
				lock.Lock()
				persistErr = errors.Join(persistErr, fmt.Errorf("upsert template replica fail, template=%s node=%s: %w", templateID, target.ID(), upsertErr))
				lock.Unlock()
				log.G(ctx).Errorf("upsert template replica fail, template=%s node=%s err=%v", templateID, target.ID(), upsertErr)
			}
		}()
		if serializeFirst {
			wg.Wait()
			serializeFirst = false
		}
	}
	wg.Wait()
	spanErr = persistErr
	if spanErr == nil {
		for _, replica := range replicas {
			if replica.Status != ReplicaStatusReady {
				spanErr = fmt.Errorf("appsnapshot replica on node %s failed: %s", replica.NodeID, replica.ErrorMessage)
				break
			}
		}
	}
	// Converge per-node envd versions into a single template value and persist it
	// once to the definition annotation (idempotent; covers create and redo).
	if envdVersion := convergeEnvdVersion(ctx, envdVersions); envdVersion != "" {
		if err := persistTemplateEnvdVersion(ctx, templateID, envdVersion); err != nil {
			log.G(ctx).Warnf("persist template envd version fail, template=%s err=%v", templateID, err)
		}
	}
	return replicas, persistErr
}

type nodeEnvdVersion struct {
	NodeID  string
	Version string
}

// convergeEnvdVersion picks a single template-level envd version from the
// per-node collection results: the first valid semver wins, and any divergence
// across nodes is logged but not treated as an error.
func convergeEnvdVersion(ctx context.Context, versions []nodeEnvdVersion) string {
	chosen := ""
	for _, item := range versions {
		v := sanitizeEnvdVersion(item.Version)
		if v == "" {
			continue
		}
		if chosen == "" {
			chosen = v
			continue
		}
		if v != chosen {
			log.G(ctx).Warnf("envd version mismatch across nodes: keeping=%s saw=%s node=%s", chosen, v, item.NodeID)
		}
	}
	return chosen
}

// persistTemplateEnvdVersion writes the converged envd version into the template
// definition's request_json annotation exactly once (read-modify-write), then
// invalidates the cached request so new sandboxes inherit the annotation. It is
// idempotent: a no-op when the annotation already holds the same value.
func persistTemplateEnvdVersion(ctx context.Context, templateID, version string) error {
	version = sanitizeEnvdVersion(version)
	if templateID == "" || version == "" {
		return nil
	}
	// Serialize the request_json read-modify-write against concurrent template
	// request reads/writes for the same template to avoid a lost update.
	return withTemplateWriteLock(templateID, func() error {
		if rec, err := getSnapshotRecord(ctx, templateID); err == nil && rec != nil {
			req, err := requestFromSnapshotJSON(rec.RequestJSON)
			if err != nil {
				return err
			}
			if req.Annotations == nil {
				req.Annotations = make(map[string]string)
			}
			if req.Annotations[constants.CubeAnnotationComponentEnvdVersion] == version {
				return nil
			}
			req.Annotations[constants.CubeAnnotationComponentEnvdVersion] = version
			payload, err := json.Marshal(req)
			if err != nil {
				return err
			}
			if err := updateSnapshotFields(ctx, templateID, map[string]any{"request_json": string(payload)}); err != nil {
				return err
			}
			templateDefinitionCache.Delete(templateID)
			return nil
		} else if err != nil && !errors.Is(err, ErrSnapshotNotFound) {
			return err
		}
		def, err := GetDefinition(ctx, templateID)
		if err != nil {
			return err
		}
		req := &sandboxtypes.CreateCubeSandboxReq{}
		if err := json.Unmarshal([]byte(def.RequestJSON), req); err != nil {
			return err
		}
		if req.Annotations == nil {
			req.Annotations = make(map[string]string)
		}
		if req.Annotations[constants.CubeAnnotationComponentEnvdVersion] == version {
			return nil
		}
		req.Annotations[constants.CubeAnnotationComponentEnvdVersion] = version
		payload, err := json.Marshal(req)
		if err != nil {
			return err
		}
		if err := updateDefinitionFields(ctx, templateID, map[string]any{"request_json": string(payload)}); err != nil {
			return err
		}
		// Drop the stale cache entry so the next GetTemplateRequest reloads the
		// definition (now carrying the envd annotation) from the database.
		templateDefinitionCache.Delete(templateID)
		return nil
	})
}

func createReplicaOnNode(ctx context.Context, target *node.Node, templateID string, req *sandboxtypes.CreateCubeSandboxReq, opts replicaRunOptions) (ReplicaStatus, string) {
	replica := ReplicaStatus{
		NodeID:          target.ID(),
		NodeIP:          target.HostIP(),
		InstanceType:    req.InstanceType,
		Spec:            calculateRequestSpec(req),
		Status:          ReplicaStatusFailed,
		Phase:           ReplicaPhaseSnapshotting,
		ArtifactID:      opts.ArtifactID,
		LastJobID:       opts.JobID,
		LastErrorPhase:  ReplicaPhaseSnapshotting,
		CleanupRequired: true,
	}
	rpcCtx, rpcSpan := telemetry.StartSpanIfTraced(ctx, telemetry.SpanTemplateNodeSnapshot,
		telemetry.Str(telemetry.AttrNodeID, target.ID()),
		telemetry.Str(telemetry.AttrArtifactID, opts.ArtifactID),
		telemetry.Str(telemetry.AttrJobID, opts.JobID),
		telemetry.Str(telemetry.AttrTemplateID, templateID),
	)
	nodeReq, err := cloneCreateRequest(req)
	if err != nil {
		rpcSpan.End(err)
		replica.Phase = ReplicaPhaseFailed
		replica.ErrorMessage = err.Error()
		return replica, ""
	}
	backend := storageBackendFromCreate(nodeReq)
	if constants.IsSharedRemoteBackend(backend) &&
		strings.EqualFold(strings.TrimSpace(nodeReq.Annotations[constants.CubeAnnotationsAppSnapshotCreate]), "true") {
		logicalID := strings.TrimSpace(nodeReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		if target.HostFacts == nil {
			replica.Phase = ReplicaPhaseFailed
			replica.ErrorMessage = fmt.Sprintf("%s template variant requires node host facts", backend)
			rpcSpan.End(errors.New(replica.ErrorMessage))
			return replica, ""
		}
		variantID, _, ok := hostcompat.TemplateVariantID(
			logicalID, target.HostFacts.CPUIDHash, target.HostFacts.HostKernelRelease,
		)
		if !ok {
			replica.Phase = ReplicaPhaseFailed
			replica.ErrorMessage = fmt.Sprintf("%s template variant requires cpuid_hash and host_kernel_release", backend)
			rpcSpan.End(errors.New(replica.ErrorMessage))
			return replica, ""
		}
		if opts.variantID != "" {
			variantID = opts.variantID
		}
		nodeReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID] = variantID
		nodeReq.Annotations[constants.CubeAnnotationJFSTemplateVariantPolicy] = hostcompat.VariantPolicyV1
		replica.TemplateVariantID = variantID
		replica.OriginHostFactsJSON, replica.OriginMachineType = freezeReplicaOrigin(target.HostFacts, machineType(target))
	}
	ensureRuntimeTemplateRequest(nodeReq)
	if strings.EqualFold(strings.TrimSpace(nodeReq.Annotations[constants.CubeAnnotationsAppSnapshotCreate]), "true") {
		// Building a template/snapshot runs a short-lived sandbox; it must not
		// enter restart management or start probes.
		sandbox.ForceRestartNever(nodeReq)
	}
	cubeletReq, err := sandbox.ConstructCubeletReq(rpcCtx, nodeReq)
	if err != nil {
		rpcSpan.End(err)
		replica.Phase = ReplicaPhaseFailed
		replica.ErrorMessage = err.Error()
		return replica, ""
	}
	// This is a trusted template definition, not a public create annotation.
	if raw := nodeReq.Annotations[constants.CubeAnnotationRuntimeCAEnv]; raw != "" {
		if cubeletReq.Annotations == nil {
			cubeletReq.Annotations = make(map[string]string)
		}
		cubeletReq.Annotations[constants.CubeAnnotationRuntimeCAEnv] = raw
	}
	trackBuild := opts.TrackBuild && opts.JobID != ""
	if trackBuild {
		// Redo has already cleaned the old snapshot, but local storage can
		// still have a READY row. Publish the new owner before the RPC.
		rpcCtx = buildContext(rpcCtx, opts.JobID)
		if err := UpsertReplica(rpcCtx, templateID, req.InstanceType, replica); err != nil {
			log.G(ctx).Warnf("cannot publish snapshot progress for job %s: %v", opts.JobID, err)
		}
	}
	rpcCtx = cubelet.WithBuildJobID(rpcCtx, opts.JobID)
	rsp, err := cubelet.AppSnapshot(rpcCtx, cubelet.GetCubeletAddr(target.HostIP()), &cubeboxv1.AppSnapshotRequest{
		CreateRequest: cubeletReq,
		SnapshotDir:   req.SnapshotDir,
		Backend:       storageBackendFromCreate(nodeReq),
	})
	if trackBuild && (err != nil || rsp.GetRet() == nil || int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success)) {
		// The diagnostic read has its own short budget after a snapshot timeout.
		tail := readNodeTail(context.WithoutCancel(ctx), opts.JobID, replica.NodeID, replica.NodeIP)
		replica.buildTail = &tail
	}
	if err != nil {
		rpcSpan.End(err)
		replica.Phase = ReplicaPhaseFailed
		replica.ErrorMessage = err.Error()
		return replica, ""
	}
	rpcSpan.EndCode(int(rsp.GetRet().GetRetCode()))
	if rsp.GetRet() == nil || int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
		replica.Phase = ReplicaPhaseFailed
		if rsp.GetRet() != nil {
			replica.ErrorMessage = rsp.GetRet().GetRetMsg()
		} else {
			replica.ErrorMessage = "empty appsnapshot response"
		}
		return replica, ""
	}
	replica.Status = ReplicaStatusReady
	replica.Phase = ReplicaPhaseReady
	bindGuestVersionToReplica(&replica, rsp.GetGuestImageVersion(), rsp.GetAgentVersion(), rsp.GetKernelVersion(), rsp.GetShimVersion())
	envdVersion := sanitizeEnvdVersion(rsp.GetEnvdVersion())
	// v4: AppSnapshot replica is "thin" -- physical refs are owned by cubelet's
	// local catalog. Master only persists control-plane state (status / phase /
	// last job / error) so we deliberately ignore SnapshotPath/RootfsVol/
	// MemoryVol/RootfsKind/MemoryKind in the RPC response here.
	replica.LastErrorPhase = ""
	replica.CleanupRequired = false
	replica.ErrorMessage = ""
	return replica, envdVersion
}

func summarizeStatus(replicas []ReplicaStatus) (status string, lastError string) {
	successes := 0
	failures := 0
	for _, replica := range replicas {
		if replica.Status == ReplicaStatusReady {
			successes++
			continue
		}
		failures++
		if lastError == "" {
			lastError = replica.ErrorMessage
		}
	}
	switch {
	case successes == 0:
		return StatusFailed, lastError
	case failures == 0:
		return StatusReady, ""
	default:
		return StatusPartiallyReady, lastError
	}
}

func ensureRuntimeTemplateRequest(req *sandboxtypes.CreateCubeSandboxReq) {
	if req == nil {
		return
	}
	// Older stored requests may still carry the source sandbox's reservation.
	// A template or snapshot restore must choose a new identity.
	delete(req.Annotations, constants.CubeAnnotationDesiredSandboxID)
	if req.Request == nil {
		req.Request = &sandboxtypes.Request{}
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = uuid.NewString()
	}
}

// refreshTemplateReplicaSummary recomputes the template's aggregate status from
// its replicas and publishes it. When the template is not FAILED it claims the
// requested alias *before* publishing the status, so a client that observes the
// template as READY (e.g. by polling GetTemplateInfo) is guaranteed the alias
// already resolves — closing the create/claim publish-ordering race. The
// returned claimWarning is non-empty when the alias could not be claimed for a
// non-duplicate reason.
func refreshTemplateReplicaSummary(ctx context.Context, templateID, jobID string) (claimWarning string, err error) {
	replicas, err := ListReplicas(ctx, templateID)
	if err != nil {
		return "", err
	}
	current := make([]ReplicaStatus, 0, len(replicas))
	for _, replica := range replicas {
		current = append(current, replicaModelToStatus(replica))
	}
	status, lastError := summarizeStatus(current)
	_, claimWarning, err = publishTemplateStatusWithAlias(ctx, templateID, jobID, status, lastError)
	if err != nil {
		return "", err
	}
	// Replica-only changes leave the published metadata unchanged, so clear locally here.
	invalidateTemplateCaches(templateID)
	setTemplateLocalityCache(templateID, current)
	registerReadyTemplateReplicas(templateID, current)
	return claimWarning, nil
}

// createDefinitionWithOptions wraps createDefinitionTx in a real DB transaction
// so the INSERT is atomic. Alias claiming is NOT done here — it happens
// separately when the template reaches a non-FAILED status, as part of the
// transaction that publishes that status.
func createDefinitionWithOptions(ctx context.Context, templateID string, storedReq *sandboxtypes.CreateCubeSandboxReq, instanceType, version string, opts definitionCreateOptions) error {
	return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return createDefinitionTx(ctx, tx, templateID, storedReq, instanceType, version, opts)
	})
}

// createDefinition creates a definition without alias metadata. Convenience
// wrapper around createDefinitionWithOptions for callers that don't set an
// alias.
func createDefinition(ctx context.Context, templateID string, storedReq *sandboxtypes.CreateCubeSandboxReq, instanceType, version string) error {
	return createDefinitionWithOptions(ctx, templateID, storedReq, instanceType, version, definitionCreateOptions{
		StorageBackend: storageBackendFromCreate(storedReq),
	})
}

// ensureTemplateDefinitionWithOptions checks whether a definition already exists
// and creates one if missing, threading alias metadata (DisplayName) via opts.
func ensureTemplateDefinitionWithOptions(ctx context.Context, templateID string, storedReq *sandboxtypes.CreateCubeSandboxReq, instanceType, version string, opts definitionCreateOptions) (bool, error) {
	if _, err := GetDefinition(ctx, templateID); err == nil {
		return false, nil
	} else if !errors.Is(err, ErrTemplateNotFound) {
		return false, err
	}
	if err := createDefinitionWithOptions(ctx, templateID, storedReq, instanceType, version, opts); err != nil {
		return false, err
	}
	if cacheErr := setTemplateRequestCache(templateID, storedReq); cacheErr != nil {
		log.G(ctx).Warnf("set template request cache fail, template=%s err=%v", templateID, cacheErr)
	}
	// A new definition changes the aggregate list and the per-template info.
	invalidateTemplateCaches(templateID)
	return true, nil
}

// finalizeTemplateReplicas publishes the aggregate template status computed from
// its replicas. When the template reaches a non-FAILED status it claims the
// requested alias *before* publishing the status via UpdateDefinitionStatus, so
// a client that observes the template as READY is guaranteed the alias already
// resolves — closing the create/claim publish-ordering race.
//
// A side effect of that ordering is that the alias becomes resolvable while the
// status is still the pre-publish value (PENDING/PARTIALLY_READY): alias
// resolution no longer implies READY. This is intended and strictly safer than
// the old 404 race; callers must not assume "alias resolves" ⇒ "READY".
//
// The returned claim warning (non-empty only when the alias could not be
// claimed for a non-duplicate reason) and the claimed alias are separate,
// mutually-exclusive results: on success the alias is reflected in
// TemplateInfo.DisplayName and the warning is empty; on a non-duplicate claim
// failure the warning is set and DisplayName stays empty.
func finalizeTemplateReplicas(ctx context.Context, templateID, jobID, instanceType, version string, replicas []ReplicaStatus) (*TemplateInfo, string, error) {
	setTemplateLocalityCache(templateID, replicas)
	registerReadyTemplateReplicas(templateID, replicas)
	// Replica/status changes alter both the per-template info (replica counts,
	// status) and the aggregate list, so drop the query caches alongside the
	// locality cache refresh above.
	invalidateTemplateCaches(templateID)

	status, lastError := summarizeStatus(replicas)
	displayName, claimWarning, err := publishTemplateStatusWithAlias(ctx, templateID, jobID, status, lastError)
	if err != nil {
		return nil, "", err
	}
	info := &TemplateInfo{
		TemplateID:   templateID,
		InstanceType: instanceType,
		Version:      version,
		Status:       status,
		LastError:    lastError,
		DisplayName:  displayName,
		Replicas:     replicas,
	}
	if status == StatusFailed {
		if lastError == "" {
			lastError = "template creation failed on all nodes"
		}
		return info, claimWarning, fmt.Errorf("template %s creation failed: %s", templateID, lastError)
	}
	return info, claimWarning, nil
}

func UpdateDefinitionStatus(ctx context.Context, templateID, status, lastError string) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	return store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", templateID).
		Updates(map[string]any{
			"status":     status,
			"last_error": lastError,
			"updated_at": time.Now(),
		}).Error
}

func GetTemplateInfo(ctx context.Context, templateID string) (*TemplateInfo, error) {
	templateID = strings.TrimSpace(templateID)
	if cached, ok := getCachedTemplateInfo(templateID); ok {
		return cached, nil
	}
	return getTemplateInfoFromDB(ctx, templateID)
}

// getTemplateInfoFromDB is the uncached GetTemplateInfo implementation. Called
// by GetTemplateInfo on a cache miss and by the backstop refresh goroutine.
// Re-caches the result before returning so the next read hits the cache.
func getTemplateInfoFromDB(ctx context.Context, templateID string) (*TemplateInfo, error) {
	def, defErr := GetDefinition(ctx, templateID)
	if defErr != nil && !errors.Is(defErr, ErrTemplateNotFound) {
		return nil, defErr
	}
	if err := errIfHiddenSnapshot(ctx, templateID); err != nil {
		return nil, err
	}
	if defErr != nil {
		job, jobErr := getLatestTemplateImageJobByTemplateID(ctx, templateID)
		if jobErr != nil {
			return nil, defErr
		}
		info := templateInfoFromJob(job)
		setTemplateInfoCache(templateID, &info)
		return &info, nil
	}
	// Pause snaps are not user-visible templates/snapshots.
	if strings.EqualFold(strings.TrimSpace(def.Kind), pausesnap.KindPauseSnapshot) {
		return nil, ErrTemplateNotFound
	}
	replicas, err := ListReplicas(ctx, templateID)
	if err != nil {
		return nil, err
	}
	info := templateInfoFromDefinition(*def)
	out := &info
	out.CreatedAt = formatUTCRFC3339(def.CreatedAt)
	out.ImageInfo = extractImageInfoFromRequestJSON(def.RequestJSON)
	// Display fields come from the latest CREATE/REDO job only: a MIGRATE job
	// carries no source image ref, and letting it win the attempt_no ordering
	// would blank image_info right after `tpl merge`. Committed-template REDO
	// jobs also carry no source_image_ref, so only override when non-empty.
	if latestJob, jobErr := getLatestCreateRedoImageJobByTemplateIDTx(store.db.WithContext(ctx), templateID); jobErr == nil && latestJob != nil {
		if jobImageInfo := composeImageInfo(latestJob.SourceImageRef, latestJob.SourceImageDigest); jobImageInfo != "" {
			out.ImageInfo = jobImageInfo
		}
		out.JobID = latestJobIDFromJob(latestJob)
	}
	out.Replicas = make([]ReplicaStatus, 0, len(replicas))
	for _, replica := range replicas {
		out.Replicas = append(out.Replicas, replicaModelToStatus(replica))
	}
	// Populate CA bake metadata from the artifact referenced by the
	// first replica with a non-empty ArtifactID. Errors here are
	// non-fatal — the CA fields stay zero, the rest of the template
	// info is still useful. Worst case the operator can re-query.
	for _, r := range out.Replicas {
		if r.ArtifactID == "" {
			continue
		}
		artifact, err := getRootfsArtifactByID(ctx, r.ArtifactID)
		if err != nil {
			break
		}
		out.CubeEgressCABaked = artifact.CubeEgressCABaked
		out.CubeEgressCAFingerprint = artifact.CubeEgressCAFingerprint
		out.CubeEgressCATargetsWritten = artifact.CubeEgressCATargetsWritten
		break
	}
	setTemplateInfoCache(templateID, out)
	return out, nil
}

func templateInfoFromJob(job *models.TemplateImageJob) TemplateInfo {
	if job == nil {
		return TemplateInfo{}
	}
	status := strings.ToUpper(job.Status)
	if job.TemplateStatus != "" {
		status = job.TemplateStatus
	}
	if status == "" {
		status = JobStatusPending
	}
	info := TemplateInfo{
		TemplateID:   job.TemplateID,
		InstanceType: job.InstanceType,
		Version:      DefaultTemplateVersion,
		Status:       status,
		LastError:    job.ErrorMessage,
		CreatedAt:    formatUTCRFC3339(job.CreatedAt),
		ImageInfo:    composeImageInfo(job.SourceImageRef, job.SourceImageDigest),
		JobID:        latestJobIDFromJob(job),
	}
	if job.RequestJSON != "" {
		if job.Operation == JobOperationCommit {
			// COMMIT jobs persist the sandbox create request, where template
			// QoS is carried by the internal annotations rather than the public
			// template-create qos field.
			info.ConfiguredQos = configuredQosFromCreateRequestJSON(job.RequestJSON)
		} else {
			// CREATE and REDO jobs persist the public template-create request.
			// LEGACY jobs decode through the same path; they predate the public
			// qos field, so request.Qos is nil and ConfiguredQos stays unset.
			request := &sandboxtypes.CreateTemplateFromImageReq{}
			if err := json.Unmarshal([]byte(job.RequestJSON), request); err == nil {
				info.ConfiguredQos = qos.Clone(request.Qos)
			}
		}
	}
	return info
}

func configuredQosFromCreateRequestJSON(raw string) *qos.Config {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	request := &sandboxtypes.CreateCubeSandboxReq{}
	if err := json.Unmarshal([]byte(raw), request); err != nil || request.Annotations == nil {
		return nil
	}
	configured, err := qos.ParseAnnotations(
		request.Annotations[constants.CubeAnnotationsNetWork],
		request.Annotations[constants.CubeAnnotationsBlkQos],
	)
	if err != nil {
		return nil
	}
	return configured
}

func formatUTCRFC3339(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}

func formatUTCRFC3339Ptr(ts *time.Time) string {
	if ts == nil || ts.IsZero() {
		return ""
	}
	return formatUTCRFC3339(*ts)
}

func composeImageInfo(ref, digest string) string {
	imageRef := strings.TrimSpace(ref)
	imageDigest := strings.TrimSpace(digest)
	if imageRef == "" {
		return ""
	}
	if imageDigest == "" {
		return imageRef
	}
	// Tolerate historical rows where SourceImageDigest was stored as a
	// full canonical reference ("name@sha256:..."). Strip the "name@"
	// prefix so we never produce "name:tag@name@sha256:...".
	if at := strings.Index(imageDigest, "@"); at >= 0 && at+1 < len(imageDigest) {
		imageDigest = imageDigest[at+1:]
	}
	if strings.Contains(imageRef, "@") {
		return imageRef
	}
	return imageRef + "@" + imageDigest
}

func extractImageInfoFromRequestJSON(payload string) string {
	if strings.TrimSpace(payload) == "" {
		return ""
	}
	req := &sandboxtypes.CreateCubeSandboxReq{}
	if err := json.Unmarshal([]byte(payload), req); err != nil {
		return ""
	}
	for _, ctr := range req.Containers {
		if ctr == nil || ctr.Image == nil {
			continue
		}
		ref := strings.TrimSpace(ctr.Image.Image)
		if ref == "" {
			continue
		}
		digest := ""
		if at := strings.LastIndex(ref, "@"); at >= 0 && at+1 < len(ref) {
			digest = strings.TrimSpace(ref[at+1:])
		}
		return composeImageInfo(ref, digest)
	}
	return ""
}

func GetDefinition(ctx context.Context, templateID string) (*models.TemplateDefinition, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	def := &models.TemplateDefinition{}
	err := store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", templateID).First(def).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTemplateNotFound
		}
		return nil, err
	}
	return def, nil
}

// GetTemplateByAlias looks up a non-deleted TEMPLATE definition by its
// display_name (used as a stable alias). Returns ErrTemplateNotFound when no
// template has the given alias.
//
// The query uses alias_key (the STORED generated column, non-NULL only for
// kind='template' rows with a non-empty display_name — see migration
// 20260704120000) so it is inherently scoped to template-kind rows: a snapshot
// carries its own informational display_name (NULL alias_key) and can never
// match. The write path that owns template aliases is claimTemplateAlias
// (invoked once the template reaches a non-FAILED status, before that status is
// published); without the alias_key filter, a snapshot sharing the alias could
// shadow the owning template and resolve the alias to a snap-* id.
func GetTemplateByAlias(ctx context.Context, alias string) (*models.TemplateDefinition, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	if strings.TrimSpace(alias) == "" {
		return nil, ErrTemplateNotFound
	}
	return getTemplateByAliasTx(store.db.WithContext(ctx), alias)
}

// ResolveTemplateIdentifier resolves an identifier that may be either a
// template ID (tpl-.../snap-...) or a human-readable alias. If the identifier
// already has a valid template ID prefix it is returned unchanged. Otherwise
// it is treated as an alias and resolved to the underlying template ID.
// Returns ("", nil) for an empty identifier.
func ResolveTemplateIdentifier(ctx context.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return "", nil
	}
	if hasValidTemplateIDPrefix(identifier) {
		return identifier, nil
	}
	def, err := GetTemplateByAlias(ctx, identifier)
	if err != nil {
		return "", err
	}
	return def.TemplateID, nil
}

func claimTemplateAliasTx(tx *gorm.DB, templateID, alias string) (string, error) {
	displacedTemplateID := ""
	holder, err := getTemplateByAliasAnyStatusTx(tx.Clauses(clause.Locking{Strength: "UPDATE"}), alias)
	if err != nil && !errors.Is(err, ErrTemplateNotFound) {
		return "", err
	}
	if holder != nil && holder.TemplateID != templateID {
		released := tx.Table(constants.TemplateDefinitionTableName).
			Where("template_id = ? AND alias_key = ?", holder.TemplateID, alias).
			Update("display_name", "")
		if released.Error != nil {
			return "", fmt.Errorf("release alias %q from template %s fail: %w", alias, holder.TemplateID, released.Error)
		}
		if released.RowsAffected != 1 {
			return "", fmt.Errorf("release alias %q from template %s affected %d rows", alias, holder.TemplateID, released.RowsAffected)
		}
		displacedTemplateID = holder.TemplateID
	}
	if err := tx.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ? AND status = ?", templateID, StatusReady).
		Update("display_name", alias).Error; err != nil {
		return "", fmt.Errorf("claim alias %q for template %s fail: %w", alias, templateID, err)
	}
	var claimed int64
	if err := tx.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ? AND alias_key = ? AND status = ?", templateID, alias, StatusReady).
		Count(&claimed).Error; err != nil {
		return "", fmt.Errorf("confirm alias claim for template %s fail: %w", templateID, err)
	}
	if claimed > 0 {
		return displacedTemplateID, nil
	}
	var exists int64
	if err := tx.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", templateID).Count(&exists).Error; err != nil {
		return "", fmt.Errorf("confirm existence for template %s fail: %w", templateID, err)
	}
	if exists > 0 {
		return "", ErrTemplateNotReady
	}
	return "", ErrTemplateNotFound
}

func publishTemplateStatusWithAlias(ctx context.Context, templateID, jobID, status, lastError string) (displayName, claimWarning string, err error) {
	if !isReady() {
		return "", "", ErrTemplateStoreNotInitialized
	}
	alias := ""
	claimantJobRowID := uint(0)
	expectedStatus := ""
	claimed := false
	displacedTemplateID := ""
	displacedHolderDeleting := false
	targetChanged := false
	claimWarning = ""
	var claimErr error
	run := func() error {
		return retryTransientLockError(ctx, func() error {
			alias = ""
			claimantJobRowID = 0
			expectedStatus = ""
			claimed = false
			displacedTemplateID = ""
			displacedHolderDeleting = false
			targetChanged = false
			claimWarning = ""
			claimErr = nil
			return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				target, err := lockTemplateDefinitionTx(tx, templateID)
				if err != nil {
					return err
				}
				if target.Status == StatusDeleting {
					return ErrTemplateNotFound
				}
				expectedStatus = target.Status
				if jobID != "" {
					job, err := getCreateRedoImageJobByIDTx(tx, templateID, jobID)
					if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
						claimErr = err
						return err
					}
					if err == nil {
						claimantJobRowID = job.ID
						alias = strings.TrimSpace(aliasFromRequestJSON(job.RequestJSON))
						if strings.TrimSpace(target.DisplayName) != "" {
							alias = strings.TrimSpace(target.DisplayName)
						}
					}
				}
				if status != StatusFailed && alias != "" {
					claimResult, err := claimTemplateAliasByJobOrderTx(tx, templateID, claimantJobRowID, alias)
					if err != nil {
						claimErr = err
						return err
					}
					claimed = claimResult.Claimed
					displacedTemplateID = claimResult.DisplacedTemplateID
					displacedHolderDeleting = claimResult.DisplacedHolderDeleting
					claimWarning = claimResult.Warning
				}
				if err := tx.Table(constants.TemplateDefinitionTableName).
					Where("template_id = ?", templateID).
					Updates(map[string]any{
						"status":     status,
						"last_error": lastError,
						"updated_at": time.Now(),
					}).Error; err != nil {
					return err
				}
				var current struct {
					DisplayName string
					Status      string
					LastError   string
				}
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
					Table(constants.TemplateDefinitionTableName).
					Select("display_name", "status", "last_error").
					Where("template_id = ?", templateID).Take(&current).Error; err != nil {
					return err
				}
				targetChanged = target.DisplayName != current.DisplayName ||
					target.Status != current.Status || target.LastError != current.LastError
				return nil
			})
		})
	}
	err = run()
	if err != nil && isDuplicateAliasError(err) {
		err = run()
	}
	if err == nil {
		if targetChanged {
			invalidateTemplateAliasMutationCaches(templateID, displacedTemplateID)
		} else if displacedTemplateID != "" {
			invalidateTemplateAliasMutationCaches(displacedTemplateID, "")
		}
		if claimed {
			if displacedTemplateID != "" {
				// The DELETING branch never compares job order, so calling the
				// released template a "newer template build" would assert an
				// ordering that was never evaluated.
				if displacedHolderDeleting {
					log.G(ctx).Warnf("alias %q released from deleting template %s to template %s", alias, displacedTemplateID, templateID)
				} else {
					log.G(ctx).Warnf("alias %q transferred from template %s to newer template build %s", alias, displacedTemplateID, templateID)
				}
			}
			return alias, claimWarning, nil
		}
		if claimWarning != "" {
			log.G(ctx).Warnf("template %s is %s without alias %q: %s", templateID, status, alias, claimWarning)
			return "", claimWarning, nil
		}
		if alias != "" && status != StatusFailed {
			log.G(ctx).Infof("alias %q belongs to a newer template build; template %s is %s without alias", alias, templateID, status)
		}
		return "", "", nil
	}
	if claimErr == nil {
		return "", "", err
	}
	statusChanged, statusErr := publishTemplateStatusWithoutAlias(ctx, templateID, expectedStatus, status, lastError)
	if statusErr != nil {
		return "", "", statusErr
	}
	if statusChanged {
		invalidateTemplateAliasMutationCaches(templateID, "")
	}
	if isDuplicateAliasError(claimErr) {
		return "", "", nil
	}
	return "", fmt.Sprintf("template is ready but alias %q could not be claimed: %v", alias, claimErr), nil
}

func publishTemplateStatusWithoutAlias(ctx context.Context, templateID, expectedStatus, status, lastError string) (bool, error) {
	changed := false
	err := retryTransientLockError(ctx, func() error {
		changed = false
		return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			target, err := lockTemplateDefinitionTx(tx, templateID)
			if err != nil {
				return err
			}
			if target.Status == StatusDeleting {
				return ErrTemplateNotFound
			}
			if target.Status != expectedStatus {
				return fmt.Errorf("template %s status changed from %s to %s while publishing without alias", templateID, expectedStatus, target.Status)
			}
			result := tx.Table(constants.TemplateDefinitionTableName).
				Where("template_id = ? AND status = ?", templateID, expectedStatus).
				Updates(map[string]any{
					"status":     status,
					"last_error": lastError,
					"updated_at": time.Now(),
				})
			if result.Error != nil {
				return result.Error
			}
			var published int64
			if err := tx.Table(constants.TemplateDefinitionTableName).
				Where("template_id = ? AND status <> ?", templateID, StatusDeleting).
				Count(&published).Error; err != nil {
				return err
			}
			if published == 0 {
				return ErrTemplateNotFound
			}
			changed = target.Status != status || target.LastError != lastError
			return nil
		})
	})
	return changed && err == nil, err
}

type orderedAliasClaimResult struct {
	Claimed                 bool
	DisplacedTemplateID     string
	DisplacedHolderDeleting bool
	Warning                 string
}

func claimTemplateAliasByJobOrderTx(tx *gorm.DB, templateID string, claimantJobRowID uint, alias string) (orderedAliasClaimResult, error) {
	var result orderedAliasClaimResult
	holder := &models.TemplateDefinition{}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Table(constants.TemplateDefinitionTableName).
		Where("alias_key = ?", alias).
		First(holder).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		update := tx.Table(constants.TemplateDefinitionTableName).
			Where("template_id = ? AND status <> ?", templateID, StatusDeleting).
			Update("display_name", alias)
		if update.Error != nil {
			return result, fmt.Errorf("claim alias %q for template %s fail: %w", alias, templateID, update.Error)
		}
		result.Claimed = update.RowsAffected > 0
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if holder.TemplateID == templateID {
		result.Claimed = true
		return result, nil
	}
	if holder.Status == StatusDeleting {
		if err := tx.Table(constants.TemplateDefinitionTableName).
			Where("template_id = ? AND alias_key = ? AND status = ?", holder.TemplateID, alias, StatusDeleting).
			Update("display_name", "").Error; err != nil {
			return result, fmt.Errorf("release alias %q from deleting template %s fail: %w", alias, holder.TemplateID, err)
		}
		if err := syncCreateRedoImageJobAliasTx(tx, holder.TemplateID, ""); err != nil {
			return result, err
		}
		// The DELETING holder's display_name and job alias were cleared above,
		// so it is a displaced holder regardless of whether the claimant ends
		// up claiming the alias. Report it so the caller invalidates both IDs.
		result.DisplacedTemplateID = holder.TemplateID
		result.DisplacedHolderDeleting = true
		update := tx.Table(constants.TemplateDefinitionTableName).
			Where("template_id = ? AND status <> ?", templateID, StatusDeleting).
			Update("display_name", alias)
		if update.Error != nil {
			return result, fmt.Errorf("claim alias %q for template %s fail: %w", alias, templateID, update.Error)
		}
		result.Claimed = update.RowsAffected > 0
		return result, nil
	}

	// Order template generations globally by persisted row ID. The holder's
	// newest generation is intentionally conservative even if it requested a
	// different alias; alias-scoped or operator ordering needs persisted claim
	// provenance rather than the per-template attempt number.
	holderJob, err := getNewestCreateRedoImageJobByTemplateIDTx(tx, holder.TemplateID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		result.Warning = fmt.Sprintf("alias %q could not be ordered because holder template %s has no CREATE/REDO job metadata", alias, holder.TemplateID)
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if claimantJobRowID <= holderJob.ID {
		return result, nil
	}

	if err := tx.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ? AND alias_key = ?", holder.TemplateID, alias).
		Update("display_name", "").Error; err != nil {
		return result, fmt.Errorf("release alias %q from template %s fail: %w", alias, holder.TemplateID, err)
	}
	if err := syncCreateRedoImageJobAliasTx(tx, holder.TemplateID, ""); err != nil {
		return result, err
	}
	if err := tx.Table(constants.TemplateDefinitionTableName).
		Where("template_id = ? AND status <> ?", templateID, StatusDeleting).
		Update("display_name", alias).Error; err != nil {
		return result, fmt.Errorf("claim alias %q for template %s fail: %w", alias, templateID, err)
	}
	result.Claimed = true
	result.DisplacedTemplateID = holder.TemplateID
	return result, nil
}

// publishCreateFailedIfLatestJob only fails a PENDING definition owned by
// the newest CREATE/REDO job. Lock the definition before checking job order:
// a late CREATE must not demote a newer build under the same template ID.
// TC may already have marked this CREATE FAILED while replicas were running.
func publishCreateFailedIfLatestJob(ctx context.Context, templateID, jobID, lastError string) (bool, error) {
	if !isReady() {
		return false, ErrTemplateStoreNotInitialized
	}
	published := false
	err := retryTransientLockError(ctx, func() error {
		published = false
		return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			target, err := lockTemplateDefinitionTx(tx, templateID)
			if err != nil {
				return err
			}
			if target.Status != StatusPending {
				return nil
			}
			job, err := getNewestCreateRedoImageJobByTemplateIDTx(tx.Clauses(clause.Locking{Strength: "UPDATE"}), templateID)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if job.JobID != jobID || job.Operation != JobOperationCreate || job.Status == JobStatusReady {
				return nil
			}
			result := tx.Table(constants.TemplateDefinitionTableName).
				Where("template_id = ? AND status = ?", templateID, StatusPending).
				Updates(map[string]any{
					"status":     StatusFailed,
					"last_error": lastError,
					"updated_at": time.Now(),
				})
			published = result.RowsAffected > 0
			return result.Error
		})
	})
	if err != nil {
		return false, err
	}
	if published {
		invalidateTemplateAliasMutationCaches(templateID, "")
	}
	return published, nil
}

func lockTemplateDefinitionTx(tx *gorm.DB, templateID string) (*models.TemplateDefinition, error) {
	def := &models.TemplateDefinition{}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", templateID).
		First(def).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTemplateNotFound
		}
		return nil, err
	}
	return def, nil
}

// getTemplateByAliasTx resolves the current alias holder, excluding DELETING
// templates: read paths (sandbox create by alias, detail/list display) must
// never treat a template that is being deleted as the alias holder.
func getTemplateByAliasTx(tx *gorm.DB, alias string) (*models.TemplateDefinition, error) {
	return getTemplateByAliasFilteredTx(tx, alias, true)
}

// getTemplateByAliasAnyStatusTx includes DELETING holders in alias transfers.
func getTemplateByAliasAnyStatusTx(tx *gorm.DB, alias string) (*models.TemplateDefinition, error) {
	return getTemplateByAliasFilteredTx(tx, alias, false)
}

// getTemplateByAliasFilteredTx is the shared implementation behind both alias
// lookups. They differ only in whether DELETING rows are excluded — the
// distinction between "who currently holds this alias" (reads) and "which rows
// an alias write actually mutated" (cache invalidation). Rows are matched by
// alias_key, not display_name, because alias_key is the unique constraint the
// write path actually updates.
func getTemplateByAliasFilteredTx(tx *gorm.DB, alias string, excludeDeleting bool) (*models.TemplateDefinition, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return nil, ErrTemplateNotFound
	}
	query := tx.Table(constants.TemplateDefinitionTableName).Where("alias_key = ?", alias)
	if excludeDeleting {
		query = query.Where("status <> ?", StatusDeleting)
	}
	def := &models.TemplateDefinition{}
	err := query.First(def).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTemplateNotFound
		}
		return nil, err
	}
	return def, nil
}

// isDuplicateAliasError returns true for MySQL (1062) and PostgreSQL (23505)
// unique-violation errors, using structured type assertions instead of string
// matching to avoid false positives from unrelated error text.
func isDuplicateAliasError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// isTransientLockError reports transient lock errors worth retrying within the
// budgets below: InnoDB deadlock (1213) / lock-wait-timeout (1205), and the
// PostgreSQL equivalents 40P01 (deadlock_detected) / 55P03 (lock_not_available).
func isTransientLockError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && (mysqlErr.Number == 1205 || mysqlErr.Number == 1213) {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "40P01" || pgErr.Code == "55P03"
}

const (
	transientLockRetryAttempts   = 6
	lockWaitTimeoutRetryAttempts = 2
	transientLockRetryBaseWait   = 5 * time.Millisecond
)

func transientLockRetryLimit(err error) int {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1205 {
		// A lock-wait timeout may already have blocked for innodb_lock_wait_timeout
		// (50 seconds by default), so preserve the former single retry rather than
		// applying the larger deadlock budget.
		return lockWaitTimeoutRetryAttempts
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		// PostgreSQL lock_not_available can likewise represent an expired
		// lock_timeout, so keep it within the smaller lock-wait budget.
		return lockWaitTimeoutRetryAttempts
	}
	return transientLockRetryAttempts
}

func retryTransientLockError(ctx context.Context, run func() error) error {
	var err error
	for attempt := 0; attempt < transientLockRetryAttempts; attempt++ {
		if err = run(); err == nil || !isTransientLockError(err) {
			return err
		}
		if attempt+1 >= transientLockRetryLimit(err) {
			return err
		}
		// A short randomized delay prevents concurrent victims from immediately
		// rebuilding the same wait-for graph on their next transaction.
		base := transientLockRetryBaseWait << attempt
		timer := time.NewTimer(base + time.Duration(rand.Int64N(int64(base)+1)))
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return errors.Join(ctx.Err(), err)
		case <-timer.C:
		}
	}
	return err
}

// IsDuplicateAliasError is the exported wrapper around isDuplicateAliasError
// so the HTTP layer (separate package) can map concurrent-claim failures to
// HTTP 409 / RetCode=ErrorCode_Conflict without duplicating the driver
// detection logic. See design §3.3.
func IsDuplicateAliasError(err error) bool { return isDuplicateAliasError(err) }

// SetTemplateAlias atomically sets, transfers, or clears the alias (display_name)
// of an existing template-kind definition.
//
//	alias == ""  → clear: UPDATE display_name = '' WHERE template_id = ?
//	alias != ""  → claim: operator transfer (release + claim + confirm) inside
//	                    one transaction with CREATE/REDO job JSON sync.
//
// Claim requires the target to be READY (non-READY → ErrTemplateNotReady), so
// an alias never points at a building/failed template. Clear is allowed for any
// non-DELETING template, so an alias stuck on a FAILED template can be released
// without deleting the template. Snapshots are rejected
// (ErrAliasNotApplicableToSnapshot) because their display_name is an
// informational label, not a unique alias (alias_key is always NULL per the
// STORED generated column). DELETING templates return ErrTemplateNotFound,
// matching GetTemplateByAlias' behavior (store.go:921).
//
// display_name and the template's CREATE/REDO RequestJSON are updated in the
// same DB transaction (design §3.6 I1). COMMIT / SNAPSHOT_* / LEGACY jobs are
// never rewritten. A failure rolls back; the API does not return success with
// a stale redo blob.
func SetTemplateAlias(ctx context.Context, templateID, alias string) error {
	if strings.TrimSpace(templateID) == "" {
		return ErrTemplateIDRequired
	}
	alias = strings.TrimSpace(alias)
	if err := validateTemplateAlias(alias); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAlias, err)
	}
	def, err := GetDefinition(ctx, templateID)
	if err != nil {
		return err
	}
	if isSnapshotDefinition(def) {
		return ErrAliasNotApplicableToSnapshot
	}
	if def.Status == StatusDeleting {
		return ErrTemplateNotFound
	}
	// Claim requires READY; clear is allowed for any non-DELETING template so a
	// stuck alias (e.g. on a FAILED template) can always be released.
	if alias != "" && def.Status != StatusReady {
		return ErrTemplateNotReady
	}
	// Idempotent clear of an already-empty alias is a no-op: do not rewrite
	// in-flight first-create job JSON (design §3.6 — PENDING DisplayName is
	// empty until finalize claims).
	if alias == "" && strings.TrimSpace(def.DisplayName) == "" {
		return nil
	}
	return setTemplateAliasLocked(ctx, templateID, alias)
}

// setTemplateAliasLocked holds the definition row, mutates display_name, and
// syncs CREATE/REDO job JSON in one transaction.
func setTemplateAliasLocked(ctx context.Context, templateID, alias string) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	aliasChanged := false
	oldHolderToInvalidate := ""
	err := retryTransientLockError(ctx, func() error {
		aliasChanged = false
		oldHolderToInvalidate = ""
		return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			def, err := lockTemplateDefinitionTx(tx, templateID)
			if err != nil {
				return err
			}
			if isSnapshotDefinition(def) {
				return ErrAliasNotApplicableToSnapshot
			}
			if def.Status == StatusDeleting {
				return ErrTemplateNotFound
			}
			if alias == "" {
				if strings.TrimSpace(def.DisplayName) == "" {
					return nil
				}
				if err := tx.Table(constants.TemplateDefinitionTableName).
					Where("template_id = ?", templateID).
					Updates(map[string]any{
						"display_name": "",
						"updated_at":   gorm.Expr("CURRENT_TIMESTAMP"),
					}).Error; err != nil {
					return err
				}
				if err := syncCreateRedoImageJobAliasTx(tx, templateID, ""); err != nil {
					return err
				}
				aliasChanged = true
				return nil
			}
			if def.Status != StatusReady {
				return ErrTemplateNotReady
			}
			oldHolder, err := claimTemplateAliasTx(tx, templateID, alias)
			if err != nil {
				return err
			}
			if err := syncCreateRedoImageJobAliasTx(tx, templateID, alias); err != nil {
				return err
			}
			if oldHolder != "" {
				if err := syncCreateRedoImageJobAliasTx(tx, oldHolder, ""); err != nil {
					return err
				}
				oldHolderToInvalidate = oldHolder
			}
			aliasChanged = def.DisplayName != alias
			return nil
		})
	})
	if err != nil {
		return err
	}
	if aliasChanged {
		invalidateTemplateAliasMutationCaches(templateID, oldHolderToInvalidate)
	} else if oldHolderToInvalidate != "" {
		invalidateTemplateAliasMutationCaches(oldHolderToInvalidate, "")
	}
	return nil
}

// applyAliasToRequestJSON returns payload with its "alias" field set to alias
// (omitted when alias is ""). Unrelated fields are preserved semantically via
// a generic JSON edit (UseNumber keeps numeric precision; RegistryPassword is
// not stripped — marshalTemplateImageJobRequest would). The result is not
// byte-identical: json.Marshal may reorder keys. changed is false when the
// alias already matched.
func applyAliasToRequestJSON(payload, alias string) (string, bool, error) {
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return "", false, err
	}
	if cur, _ := m["alias"].(string); cur == alias {
		return payload, false, nil
	}
	if alias == "" {
		delete(m, "alias")
	} else {
		m["alias"] = alias
	}
	out, err := json.Marshal(m)
	if err != nil {
		return "", false, err
	}
	return string(out), true, nil
}

// aliasFromRequestJSON reads the "alias" field from a job's RequestJSON (""
// if absent/unparseable).
func aliasFromRequestJSON(payload string) string {
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return ""
	}
	a, _ := m["alias"].(string)
	return a
}

// syncCreateRedoImageJobAliasTx writes the operator alias into every CREATE
// and REDO job's RequestJSON for the template (design §3.6 I1). COMMIT /
// SNAPSHOT_* / LEGACY jobs are never touched — their payloads are compared
// byte-wise for idempotency. Failures abort the caller's transaction.
func syncCreateRedoImageJobAliasTx(tx *gorm.DB, templateID, alias string) error {
	jobs, err := listCreateRedoImageJobsByTemplateIDTx(tx.Clauses(clause.Locking{Strength: "UPDATE"}), templateID)
	if err != nil {
		return fmt.Errorf("list CREATE/REDO image jobs for template %s: %w", templateID, err)
	}
	for i := range jobs {
		if jobs[i].RequestJSON == "" {
			continue
		}
		newPayload, changed, err := applyAliasToRequestJSON(jobs[i].RequestJSON, alias)
		if err != nil {
			return fmt.Errorf("edit request_json alias for job %s: %w", jobs[i].JobID, err)
		}
		if !changed {
			continue
		}
		if err := updateTemplateImageJobTx(tx, jobs[i].JobID, map[string]any{"request_json": newPayload}); err != nil {
			return fmt.Errorf("sync image job alias: update job %s for template %s failed: %w", jobs[i].JobID, templateID, err)
		}
	}
	return nil
}

func GetTemplateRequest(ctx context.Context, templateID string) (*sandboxtypes.CreateCubeSandboxReq, error) {
	cacheStart := time.Now()
	_, cacheSpan := telemetry.StartSpanIfTraced(ctx, telemetry.SpanTemplateCache,
		telemetry.Str(telemetry.AttrTemplateID, templateID))
	cached, cacheHit, cacheErr := getCachedTemplateRequest(templateID)
	cacheSpan.SetAttrs(telemetry.Bool(telemetry.AttrCacheHit, cacheHit))
	cacheSpan.End(nil)
	if cacheErr != nil {
		return nil, cacheErr
	}
	if cacheHit {
		reportTemplateCacheMetric(ctx, constants.ActionTemplateCacheHit, time.Since(cacheStart))
		ensureRuntimeTemplateRequest(cached)
		return cached, nil
	}
	reportTemplateCacheMetric(ctx, constants.ActionTemplateCacheMiss, time.Since(cacheStart))

	v, err := templateRequestFetchGroup.Do(ctx, templateID, func() (interface{}, error) {
		var req *sandboxtypes.CreateCubeSandboxReq
		err := withTemplateReadLock(templateID, func() error {
			dbStart := time.Now()
			snapCtx, endSnapRead := traceSnapshotDBRead(ctx, constants.SnapshotTableName)
			rec, snapErr := getSnapshotRecord(snapCtx, templateID)
			endSnapRead(snapErr)
			if snapErr == nil && rec != nil {
				if snapshotRejectsNewUse(rec.Status) {
					return ErrTemplateNotFound
				}
				reportTemplateMetric(ctx, constants.MySQL, store.dbAddr, constants.ActionTemplateGetDefinition, time.Since(dbStart), 0)
				parsed, err := requestFromSnapshotJSON(rec.RequestJSON)
				if err != nil {
					return err
				}
				req = parsed
				// Stamp the snapshot's display_name as the alias, replacing the
				// source template's inherited one.
				delete(req.Labels, constants.CubeAnnotationAppSnapshotTemplateAlias)
				if name := strings.TrimSpace(rec.DisplayName); name != "" {
					req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] = name
				} else {
					delete(req.Annotations, constants.CubeAnnotationAppSnapshotTemplateAlias)
				}
				if err = applyStoredCreateBackend(req, rec.Backend); err != nil {
					return err
				}
				if err = setTemplateRequestCache(templateID, req); err != nil {
					log.G(ctx).Warnf("set snapshot request cache fail, snapshot=%s err=%v", templateID, err)
				}
				setTemplateKindCache(templateID, TemplateKindSnapshot)
				return nil
			} else if snapErr != nil && !errors.Is(snapErr, ErrSnapshotNotFound) {
				return snapErr
			}
			defCtx, endDefRead := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateDB,
				telemetry.Str(telemetry.AttrOperation, "select"),
				telemetry.Str(telemetry.AttrTable, constants.TemplateDefinitionTableName),
			)
			def, err := GetDefinition(defCtx, templateID)
			endDefRead(err)
			reportTemplateMetric(ctx, constants.MySQL, store.dbAddr, constants.ActionTemplateGetDefinition, time.Since(dbStart), 0)
			if err != nil {
				return err
			}
			req = &sandboxtypes.CreateCubeSandboxReq{}
			if err = json.Unmarshal([]byte(def.RequestJSON), req); err != nil {
				return err
			}
			if req.Annotations == nil {
				req.Annotations = make(map[string]string)
			}
			// Carry the alias on the cached request so later hits need no extra lookup.
			if alias := strings.TrimSpace(def.DisplayName); alias != "" {
				req.Annotations[constants.CubeAnnotationAppSnapshotTemplateAlias] = alias
			} else {
				delete(req.Annotations, constants.CubeAnnotationAppSnapshotTemplateAlias)
				delete(req.Labels, constants.CubeAnnotationAppSnapshotTemplateAlias)
			}
			constants.NormalizeAppSnapshotAnnotations(req.Annotations)
			if err = applyStoredCreateBackend(req, def.StorageBackend); err != nil {
				return err
			}
			if err = setTemplateRequestCache(templateID, req); err != nil {
				log.G(ctx).Warnf("set template request cache fail, template=%s err=%v", templateID, err)
			}
			setTemplateKindCache(templateID, strings.TrimSpace(def.Kind))
			return nil
		})
		if err != nil {
			return nil, err
		}
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	req, ok := v.(*sandboxtypes.CreateCubeSandboxReq)
	if !ok || req == nil {
		return nil, errors.New("invalid template request cache entry")
	}
	cloned, err := cloneCreateRequest(req)
	if err != nil {
		return nil, err
	}
	ensureRuntimeTemplateRequest(cloned)
	return cloned, nil
}

func ListReplicas(ctx context.Context, templateID string) ([]models.TemplateReplica, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	var replicas []models.TemplateReplica
	err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ?", templateID).
		Order("node_id asc").Find(&replicas).Error
	return replicas, err
}

// maxListReplicasBatchSize bounds the IN predicate below: MySQL prepared
// statements cap placeholders at 65535, so ids are queried in chunks.
const maxListReplicasBatchSize = 1000

// ListReplicasForTemplates returns replicas grouped by templateID via
// chunked IN queries; any batch failure aborts with that error.
func ListReplicasForTemplates(ctx context.Context, templateIDs []string) (map[string][]ReplicaStatus, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	ids := dedupeTemplateIDs(templateIDs)
	out := make(map[string][]ReplicaStatus, len(ids))
	for start := 0; start < len(ids); start += maxListReplicasBatchSize {
		end := start + maxListReplicasBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		var replicas []models.TemplateReplica
		err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
			Where("template_id IN ?", batch).
			Order("template_id asc, node_id asc").Find(&replicas).Error
		if err != nil {
			return nil, err
		}
		for _, replica := range replicas {
			out[replica.TemplateID] = append(out[replica.TemplateID], replicaModelToStatus(replica))
		}
	}
	return out, nil
}

// dedupeTemplateIDs removes duplicate ids while preserving first-seen order.
func dedupeTemplateIDs(templateIDs []string) []string {
	seen := make(map[string]struct{}, len(templateIDs))
	out := make([]string, 0, len(templateIDs))
	for _, id := range templateIDs {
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

func normalizeComponentVersion(value string) string {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "unknown") {
		return ""
	}
	return value
}

// envdSemverRe matches a major.minor.patch semantic version anywhere in the
// input; the captured group is the version we keep.
var envdSemverRe = regexp.MustCompile(`\d+\.\d+\.\d+`)

// sanitizeEnvdVersion validates an envd version reported by the collection side
// and returns the extracted semver, or "" when absent/malformed. This is a
// defense-in-depth check on top of the cubelet-side validation, run before the
// value is persisted into a template annotation.
func sanitizeEnvdVersion(value string) string {
	return envdSemverRe.FindString(strings.TrimSpace(value))
}

func normalizeCompatStatus(status string) string {
	status = strings.ToUpper(strings.TrimSpace(status))
	switch status {
	case CompatStatusOK, CompatStatusStale, CompatStatusUnknown:
		return status
	case "":
		return CompatStatusUnknown
	default:
		return status
	}
}

func normalizeCompatPolicy(policy string) string {
	policy = strings.ToUpper(strings.TrimSpace(policy))
	switch policy {
	case CompatPolicyStrict, CompatPolicyGuestOnly:
		return policy
	case "":
		return CompatPolicyStrict
	default:
		return policy
	}
}

// hasRestorePin reports whether the replica froze guest-image, cube-agent,
// kernel, and cube-shim. guest-image and cube-agent alone were already stored
// for the 0.4.0 compat matrix; without kernel and shim the replica was not
// created with component multi-version restore, and create would follow live
// toolbox paths for those components.
func hasRestorePin(replica ReplicaStatus) bool {
	guest := normalizeComponentVersion(replica.GuestImageVersion)
	agent := normalizeComponentVersion(replica.AgentVersion)
	kernel := normalizeComponentVersion(replica.KernelVersion)
	shim := normalizeComponentVersion(replica.ShimVersion)
	return guest != "" && agent != "" && kernel != "" && shim != ""
}

func evaluateCompat(replica ReplicaStatus, _, _, _ string) string {
	if hasRestorePin(replica) {
		return CompatStatusOK
	}
	return CompatStatusUnknown
}

// isReplicaSchedulable rejects rows flagged cleanup_required: a READY row kept for
// an unreachable node after deletion must not serve a reused template id.
func isReplicaSchedulable(replica ReplicaStatus) bool {
	return replica.Status == ReplicaStatusReady && !replica.CleanupRequired
}

// bindGuestVersionToReplica records pin versions on the replica. CompatStatus
// is OK only when guest, agent, kernel, and shim are all pinned so live
// toolbox drift does not mark a multi-version replica as needing rebuild.
func bindGuestVersionToReplica(replica *ReplicaStatus, guestImageVersion, agentVersion, kernelVersion, shimVersion string) {
	if replica == nil {
		return
	}
	replica.GuestImageVersion = normalizeComponentVersion(guestImageVersion)
	replica.AgentVersion = normalizeComponentVersion(agentVersion)
	replica.KernelVersion = normalizeComponentVersion(kernelVersion)
	replica.ShimVersion = normalizeComponentVersion(shimVersion)
	replica.CompatPolicy = CompatPolicyStrict
	replica.CompatStatus = evaluateCompat(*replica, replica.GuestImageVersion, replica.AgentVersion, replica.KernelVersion)
	replica.CompatCheckedUnix = time.Now().Unix()
}

func replicaModelToStatus(replica models.TemplateReplica) ReplicaStatus {
	return ReplicaStatus{
		NodeID:              replica.NodeID,
		NodeIP:              replica.NodeIP,
		OriginHostFactsJSON: replica.OriginHostFactsJSON,
		OriginMachineType:   replica.OriginMachineType,
		TemplateVariantID:   replica.TemplateVariantID,
		InstanceType:        replica.InstanceType,
		Spec:                replica.Spec,
		Status:              replica.Status,
		Phase:               replica.Phase,
		ArtifactID:          replica.ArtifactID,
		LastJobID:           replica.LastJobID,
		LastErrorPhase:      replica.LastErrorPhase,
		CleanupRequired:     replica.CleanupRequired,
		ErrorMessage:        replica.ErrorMessage,
		GuestImageVersion:   replica.GuestImageVersion,
		AgentVersion:        replica.AgentVersion,
		KernelVersion:       replica.KernelVersion,
		ShimVersion:         replica.ShimVersion,
		CompatStatus:        normalizeCompatStatus(replica.CompatStatus),
		CompatPolicy:        normalizeCompatPolicy(replica.CompatPolicy),
		CompatCheckedUnix:   replica.CompatCheckedUnix,
	}
}

func replicaStatusToModel(templateID, instanceType string, replica ReplicaStatus) *models.TemplateReplica {
	return &models.TemplateReplica{
		TemplateID:          templateID,
		NodeID:              replica.NodeID,
		NodeIP:              replica.NodeIP,
		OriginHostFactsJSON: replica.OriginHostFactsJSON,
		OriginMachineType:   replica.OriginMachineType,
		TemplateVariantID:   replica.TemplateVariantID,
		InstanceType:        instanceType,
		Spec:                replica.Spec,
		Status:              replica.Status,
		Phase:               replica.Phase,
		ArtifactID:          replica.ArtifactID,
		LastJobID:           replica.LastJobID,
		LastErrorPhase:      replica.LastErrorPhase,
		CleanupRequired:     replica.CleanupRequired,
		ErrorMessage:        replica.ErrorMessage,
		GuestImageVersion:   replica.GuestImageVersion,
		AgentVersion:        replica.AgentVersion,
		KernelVersion:       replica.KernelVersion,
		ShimVersion:         replica.ShimVersion,
		CompatStatus:        normalizeCompatStatus(replica.CompatStatus),
		CompatPolicy:        normalizeCompatPolicy(replica.CompatPolicy),
		CompatCheckedUnix:   replica.CompatCheckedUnix,
	}
}

func replicaStatusUpdateFields(instanceType string, replica ReplicaStatus) map[string]any {
	fields := map[string]any{
		"node_ip":                replica.NodeIP,
		"template_variant_id":    replica.TemplateVariantID,
		"origin_host_facts_json": replica.OriginHostFactsJSON,
		"origin_machine_type":    replica.OriginMachineType,
		"instance_type":          instanceType,
		"spec":                   replica.Spec,
		"status":                 replica.Status,
		"phase":                  replica.Phase,
		"artifact_id":            replica.ArtifactID,
		"last_job_id":            replica.LastJobID,
		"last_error_phase":       replica.LastErrorPhase,
		"cleanup_required":       replica.CleanupRequired,
		"error_message":          replica.ErrorMessage,
		"updated_at":             time.Now(),
	}
	if normalizeCompatStatus(replica.CompatStatus) != CompatStatusUnknown ||
		normalizeComponentVersion(replica.GuestImageVersion) != "" ||
		normalizeComponentVersion(replica.AgentVersion) != "" ||
		normalizeComponentVersion(replica.KernelVersion) != "" ||
		normalizeComponentVersion(replica.ShimVersion) != "" {
		fields["guest_image_version"] = normalizeComponentVersion(replica.GuestImageVersion)
		fields["agent_version"] = normalizeComponentVersion(replica.AgentVersion)
		fields["kernel_version"] = normalizeComponentVersion(replica.KernelVersion)
		fields["shim_version"] = normalizeComponentVersion(replica.ShimVersion)
		fields["compat_status"] = normalizeCompatStatus(replica.CompatStatus)
		fields["compat_policy"] = normalizeCompatPolicy(replica.CompatPolicy)
		fields["compat_checked_unix"] = replica.CompatCheckedUnix
	}
	return fields
}

// UpsertReplica is the owner write path (create/redo/resume) and overwrites
// unconditionally; repairers must use upsertReplicaKeepingReady.
func UpsertReplica(ctx context.Context, templateID, instanceType string, replica ReplicaStatus) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	return upsertReplicaTx(store.db.WithContext(ctx), templateID, instanceType, replica)
}

func upsertReplicaTx(tx *gorm.DB, templateID, instanceType string, replica ReplicaStatus) error {
	record := &models.TemplateReplica{}
	// Do not reuse the *gorm.DB chain after First on PostgreSQL: GORM may emit
	// UPDATE ... FROM t_cube_template_replica (SQLSTATE 42712).
	err := tx.Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ?", templateID, replica.NodeID).
		First(record).Error
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return tx.Table(constants.TemplateReplicaTableName).
			Create(replicaStatusToModel(templateID, instanceType, replica)).Error
	}
	return tx.Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ?", templateID, replica.NodeID).
		Updates(replicaStatusUpdateFields(instanceType, replica)).Error
}

// upsertReplicaKeepingReady is the repairer write path (backfill sweep): it may
// create and upgrade rows, never overwrite a clean READY one. The guard is in the
// UPDATE predicate, so check-and-write is one atomic statement.
func upsertReplicaKeepingReady(ctx context.Context, templateID, instanceType string, replica ReplicaStatus) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	// Fresh chain per statement: reusing one after a read emits UPDATE ... FROM on
	// PostgreSQL (42712). Model() keeps the soft-delete scope of the read/insert.
	update := store.db.WithContext(ctx).Model(&models.TemplateReplica{}).
		Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ?", templateID, replica.NodeID).
		Where("NOT (status = ? AND cleanup_required = ?)", ReplicaStatusReady, false).
		Updates(replicaStatusUpdateFields(instanceType, replica))
	if update.Error != nil {
		return update.Error
	}
	if update.RowsAffected > 0 {
		return nil
	}

	// MySQL reports changed rows, so 0 also means "matched but unchanged".
	stored := models.TemplateReplica{}
	err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ?", templateID, replica.NodeID).
		First(&stored).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
			Create(replicaStatusToModel(templateID, instanceType, replica)).Error
	case err != nil:
		return err
	}
	return nil
}

func EnsureReadyReplica(ctx context.Context, templateID string) error {
	if _, err := GetDefinition(ctx, templateID); err != nil {
		return err
	}
	replicas, err := ListReplicas(ctx, templateID)
	if err != nil {
		return err
	}
	for _, replica := range replicas {
		if isReplicaSchedulableNow(ctx, replicaModelToStatus(replica)) {
			return nil
		}
	}
	return ErrTemplateHasNoReadyReplica
}

func ResolveTemplateReadyReplica(ctx context.Context, templateID, preferredNodeID string) (ReplicaStatus, error) {
	replicas, err := ListReplicas(ctx, templateID)
	if err != nil {
		return ReplicaStatus{}, err
	}
	preferredNodeID = strings.TrimSpace(preferredNodeID)
	for _, item := range replicas {
		replica := replicaModelToStatus(item)
		if !isReplicaSchedulableNow(ctx, replica) {
			continue
		}
		if preferredNodeID == "" || strings.TrimSpace(replica.NodeID) == preferredNodeID {
			return replica, nil
		}
	}
	return ReplicaStatus{}, ErrTemplateHasNoReadyReplica
}

func isTemplateReplicaSchedulable(ctx context.Context, templateID, nodeID string) bool {
	if !isReady() || strings.TrimSpace(templateID) == "" || strings.TrimSpace(nodeID) == "" {
		return false
	}
	replica := models.TemplateReplica{}
	err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ?", templateID, nodeID).
		First(&replica).Error
	if err != nil {
		return false
	}
	return isReplicaSchedulableNow(ctx, replicaModelToStatus(replica))
}

func isReplicaSchedulableNow(ctx context.Context, replica ReplicaStatus) bool {
	_ = ctx
	return strings.TrimSpace(replica.Status) == ReplicaStatusReady && !replica.CleanupRequired
}

func EnsureTemplateLocalityReady(ctx context.Context, templateID, instanceType string) error {
	start := time.Now()
	defer func() {
		reportTemplateMetric(ctx, constants.CubeMasterTemplateID, constants.CubeMasterTemplateID, constants.ActionTemplateLocality, time.Since(start), 0)
	}()
	nodes := localcache.GetHealthyNodesByInstanceType(-1, instanceType)
	healthyNodeIDs := make(map[string]struct{}, len(nodes))
	healthyNodeIPs := make(map[string]struct{}, len(nodes))
	for i := range nodes {
		if localcache.GetImageStateByNode(templateID, nodes[i].ID()) != nil {
			if isTemplateReplicaSchedulable(ctx, templateID, nodes[i].ID()) {
				reportTemplateCacheMetric(ctx, constants.ActionTemplateLocalityHit, 0)
				return nil
			}
			evictReplicaFromSchedulingCaches(templateID, nodes[i].ID())
		}
		healthyNodeIDs[nodes[i].ID()] = struct{}{}
		if hostIP := strings.TrimSpace(nodes[i].HostIP()); hostIP != "" {
			healthyNodeIPs[hostIP] = struct{}{}
		}
	}
	if replicas, ok := getCachedTemplateLocality(templateID); ok {
		for _, replica := range replicas {
			if !isReplicaSchedulableNow(ctx, replica) {
				continue
			}
			if _, matchNodeID := healthyNodeIDs[replica.NodeID]; matchNodeID {
				registerReadyTemplateReplicas(templateID, replicas)
				reportTemplateCacheMetric(ctx, constants.ActionTemplateLocalityHit, 0)
				return nil
			}
			if _, matchNodeIP := healthyNodeIPs[replica.NodeIP]; matchNodeIP {
				registerReadyTemplateReplicas(templateID, replicas)
				reportTemplateCacheMetric(ctx, constants.ActionTemplateLocalityHit, 0)
				return nil
			}
		}
	}
	reportTemplateCacheMetric(ctx, constants.ActionTemplateLocalityMiss, 0)
	if isReady() {
		matched := false
		err := withTemplateReadLock(templateID, func() error {
			dbStart := time.Now()
			replicas, err := ListReplicas(ctx, templateID)
			reportTemplateMetric(ctx, constants.MySQL, store.dbAddr, constants.ActionTemplateReplicaFallback, time.Since(dbStart), 0)
			if err != nil {
				return err
			}
			readyReplicas := make([]ReplicaStatus, 0, len(replicas))
			for _, replica := range replicas {
				status := replicaModelToStatus(replica)
				if !isReplicaSchedulableNow(ctx, status) {
					continue
				}
				readyReplicas = append(readyReplicas, status)
				if _, ok := healthyNodeIDs[replica.NodeID]; ok {
					matched = true
				}
				if _, ok := healthyNodeIPs[replica.NodeIP]; ok {
					matched = true
				}
			}
			setTemplateLocalityCache(templateID, readyReplicas)
			registerReadyTemplateReplicas(templateID, readyReplicas)
			return nil
		})
		if err != nil {
			return err
		}
		if matched {
			return nil
		}
	}
	return ErrTemplateHasNoReadyReplica
}

func warmReadyTemplateLocality(ctx context.Context) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	var replicas []models.TemplateReplica
	if err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("status = ? AND cleanup_required = ?", ReplicaStatusReady, false).
		Find(&replicas).Error; err != nil {
		return err
	}
	replicasByTemplate := make(map[string][]ReplicaStatus)
	for _, replica := range replicas {
		if !nodeInClusterView(replica.NodeID, replica.NodeIP) {
			continue
		}
		replicasByTemplate[replica.TemplateID] = append(replicasByTemplate[replica.TemplateID], replicaModelToStatus(replica))
	}
	for templateID, readyReplicas := range replicasByTemplate {
		setTemplateLocalityCache(templateID, readyReplicas)
		registerReadyTemplateReplicas(templateID, readyReplicas)
	}
	return nil
}

func cloneCreateRequest(req *sandboxtypes.CreateCubeSandboxReq) (*sandboxtypes.CreateCubeSandboxReq, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	out := &sandboxtypes.CreateCubeSandboxReq{}
	if err = json.Unmarshal(payload, out); err != nil {
		return nil, err
	}
	return out, nil
}

func calculateRequestSpec(req *sandboxtypes.CreateCubeSandboxReq) string {
	if req == nil || len(req.Containers) == 0 {
		return ""
	}
	var cpuParts []string
	var memParts []string
	for _, ctr := range req.Containers {
		if ctr == nil || ctr.Resources == nil {
			continue
		}
		if ctr.Resources.Cpu != "" {
			cpuParts = append(cpuParts, ctr.Resources.Cpu)
		}
		if ctr.Resources.Mem != "" {
			memParts = append(memParts, ctr.Resources.Mem)
		}
	}
	return fmt.Sprintf("cpu=%s,mem=%s", strings.Join(cpuParts, "+"), strings.Join(memParts, "+"))
}

func ResolveTemplate(ctx context.Context, reqInOut *sandboxtypes.CreateCubeSandboxReq) error {
	if reqInOut == nil || reqInOut.Annotations == nil {
		return nil
	}
	templateID := strings.TrimSpace(reqInOut.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	if templateID == "" {
		return nil
	}
	if constants.GetAppSnapshotVersion(reqInOut.Annotations) == "" {
		return nil
	}
	templateReq, err := GetTemplateRequest(ctx, templateID)
	if err != nil {
		if errors.Is(err, ErrTemplateNotFound) {
			return ret.Err(errorcode.ErrorCode_NotFound, err.Error())
		}
		return err
	}
	if err = EnsureReadyReplica(ctx, templateID); err != nil {
		if errors.Is(err, ErrTemplateHasNoReadyReplica) {
			return ret.Err(errorcode.ErrorCode_NotFound, err.Error())
		}
		return err
	}
	return applyTemplateRequest(templateReq, reqInOut)
}

func applyTemplateRequest(templateReq, reqInOut *sandboxtypes.CreateCubeSandboxReq) error {

	if reqInOut.Annotations == nil {
		reqInOut.Annotations = make(map[string]string)
	}
	if reqInOut.Labels == nil {
		reqInOut.Labels = make(map[string]string)
	}
	for k, v := range templateReq.Annotations {
		if _, exists := reqInOut.Annotations[k]; !exists {
			reqInOut.Annotations[k] = v
		}
	}
	for k, v := range templateReq.Labels {
		if _, exists := reqInOut.Labels[k]; !exists {
			reqInOut.Labels[k] = v
		}
	}
	reqInOut.Volumes = append(reqInOut.Volumes, templateReq.Volumes...)
	for i, templateCtr := range templateReq.Containers {
		if templateCtr == nil {
			continue
		}
		if len(reqInOut.Containers) <= i {
			reqInOut.Containers = append(reqInOut.Containers, templateCtr)
			continue
		}
		if reqInOut.Containers[i] == nil {
			reqInOut.Containers[i] = templateCtr
			continue
		}
		ctr := reqInOut.Containers[i]
		if ctr.LivenessProbe == nil {
			ctr.LivenessProbe = templateCtr.LivenessProbe
		}
		if ctr.Lifecycle == nil {
			ctr.Lifecycle = templateCtr.Lifecycle
		}
	}
	if reqInOut.RestartPolicy == "" {
		reqInOut.RestartPolicy = templateReq.RestartPolicy
	}
	if reqInOut.RestartBackoff == nil {
		reqInOut.RestartBackoff = templateReq.RestartBackoff
	}
	if reqInOut.NetworkType == "" {
		reqInOut.NetworkType = templateReq.NetworkType
	}
	if reqInOut.RuntimeHandler == "" {
		reqInOut.RuntimeHandler = templateReq.RuntimeHandler
	}
	if reqInOut.Namespace == "" {
		reqInOut.Namespace = templateReq.Namespace
	}
	constants.NormalizeAppSnapshotAnnotations(reqInOut.Annotations)
	return nil
}
