// Copyright (c) 2024 Tencent Inc.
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
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

var ErrTemplateInUse = errors.New("template is still in use")
var ErrTemplateInUseCheckUnavailable = errors.New("cannot verify template in-use state")
var ErrTemplateCleanupLocatorMissing = errors.New("template cleanup locator is missing")
var ErrSnapshotReplicaMetadataIncomplete = errors.New("snapshot replica metadata is incomplete")

var (
	cleanupTemplateOnCubelet  = cubelet.CleanupTemplate
	deleteImageOnCubelet      = cubelet.DeleteImage
	getCubeletAddrForDelete   = cubelet.GetCubeletAddr
	listTemplateSandboxes     = sandbox.ListSandbox
	listRedoTemplateSandboxes = sandbox.ListSandboxWithFailOnError
	runReplicaCleanup         = cleanupTemplateReplicasDeferringUnreachable
	runArtifactCleanup        = cleanupTemplateArtifact
	runMetadataCleanup        = cleanupTemplateMetadata
	runTemplateJobCleanup     = cleanupTemplateJobs
	// runInUseCheck and runFailActiveWork follow the same seam convention as the
	// cleanup stages above so the force-delete ordering can be tested without a
	// live node cache (isTemplateInUseForDelete returns an error when no healthy
	// node is registered, which would otherwise abort every offline test).
	runInUseCheck        = isTemplateInUseForDelete
	runFailActiveWork    = failActiveTemplateWork
	cubestorCleanupNodes = healthyTemplateNodes
)

// templateCleanupLocator identifies a single cubelet that may hold artifacts
// for a template. v4: cubelet is the authority for the actual physical
// objects, so master no longer carries SnapshotPath / Objects here. The
// fields are retained as deprecated for one release to keep DB rows from
// failing JSON decode on legacy upgrade paths.
// templateCleanupLocator identifies the cubelet node that hosts artifacts to
// be cleaned up for a template/snapshot. v5: the deprecated SnapshotPath and
// Objects fields were removed; cubelet is the sole authority on physical
// layout and resolves both from its local catalog (with deterministic
// fallback) keyed by templateID.
type templateCleanupLocator struct {
	NodeID            string
	NodeIP            string
	TemplateVariantID string
}

type templateCleanupTargets struct {
	Definition   *models.TemplateDefinition
	Snapshot     *models.SnapshotRecord
	Replicas     []models.TemplateReplica
	Jobs         []models.TemplateImageJob
	Locators     []templateCleanupLocator
	ArtifactIDs  map[string]struct{}
	InstanceType string
}

// cleanupLocatorKey produces a stable dedup key for a locator. v4: identity
// is purely the (node id, node ip) pair; SnapshotPath is no longer included
// because master does not track it.
func cleanupLocatorKey(locator templateCleanupLocator) string {
	return strings.Join([]string{
		strings.TrimSpace(locator.NodeID),
		strings.TrimSpace(locator.NodeIP),
		strings.TrimSpace(locator.TemplateVariantID),
	}, "|")
}

// DeleteTemplateOptions carries the non-identifying knobs of a delete.
type DeleteTemplateOptions struct {
	// Force allows the delete to proceed even though a build job or a
	// definition build is still marked active.
	//
	// WHY THIS EXISTS
	// ---------------
	// A template whose job is stuck in PENDING/RUNNING cannot be deleted at
	// all: the guards below reject it, and the only thing that ever clears the
	// state is failStaleRunningJobs, which waits for the staleness window to
	// elapse. Until then the template is undeletable and its name is taken,
	// with no way for an operator to intervene. Force marks the in-flight work
	// FAILED and continues.
	//
	// Force deliberately does NOT relax the in-use check: a template still
	// referenced by a live sandbox stays undeletable, because deleting its
	// artifact would break a running workload. Force is about unsticking
	// bookkeeping, not about overriding data safety.
	Force bool
}

func DeleteTemplate(ctx context.Context, templateID, instanceType string) error {
	return DeleteTemplateWithOptions(ctx, templateID, instanceType, DeleteTemplateOptions{})
}

func DeleteTemplateWithOptions(ctx context.Context, templateID, instanceType string, opts DeleteTemplateOptions) error {
	if !isReady() {
		return ErrTemplateStoreNotInitialized
	}
	if rec, err := getSnapshotRecord(ctx, templateID); err == nil && rec != nil {
		_, err := DeleteSnapshot(ctx, uuid.NewString(), templateID, instanceType)
		return err
	} else if err != nil && !errors.Is(err, ErrSnapshotNotFound) {
		return err
	}
	return withTemplateWriteLock(templateID, func() error {
		targets, err := discoverTemplateCleanupTargets(ctx, templateID, instanceType)
		if err != nil {
			return err
		}
		return deleteTemplateWithTargets(ctx, templateID, targets, opts)
	})
}

// activeWorkBlocker returns the error that stops a non-forced delete, or nil
// when no in-flight work is in the way. Split out from the delete flow so the
// state matrix is testable without a database.
func activeWorkBlocker(targets *templateCleanupTargets, templateID string) error {
	if targets == nil {
		return nil
	}
	if targets.hasActiveJob() {
		return fmt.Errorf("%w: template %s deletion is blocked while a build job is still active", ErrTemplateAttemptInProgress, templateID)
	}
	if targets.hasActiveDefinitionBuild() {
		return fmt.Errorf("%w: template %s deletion is blocked while definition creation is still active", ErrTemplateAttemptInProgress, templateID)
	}
	return nil
}

func hasActiveJFSJob(targets *templateCleanupTargets) bool {
	if targets == nil || !targets.hasActiveJob() {
		return false
	}
	if targets.Definition != nil && constants.IsSharedRemoteBackend(targets.Definition.StorageBackend) {
		return true
	}
	for _, job := range targets.Jobs {
		if !strings.EqualFold(job.Status, JobStatusPending) &&
			!strings.EqualFold(job.Status, JobStatusRunning) &&
			!strings.EqualFold(job.Status, JobStatusBuilt) {
			continue
		}
		var req struct {
			Backend string `json:"backend"`
		}
		if err := json.Unmarshal([]byte(job.RequestJSON), &req); err == nil && constants.IsSharedRemoteBackend(req.Backend) {
			return true
		}
	}
	return false
}

func deleteTemplateWithTargets(ctx context.Context, templateID string, targets *templateCleanupTargets, opts DeleteTemplateOptions) error {
	if !targets.hasCleanupState() {
		return ErrTemplateNotFound
	}
	blocker := activeWorkBlocker(targets, templateID)
	backend := cleanupBackendFromTargets(targets)
	if blocker != nil {
		if !opts.Force {
			return blocker
		}
		if hasActiveJFSJob(targets) {
			return fmt.Errorf("%w: force delete is not supported while a JFS template job is active", blocker)
		}
	}
	if targets.requiresCleanupLocator() {
		if !opts.Force {
			return fmt.Errorf("%w: template %s has historical cleanup state but no node locator", ErrTemplateCleanupLocatorMissing, templateID)
		}
		// Being unable to name a node is exactly the kind of stuck bookkeeping
		// force exists to clear: there is nowhere to send a cubelet cleanup, so
		// the remaining work is metadata-only.
		log.G(ctx).Warnf("force-deleting template %s with no node locator; cubelet-side cleanup is skipped", templateID)
	}
	// The in-use check MUST run before any status is rewritten. shouldCheckInUse
	// returns false once the definition reads FAILED, so failing the in-flight
	// work first would silently skip this check and let a force delete pull the
	// artifact out from under a running sandbox.
	if targets.shouldCheckInUse() {
		inUse, err := runInUseCheck(ctx, templateID, targets.InstanceType)
		if err != nil {
			return err
		}
		if inUse {
			return ErrTemplateInUse
		}
	}
	if blocker != nil {
		// Force path. The in-flight job's goroutine may still be running and
		// would otherwise write its rows back after the cleanup below,
		// resurrecting a half-deleted template. Marking it FAILED first makes
		// those late writes land on a terminal row instead.
		if err := runFailActiveWork(ctx, templateID, targets); err != nil {
			return err
		}
	}
	locators := targets.Locators
	if constants.IsCubestorBackend(backend) {
		locators = appendCubestorHealthyCleanupLocators(locators, targets.InstanceType)
	}
	if err := runReplicaCleanup(ctx, templateID, locators, backend); err != nil {
		return err
	}
	if err := runArtifactCleanup(ctx, templateID, targets); err != nil {
		return err
	}
	if err := runMetadataCleanup(ctx, templateID); err != nil {
		invalidateTemplateCaches(templateID)
		return err
	}
	invalidateTemplateCaches(templateID)
	if err := runTemplateJobCleanup(ctx, templateID); err != nil {
		return err
	}

	// Publish template deleted event after successful cleanup.
	PublishTemplateDeleted(ctx, templateID, targets.InstanceType)
	return nil
}

// forcedDeleteJobError is recorded on jobs terminated by a force delete so the
// reason survives in logs and in any job row that outlives the cleanup.
const forcedDeleteJobError = "template force-deleted while this job was still active"

// failActiveTemplateWork marks every active job (PENDING/RUNNING/BUILT) and an
// in-progress definition build as FAILED. Errors are joined rather than
// returned early: a force delete that gives up halfway would leave exactly the
// inconsistent state the caller is trying to escape.
func failActiveTemplateWork(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
	if targets == nil {
		return nil
	}
	var errs error
	for _, job := range targets.Jobs {
		if !strings.EqualFold(job.Status, JobStatusPending) &&
			!strings.EqualFold(job.Status, JobStatusRunning) &&
			!strings.EqualFold(job.Status, JobStatusBuilt) {
			continue
		}
		log.G(ctx).Warnf("force delete: marking active template job %s (status=%s phase=%s operation=%s) as %s",
			job.JobID, job.Status, job.Phase, job.Operation, JobStatusFailed)
		values := map[string]any{
			"progress":      100,
			"error_message": forcedDeleteJobError,
		}
		var err error
		if isCreateRedoJobOperation(job.Operation) {
			// The conditional write skips a job that reached READY while this
			// delete was cleaning up, and failTemplateImageJob only emits
			// build.failed when this call actually transitioned the row to FAILED.
			_, err = failTemplateImageJob(ctx, job.JobID, values)
		} else {
			// Non-build operations (e.g. COMMIT, MIGRATE) do not belong to the
			// template.lifecycle.build.* lifecycle: transition to FAILED without
			// publishing a spurious build.failed event.
			var failed bool
			failed, err = transitionTemplateImageJob(ctx, job.JobID, JobStatusFailed, values)
			if err == nil && !failed {
				if _, loadErr := getTemplateImageJobWebhookRecordByID(ctx, job.JobID); loadErr != nil {
					err = loadErr
				}
			}
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("fail active job %s: %w", job.JobID, err))
		}
	}
	if targets.hasActiveDefinitionBuild() {
		log.G(ctx).Warnf("force delete: marking template %s definition (status=%s) as %s",
			templateID, targets.Definition.Status, StatusFailed)
		if err := UpdateDefinitionStatus(ctx, templateID, StatusFailed, forcedDeleteJobError); err != nil {
			errs = errors.Join(errs, fmt.Errorf("fail definition build: %w", err))
		}
	}
	return errs
}

func discoverTemplateCleanupTargets(ctx context.Context, templateID, instanceType string) (*templateCleanupTargets, error) {
	targets := &templateCleanupTargets{
		ArtifactIDs: make(map[string]struct{}),
	}

	def, err := GetDefinition(ctx, templateID)
	switch {
	case err == nil:
		targets.Definition = def
		if instanceType == "" {
			instanceType = def.InstanceType
		}
	case errors.Is(err, ErrTemplateNotFound):
	default:
		return nil, err
	}

	if rec, snapErr := getSnapshotRecord(ctx, templateID); snapErr == nil && rec != nil {
		targets.Snapshot = rec
		if strings.TrimSpace(rec.CleanupArtifactIDsJSON) != "" {
			var ids []string
			if err := json.Unmarshal([]byte(rec.CleanupArtifactIDsJSON), &ids); err != nil {
				return nil, fmt.Errorf("snapshot %s cleanup targets: %w", templateID, err)
			}
			for _, id := range ids {
				targets.ArtifactIDs[id] = struct{}{}
			}
		}
		if rec.RootfsArtifactID != "" {
			targets.ArtifactIDs[rec.RootfsArtifactID] = struct{}{}
		}
		if instanceType == "" {
			instanceType = rec.InstanceType
		}
		targets.addLocator(templateCleanupLocator{
			NodeID: rec.OriginNodeID,
			NodeIP: rec.OriginNodeIP,
		})
	} else if snapErr != nil && !errors.Is(snapErr, ErrSnapshotNotFound) {
		return nil, snapErr
	}

	// Check the owner before listing replicas. A worker finishing between
	// the list and the ownership check could otherwise escape cleanup.
	jobs, err := listTemplateImageJobsByTemplateID(ctx, templateID)
	if err != nil {
		return nil, err
	}
	targets.Jobs = jobs
	for i := range targets.Jobs {
		if err := checkReplicaOwner(ctx, &targets.Jobs[i]); err != nil {
			return nil, err
		}
	}

	replicas, err := ListReplicas(ctx, templateID)
	if err != nil {
		return nil, err
	}
	targets.Replicas = replicas
	for _, replica := range replicas {
		if replica.ArtifactID != "" {
			targets.ArtifactIDs[replica.ArtifactID] = struct{}{}
		}
		targets.addLocator(templateCleanupLocator{
			NodeID:            replica.NodeID,
			NodeIP:            replica.NodeIP,
			TemplateVariantID: replica.TemplateVariantID,
		})
	}

	for _, job := range jobs {
		if instanceType == "" && job.InstanceType != "" {
			instanceType = job.InstanceType
		}
		if job.ArtifactID != "" {
			targets.ArtifactIDs[job.ArtifactID] = struct{}{}
		}
		targets.addLocator(templateCleanupLocator{
			NodeID: job.NodeID,
			NodeIP: job.NodeIP,
		})
	}

	if instanceType == "" {
		instanceType = cubeboxv1.InstanceType_cubebox.String()
	}
	targets.InstanceType = instanceType
	return targets, nil
}

func (t *templateCleanupTargets) addLocator(locator templateCleanupLocator) {
	if strings.TrimSpace(locator.NodeID) == "" && strings.TrimSpace(locator.NodeIP) == "" {
		return
	}
	key := cleanupLocatorKey(locator)
	for _, existing := range t.Locators {
		if cleanupLocatorKey(existing) == key {
			return
		}
	}
	t.Locators = append(t.Locators, locator)
}

// appendCubestorHealthyCleanupLocators expands cubestor template/snapshot
// cleanup targets to every healthy node for instanceType (deduplicated per
// variant and node ID/IP) so non-origin nodes that cross-node attached a
// cubestor object also detach their NBD/NVMe device and drop their local
// overlay. Multi-variant templates expand each distinct TemplateVariantID so
// peers clean up the physical variant IDs rather than only the logical ID.
func appendCubestorHealthyCleanupLocators(locators []templateCleanupLocator, instanceType string) []templateCleanupLocator {
	out := make([]templateCleanupLocator, len(locators))
	copy(out, locators)
	variants := make([]string, 0, len(out))
	seenVariant := make(map[string]struct{}, len(out))
	type nodeVariantKey struct {
		node    string
		variant string
	}
	seenNodeID := make(map[nodeVariantKey]struct{}, len(out))
	seenNodeIP := make(map[nodeVariantKey]struct{}, len(out))
	for _, loc := range out {
		variantID := strings.TrimSpace(loc.TemplateVariantID)
		if _, ok := seenVariant[variantID]; !ok {
			seenVariant[variantID] = struct{}{}
			variants = append(variants, variantID)
		}
		if id := strings.TrimSpace(loc.NodeID); id != "" {
			seenNodeID[nodeVariantKey{node: id, variant: variantID}] = struct{}{}
		}
		if ip := strings.TrimSpace(loc.NodeIP); ip != "" {
			seenNodeIP[nodeVariantKey{node: ip, variant: variantID}] = struct{}{}
		}
	}
	if len(variants) == 0 {
		variants = []string{""}
	}
	nodes := cubestorCleanupNodes(instanceType)
	for _, variantID := range variants {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			nodeID := strings.TrimSpace(n.ID())
			nodeIP := strings.TrimSpace(n.HostIP())
			if nodeID == "" && nodeIP == "" {
				continue
			}
			if nodeID != "" {
				if _, ok := seenNodeID[nodeVariantKey{node: nodeID, variant: variantID}]; ok {
					continue
				}
			}
			if nodeIP != "" {
				if _, ok := seenNodeIP[nodeVariantKey{node: nodeIP, variant: variantID}]; ok {
					continue
				}
			}
			if nodeID != "" {
				seenNodeID[nodeVariantKey{node: nodeID, variant: variantID}] = struct{}{}
			}
			if nodeIP != "" {
				seenNodeIP[nodeVariantKey{node: nodeIP, variant: variantID}] = struct{}{}
			}
			out = append(out, templateCleanupLocator{
				NodeID:            nodeID,
				NodeIP:            nodeIP,
				TemplateVariantID: variantID,
			})
		}
	}
	return out
}

func (t *templateCleanupTargets) hasCleanupState() bool {
	return t != nil && (t.Definition != nil || t.Snapshot != nil || len(t.Replicas) > 0 || len(t.Jobs) > 0)
}

func (t *templateCleanupTargets) hasActiveJob() bool {
	if t == nil {
		return false
	}
	for _, job := range t.Jobs {
		// BUILT is in-flight too: the resume pipeline (register + distribute)
		// runs after TC's BUILT callback, and a BUILT job whose callback
		// response was lost is replayed by the image-job reconciler. Treating
		// it as idle would let a delete (or a second create) run inside the
		// resume window.
		if strings.EqualFold(job.Status, JobStatusPending) ||
			strings.EqualFold(job.Status, JobStatusRunning) ||
			strings.EqualFold(job.Status, JobStatusBuilt) {
			return true
		}
	}
	return false
}

func (t *templateCleanupTargets) hasActiveDefinitionBuild() bool {
	if t == nil || t.Definition == nil {
		return false
	}
	return strings.EqualFold(t.Definition.Status, StatusPending) || strings.EqualFold(t.Definition.Status, StatusCreating)
}

func (t *templateCleanupTargets) requiresCleanupLocator() bool {
	if t == nil {
		return false
	}
	if len(t.Locators) > 0 || t.Definition != nil || len(t.Replicas) > 0 || len(t.ArtifactIDs) > 0 {
		return false
	}
	// v4: a job is considered to need cleanup on a cubelet if it identifies
	// a host (node id or ip). The legacy snapshot_path signal is no longer
	// authoritative on master (cubelet owns it via local catalog), but jobs
	// with no node binding at all are orphaned records with nothing to clean
	// up anywhere and can be safely removed without a locator.
	for _, job := range t.Jobs {
		if strings.TrimSpace(job.NodeID) != "" || strings.TrimSpace(job.NodeIP) != "" {
			return true
		}
	}
	return false
}

func (t *templateCleanupTargets) shouldCheckInUse() bool {
	if t == nil {
		return false
	}
	if t.Snapshot != nil {
		return !strings.EqualFold(t.Snapshot.Status, StatusFailed)
	}
	if t.Definition == nil {
		return false
	}
	return !strings.EqualFold(t.Definition.Status, StatusFailed)
}

func cleanupTemplateMetadata(ctx context.Context, templateID string) error {
	var cleanupErr error
	// Confirmed nodes have their flag cleared first, so flagged rows left here are
	// unconfirmed node-side cleanup that the orphan sweep must still finish.
	if err := store.db.WithContext(ctx).Unscoped().Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND cleanup_required = ?", templateID, false).Delete(&models.TemplateReplica{}).Error; err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	if err := store.db.WithContext(ctx).Unscoped().Table(constants.TemplateDefinitionTableName).
		Where("template_id = ?", templateID).Delete(&models.TemplateDefinition{}).Error; err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	if err := store.db.WithContext(ctx).Unscoped().Table(constants.SnapshotTableName).
		Where("snapshot_id = ?", templateID).Delete(&models.SnapshotRecord{}).Error; err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	return cleanupErr
}

func cleanupTemplateJobs(ctx context.Context, templateID string) error {
	return store.db.WithContext(ctx).Unscoped().Table(constants.TemplateImageJobTableName).
		Where("template_id = ?", templateID).Delete(&models.TemplateImageJob{}).Error
}

// cleanupTemplateArtifact runs reference-aware, last-owner cleanup for every
// artifact this template references. Artifacts are processed in lexical order
// of artifact_id so concurrent deletions of templates sharing multiple
// artifacts acquire the per-artifact row locks in a consistent order (deadlock
// avoidance). Each artifact's physical removal and metadata deletion are
// delegated to cleanupArtifactFully (three-phase, lock-free RPC).
func cleanupTemplateArtifact(ctx context.Context, templateID string, targets *templateCleanupTargets) error {
	if targets == nil || len(targets.ArtifactIDs) == 0 {
		return nil
	}
	artifactIDs := make([]string, 0, len(targets.ArtifactIDs))
	for artifactID := range targets.ArtifactIDs {
		if strings.TrimSpace(artifactID) != "" {
			artifactIDs = append(artifactIDs, artifactID)
		}
	}
	sort.Strings(artifactIDs)

	var cleanupErr error
	for _, artifactID := range artifactIDs {
		if err := cleanupArtifactFully(ctx, artifactID, targets.InstanceType, templateID); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func cleanupTemplateReplicas(ctx context.Context, templateID string) error {
	targets, err := discoverTemplateCleanupTargets(ctx, templateID, "")
	if err != nil {
		return err
	}
	if err := cleanupTemplateReplicasWithLocators(ctx, templateID, targets.Locators, cleanupBackendFromTargets(targets)); err != nil {
		return err
	}
	return clearTemplateCleanupRequired(ctx, templateID)
}

// clearTemplateCleanupRequired drops the redo flag on every addressable row once
// all of them confirmed cleanup; rows without any address had no locator.
var clearTemplateCleanupRequired = func(ctx context.Context, templateID string) error {
	return store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND cleanup_required = ? AND (node_id <> '' OR node_ip <> '')", templateID, true).
		Updates(map[string]any{"cleanup_required": false, "updated_at": time.Now()}).Error
}

// markReplicaCleanupRequired flags the node's replica row, matched on the table's
// unique key (template_id, node_id); it reports false when no such row exists.
var markReplicaCleanupRequired = func(ctx context.Context, templateID string, locator templateCleanupLocator) (bool, error) {
	var ids []uint
	if err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ?", templateID, locator.NodeID).
		Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return false, err
	}
	err := store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("id IN ?", ids).
		Updates(map[string]any{"cleanup_required": true, "updated_at": time.Now()}).Error
	return err == nil, err
}

// clearReplicaCleanupRequired drops the node's redo flag once it confirmed cleanup,
// so metadata cleanup deletes the row instead of leaving it to the orphan sweep.
var clearReplicaCleanupRequired = func(ctx context.Context, templateID string, locator templateCleanupLocator) error {
	return store.db.WithContext(ctx).Table(constants.TemplateReplicaTableName).
		Where("template_id = ? AND node_id = ? AND cleanup_required = ?", templateID, locator.NodeID, true).
		Updates(map[string]any{"cleanup_required": false, "updated_at": time.Now()}).Error
}

// cleanupTemplateReplicasDeferringUnreachable tombstones replica rows on nodes
// unreachable past grace; locators without such a row still fail closed.
func cleanupTemplateReplicasDeferringUnreachable(ctx context.Context, templateID string, locators []templateCleanupLocator, backend string) error {
	now := time.Now()
	live := make([]templateCleanupLocator, 0, len(locators))
	for _, locator := range locators {
		since, unreachable := nodeUnreachableLongEnough(locator.NodeID, now)
		if !unreachable {
			live = append(live, locator)
			continue
		}
		marked, err := markReplicaCleanupRequired(ctx, templateID, locator)
		if err != nil {
			return fmt.Errorf("record cleanup tombstone for template %s on node %s: %w", templateID, locator.NodeID, err)
		}
		if !marked {
			live = append(live, locator)
			continue
		}
		log.G(ctx).Warnf("cleanup template %s: node %s unreachable past grace since %s; replica kept as cleanup tombstone, cubelet RPC skipped",
			templateID, locator.NodeID, since.UTC().Format(time.RFC3339))
	}
	// One locator per call tells which nodes confirmed; the shared helper is serial anyway.
	var cleanupErr error
	for _, locator := range live {
		if err := cleanupTemplateReplicasWithLocators(ctx, templateID, []templateCleanupLocator{locator}, backend); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
			continue
		}
		if err := clearReplicaCleanupRequired(ctx, templateID, locator); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("clear cleanup flag for template %s on node %s: %w", templateID, locator.NodeID, err))
		}
	}
	return cleanupErr
}

func cleanupTemplateReplicasWithLocators(ctx context.Context, templateID string, locators []templateCleanupLocator, backend string) error {
	backend = pinnedCleanupBackend(backend)
	var cleanupErr error
	for _, locator := range locators {
		cleanupID := strings.TrimSpace(locator.TemplateVariantID)
		if cleanupID == "" {
			cleanupID = templateID
		}
		hostIP := localcache.ResolveNodeIP(locator.NodeID, locator.NodeIP)
		if hostIP == "" {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("cleanup template %s: missing node address for locator node=%s", templateID, locator.NodeID))
			continue
		}
		// v4: master sends only templateID + node identity. Cubelet derives
		// SnapshotPath + Objects from its local catalog (with deterministic
		// fallback) so master no longer needs to know any physical detail.
		rsp, err := cleanupTemplateOnCubelet(ctx, getCubeletAddrForDelete(hostIP), &cubeboxv1.CleanupTemplateRequest{
			RequestID:  uuid.NewString(),
			TemplateID: cleanupID,
			Backend:    backend,
		})
		if err != nil {
			if isIgnorableTemplateCleanupError(err) {
				continue
			}
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("cleanup template %s on node %s: %w", cleanupID, locator.NodeID, err))
			continue
		}
		if rsp.GetRet() != nil && int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
			if isIgnorableTemplateCleanupMessage(rsp.GetRet().GetRetMsg()) {
				continue
			}
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("cleanup template %s on node %s failed: %s", templateID, locator.NodeID, rsp.GetRet().GetRetMsg()))
		}
	}
	return cleanupErr
}

func isIgnorableTemplateCleanupError(err error) bool {
	if err == nil {
		return false
	}
	return isIgnorableTemplateCleanupMessage(err.Error())
}

func isIgnorableTemplateCleanupMessage(msg string) bool {
	msg = strings.ToLower(strings.TrimSpace(msg))
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "no such file") {
		return true
	}
	hasMissing := strings.Contains(msg, "not found") || strings.Contains(msg, "not exist") || strings.Contains(msg, "does not exist")
	hasTemplatePath := strings.Contains(msg, "snapshot") || strings.Contains(msg, "template") || strings.Contains(msg, "path") || strings.Contains(msg, "directory") || strings.Contains(msg, "file")
	return hasMissing && hasTemplatePath
}

func isIgnorableArtifactDeleteError(err error) bool {
	if err == nil {
		return false
	}
	return isIgnorableArtifactDeleteMessage(err.Error())
}

func isIgnorableArtifactDeleteMessage(msg string) bool {
	msg = strings.ToLower(strings.TrimSpace(msg))
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "no such image") {
		return true
	}
	hasMissing := strings.Contains(msg, "not found") || strings.Contains(msg, "not exist") || strings.Contains(msg, "does not exist")
	hasImage := strings.Contains(msg, "image")
	return hasMissing && hasImage
}

type sandboxListFunc func(context.Context, *sandboxtypes.ListCubeSandboxReq) *sandboxtypes.ListCubeSandboxRes

func listSandboxesForTemplateCheck(ctx context.Context, listFn sandboxListFunc, req *sandboxtypes.ListCubeSandboxReq, templateID string, matchHost func(*sandboxtypes.SandboxBriefData) bool) (bool, error) {
	rsp := listFn(ctx, req)
	if rsp == nil || rsp.Ret == nil {
		return false, errors.New("list sandbox returned empty response")
	}
	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		msg := strings.TrimSpace(rsp.Ret.RetMsg)
		if strings.HasPrefix(msg, "list sandbox failed:") {
			return false, errors.New(msg)
		}
		return false, fmt.Errorf("list sandbox failed: %s", msg)
	}
	for _, item := range rsp.Data {
		if item == nil {
			continue
		}
		if item.TemplateID != templateID && item.Labels[constants.CubeAnnotationAppSnapshotTemplateID] != templateID {
			continue
		}
		if matchHost == nil || matchHost(item) {
			return true, nil
		}
	}
	// doOneList/dealRspData stop draining items cleanly on ctx.Done() without
	// marking listFailed, so verify ctx wasn't cancelled before reporting unused.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func isTemplateInUseClusterWide(ctx context.Context, listFn sandboxListFunc, templateID, instanceType string, skipEmptyTemplateID, errorOnNoNodes bool) (bool, error) {
	if skipEmptyTemplateID && templateID == "" {
		return false, nil
	}
	// ListSandbox rejects Size <= 0; redo submission fails earlier with
	// ErrNoTemplateNodes when zero healthy nodes exist. Count through
	// healthyTemplateNodes so tests can stub one function: GetHealthyNodesByInstanceType
	// is inlined into this package and a gomonkey patch on it does not run.
	nodeCount := len(healthyTemplateNodes(instanceType))
	if nodeCount == 0 {
		if errorOnNoNodes {
			return false, fmt.Errorf("%w: no healthy nodes for instance type %s", ErrTemplateInUseCheckUnavailable, instanceType)
		}
		return false, nil
	}
	return listSandboxesForTemplateCheck(ctx, listFn, &sandboxtypes.ListCubeSandboxReq{
		RequestID:    uuid.New().String(),
		InstanceType: instanceType,
		StartIdx:     1,
		Size:         nodeCount,
	}, templateID, nil)
}

func isTemplateInUse(ctx context.Context, templateID, instanceType string) (bool, error) {
	return isTemplateInUseClusterWide(ctx, listTemplateSandboxes, templateID, instanceType, false, false)
}

func isTemplateInUseFailClosed(ctx context.Context, templateID, instanceType string) (bool, error) {
	return isTemplateInUseClusterWide(ctx, listRedoTemplateSandboxes, templateID, instanceType, true, false)
}

// isTemplateInUseForDelete is the delete guard: like redo it uses the
// fail-on-error list call, and unlike redo it treats "no healthy node to ask"
// as an error. A delete must not treat an unknown in-use state as unused,
// because that is what lets it remove artifacts a live sandbox still runs on.
func isTemplateInUseForDelete(ctx context.Context, templateID, instanceType string) (bool, error) {
	return isTemplateInUseClusterWide(ctx, listRedoTemplateSandboxes, templateID, instanceType, false, true)
}

// isTemplateInUseOnNodes reports whether templateID is referenced by any
// sandbox on targets. An empty targets slice means no nodes are affected and
// returns (false, nil).
func isTemplateInUseOnNodes(ctx context.Context, templateID, instanceType string, targets []*node.Node) (bool, error) {
	return templatePackagesInUseOnNodes(ctx, templateID, instanceType, targets, nil)
}

// A nil selection checks the entire template. Otherwise check the selected
// packages and consumers whose physical package ID is unknown.
func templatePackagesInUseOnNodes(ctx context.Context, templateID, instanceType string, targets []*node.Node, selected map[string]bool) (bool, error) {
	if templateID == "" || len(targets) == 0 {
		return false, nil
	}
	targetIDs := make([]string, 0, len(targets))
	checkNodeIDs := make(map[string]struct{}, len(targets))
	checkNodeIPs := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if target == nil {
			continue
		}
		if nodeID := strings.TrimSpace(target.ID()); nodeID != "" {
			if _, exists := checkNodeIDs[nodeID]; !exists {
				checkNodeIDs[nodeID] = struct{}{}
				targetIDs = append(targetIDs, nodeID)
			}
		}
		if nodeIP := strings.TrimSpace(target.HostIP()); nodeIP != "" {
			checkNodeIPs[nodeIP] = struct{}{}
		}
	}
	if len(targetIDs) == 0 {
		return false, nil
	}
	matchHost := func(item *sandboxtypes.SandboxBriefData) bool {
		// Older Masters did not stamp the physical ID. A missing label
		// cannot prove that the sandbox uses a different package.
		if id := item.Labels[constants.CubeAnnotationJFSTemplateVariantID]; selected != nil && id != "" && !selected[id] {
			return false
		}
		_, idOK := checkNodeIDs[strings.TrimSpace(item.HostID)]
		_, ipOK := checkNodeIPs[strings.TrimSpace(item.HostIP)]
		return idOK || ipOK
	}

	checkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	const maxConcurrentNodeChecks = 16
	sem := make(chan struct{}, maxConcurrentNodeChecks)
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstIn  bool
		firstErr error
	)
	for _, hostID := range targetIDs {
		hostID := hostID
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-checkCtx.Done():
				return
			}
			defer func() { <-sem }()

			inUse, err := listSandboxesForTemplateCheck(checkCtx, listRedoTemplateSandboxes, &sandboxtypes.ListCubeSandboxReq{
				RequestID:    uuid.New().String(),
				InstanceType: instanceType,
				HostID:       hostID,
			}, templateID, matchHost)
			if err != nil || inUse {
				once.Do(func() {
					firstIn = inUse
					firstErr = err
					cancel()
				})
			}
		}()
	}
	wg.Wait()
	if firstIn || firstErr != nil {
		return firstIn, firstErr
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, nil
}
