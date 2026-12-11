// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtemplate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cdp"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/membolt"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/multimeta"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

const (
	// runTemplateSnapshotDir / runTemplateConfigFile locate the cube-runtime
	// config inside a package metadata dir: <meta>/snapshot/config.json.
	runTemplateSnapshotDir = "snapshot"
	runTemplateConfigFile  = "config.json"
)

// Recovery lookups are replaceable so tests can verify backend isolation
// without accessing host mounts.
var recoverySnapshotKindRoot = storage.SnapshotKindRoot

type RunTemplateManager interface {
	SetInstanceType(instanceType string)

	EnsureCubeRunTemplate(ctx context.Context, templateID, backend string) (*templatetypes.LocalRunTemplate, error)

	ListLocalTemplates(context.Context) (map[string]*templatetypes.LocalRunTemplate, error)
}

var _ RunTemplateManager = &localCubeRunTemplateManager{}

type localCubeRunTemplateManager struct {
	clientSet              any
	templateLister         any
	nodeSnapshotLister     any
	nodedistributionLister any
	instanceType           string

	store *membolt.BoltCacheStore[*templatetypes.LocalRunTemplate]

	maxUnusedTemplateDuration time.Duration

	lock              sync.RWMutex
	unusedTemplateMap map[string]*unusedTemplate
}

func NewCubeRunTemplateManager(db multimeta.MetadataDBAPI, _ any) (*localCubeRunTemplateManager, error) {
	store, err := membolt.NewBoltCacheStore(db, taskIDKeyFunc, indexer, &templatetypes.LocalRunTemplate{})
	if err != nil {
		return nil, err
	}
	manager := &localCubeRunTemplateManager{
		store:                     store,
		unusedTemplateMap:         make(map[string]*unusedTemplate),
		maxUnusedTemplateDuration: 2 * 24 * time.Hour,
	}

	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeImage, &imageDeleteHook{manager})
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeStorageBaseBlock, &baseBlockDeleteHook{manager})
	cdp.RegisterDeleteProtectionHook(cdp.ResourceTypeVmSnapshot, &snapshotDeleteHook{manager})
	return manager, nil
}

func (h *localCubeRunTemplateManager) IsReady() bool {
	return h.instanceType != ""
}

func (h *localCubeRunTemplateManager) ListLocalTemplates(ctx context.Context) (map[string]*templatetypes.LocalRunTemplate, error) {
	if !h.IsReady() {
		return nil, fmt.Errorf("local template manager is not ready")
	}
	if err := h.recoverLocalTemplatesFromSnapshotRoot(ctx, constants.DefaultSnapshotDir, ""); err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Warn("failed to recover local templates from snapshot root")
	}
	if err := h.recoverBackendMetadataHomes(ctx, cow.BackendXFS, "cubebox", ""); err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Warn("failed to recover local templates from xfs snapshot root")
	}
	if err := h.recoverBackendMetadataHomes(ctx, cow.BackendJFS, "cubebox", ""); err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Warn("failed to recover local templates from jfs snapshot root")
	}
	// Hybrid keeps its catalog under <work>/cubestor/snapshots, same layout as
	// xfs/s3, so the generic metadata-home recovery applies.
	if err := h.recoverBackendMetadataHomes(ctx, cow.BackendCubestor, "cubebox", ""); err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Warn("failed to recover local templates from cubestor snapshot root")
	}
	if err := h.recoverS3LocalTemplates(ctx, ""); err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Warn("failed to recover local templates from s3 snapshot root")
	}
	if err := h.removeMissingLocalTemplates(ctx); err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Warn("failed to remove missing local templates")
	}
	templates, err := h.store.ListGeneric()
	if err != nil {
		log.G(ctx).WithFields(CubeLog.Fields{
			"err": err.Error(),
		}).Error("failed to list local templates")
		return nil, err
	}
	templateMap := make(map[string]*templatetypes.LocalRunTemplate)
	for _, template := range templates {
		if template == nil {
			continue
		}
		if storage.S3PackageOperationInProgress(template.TemplateID) {
			continue
		}
		templateMap[template.TemplateID] = template.Clone()
	}
	return templateMap, nil
}

// removeMissingLocalTemplates reconciles the persisted local-template store
// with snapshot data on disk. CleanupTemplate removes snapshot directories,
// but historical records may remain in this store and otherwise continue to
// be reported in every node heartbeat.
func (h *localCubeRunTemplateManager) removeMissingLocalTemplates(ctx context.Context) error {
	templates, err := h.store.ListGeneric()
	if err != nil {
		return err
	}
	for _, template := range templates {
		if template == nil {
			continue
		}
		snapshotPath := strings.TrimSpace(template.Snapshot.Snapshot.Path)
		if snapshotPath == "" {
			continue
		}
		exists, err := utils.DenExist(snapshotPath)
		if err != nil {
			log.G(ctx).WithFields(CubeLog.Fields{
				"template_id": template.TemplateID,
				"path":        snapshotPath,
				"err":         err.Error(),
			}).Warn("failed to inspect local template path")
			continue
		}
		if exists {
			continue
		}

		// Snapshot writers build the replacement under <snapshotPath>.tmp,
		// then remove the old final directory and rename the temporary one.
		// During that publish window the final path is briefly absent. Check
		// the temporary path, then the final path again in case the rename
		// completed between the two checks, before treating metadata as stale.
		for _, path := range []string{snapshotPath + ".tmp", snapshotPath} {
			exists, err = utils.DenExist(path)
			if err != nil {
				log.G(ctx).WithFields(CubeLog.Fields{
					"template_id": template.TemplateID,
					"path":        path,
					"err":         err.Error(),
				}).Warn("failed to inspect local template path")
				break
			}
			if exists {
				break
			}
		}
		if err != nil || exists {
			continue
		}
		if err := h.store.Delete(template); err != nil {
			return fmt.Errorf("delete missing local template %s: %w", template.TemplateID, err)
		}
		log.G(ctx).WithFields(CubeLog.Fields{
			"template_id": template.TemplateID,
			"path":        snapshotPath,
		}).Info("removed missing local template metadata")
	}
	return nil
}

func (h *localCubeRunTemplateManager) EnsureCubeRunTemplate(ctx context.Context, templateID, backend string) (*templatetypes.LocalRunTemplate, error) {
	h.lock.Lock()
	delete(h.unusedTemplateMap, templateID)
	h.lock.Unlock()

	if !h.IsReady() {
		return nil, fmt.Errorf("local template manager is not ready")
	}
	cloned, err := h.cloneAndHydrate(templateID)
	if err != nil {
		return nil, err
	}
	if cloned != nil {
		if normalized, _ := cow.NormalizeBackend(backend); normalized == cow.BackendCubestor {
			entry, err := storage.GetLocalSnapshotFor(ctx, normalized, templateID)
			if err != nil {
				return nil, err
			}
			cloned.Snapshot.Snapshot.Path = entry.MetaDir
		}
		return cloned, nil
	}
	backend, err = cow.NormalizeBackend(backend)
	if err != nil {
		return nil, err
	}
	reportRecoveryError := func(err error) {
		if err != nil {
			log.G(ctx).WithFields(CubeLog.Fields{
				"template_id": templateID,
				"backend":     backend,
				"err":         err.Error(),
			}).Warn("failed to recover run template")
		}
	}
	// Only inspect the requested backend. In particular, a local XFS miss
	// must never wait for a shared JuiceFS mount or scan other nodes.
	switch backend {
	case cow.BackendXFS:
		reportRecoveryError(h.recoverLocalTemplatesFromSnapshotRoot(ctx, constants.DefaultSnapshotDir, templateID))
		if cloned, err := h.cloneAndHydrate(templateID); err != nil || cloned != nil {
			return cloned, err
		}
		reportRecoveryError(h.recoverBackendMetadataHomes(ctx, backend, "cubebox", templateID))
	case cow.BackendS3:
		reportRecoveryError(h.recoverS3LocalTemplates(ctx, templateID))
	case cow.BackendJFS:
		reportRecoveryError(h.recoverBackendMetadataHomes(ctx, backend, "cubebox", templateID))
		if cloned, err := h.cloneAndHydrate(templateID); err != nil || cloned != nil {
			return cloned, err
		}
	case cow.BackendCubestor:
		// Hybrid publishes the same metadata home + catalog layout under
		// <work>/cubestor, and the rootfs/memory objects are resolved through the
		// cubestor Store by name, so metadata recovery alone makes the template
		// runnable on any node that can reach the shared remote directory.
		reportRecoveryError(h.recoverBackendMetadataHomes(ctx, backend, "cubebox", templateID))
		if cloned, err := h.cloneAndHydrate(templateID); err != nil || cloned != nil {
			return cloned, err
		}
	}
	cloned, err = h.cloneAndHydrate(templateID)
	if err != nil {
		return nil, err
	}
	if cloned != nil {
		return cloned, nil
	}
	log.G(ctx).WithFields(CubeLog.Fields{
		"template_id": templateID,
	}).Warn("template is not available in local metadata store")
	return nil, fmt.Errorf("template %s is not available locally", templateID)
}

func (h *localCubeRunTemplateManager) SetInstanceType(instanceType string) {
	h.instanceType = instanceType
}

func (h *localCubeRunTemplateManager) recoverS3LocalTemplates(ctx context.Context, templateID string) error {
	// Heartbeat recovery has no template id. S3 config.json lives on a metadata
	// disk that Finalize unmounts, so a directory scan alone sees empty homes
	// and drops every local S3 template after Cubelet restarts. Mount each
	// package home first; a known id still mounts only that package.
	for _, id := range s3RecoveryIDs(ctx, templateID, s3SnapshotKindRoots()) {
		mountS3PackageMetadataForRecovery(ctx, id)
	}
	return h.recoverBackendMetadataHomes(ctx, cow.BackendS3, "s3", templateID)
}

func s3SnapshotKindRoots() []string {
	return []string{
		storage.SnapshotKindRoot(cow.BackendS3, storage.SnapshotKindNormal),
		storage.SnapshotKindRoot(cow.BackendS3, storage.SnapshotKindPause),
	}
}

// s3RecoveryIDs is the set of S3 packages whose metadata disk must be mounted
// before the host scan can see snapshot/config.json. A specific id mounts
// only that package. An empty id lists package homes under the snapshot roots;
// those directories survive reboot even while the metadata disk is unmounted.
func s3RecoveryIDs(ctx context.Context, templateID string, roots []string) []string {
	if id := strings.TrimSpace(templateID); id != "" {
		return []string{id}
	}
	return s3PackageIDsUnder(ctx, roots...)
}

func s3PackageIDsUnder(ctx context.Context, roots ...string) []string {
	seen := map[string]struct{}{}
	var ids []string
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			if !os.IsNotExist(err) {
				log.G(ctx).WithFields(CubeLog.Fields{
					"path": root,
					"err":  err.Error(),
				}).Warn("failed to list s3 snapshot homes for template recovery")
			}
			continue
		}
		// Sandbox homes share <work>/s3/snapshots/<id> with template packages.
		// Only tpl- directories there are packages. pause-snapshots holds
		// pause packages, not sandbox homes.
		pause := filepath.Base(root) == storage.SnapshotKindPause
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			name := ent.Name()
			if name == "" || strings.HasSuffix(name, ".tmp") {
				continue
			}
			if !pause && !strings.HasPrefix(name, "tpl-") {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			ids = append(ids, name)
		}
	}
	sort.Strings(ids)
	return ids
}

// mountS3PackageMetadataForRecovery makes an S3 package's run-template
// metadata readable before the recovery scan looks for it.
//
// config.json lives on the package metadata disk, which Finalize seals and
// unmounts, so a package that is on this node still shows an empty metadata
// dir on the host. Mounting it here is what lets a package imported from
// another node stand in for a template that was never built locally.
func mountS3PackageMetadataForRecovery(ctx context.Context, templateID string) {
	id := strings.TrimSpace(templateID)
	if id == "" {
		return
	}
	for _, kind := range []string{storage.SnapshotKindNormal, storage.SnapshotKindPause} {
		home := storage.SnapshotHome(cow.BackendS3, kind, id)
		if home == "" {
			continue
		}
		if st, err := os.Stat(home); err != nil || !st.IsDir() {
			continue
		}
		if _, err := os.Stat(metadataHomeConfigPath(home)); err == nil {
			return
		}
		metaDir := filepath.Join(home, storage.SnapshotMetadataDir)
		if err := storage.MountS3MetadataForRecovery(ctx, cow.BackendS3, id, metaDir); err != nil {
			log.G(ctx).WithFields(CubeLog.Fields{
				"template_id": id,
				"meta_dir":    metaDir,
				"err":         err.Error(),
			}).Warn("failed to mount s3 package metadata for template recovery")
		}
		return
	}
}

// metadataHomeConfigPath is the cube-runtime config a package home must have
// for the recovery scan to accept it as a run template.
func metadataHomeConfigPath(home string) string {
	return filepath.Join(home, storage.SnapshotMetadataDir, runTemplateSnapshotDir, runTemplateConfigFile)
}

func (h *localCubeRunTemplateManager) recoverBackendMetadataHomes(ctx context.Context, backend, media, templateID string) error {
	// Shared backends (Hybrid, JFS) publish complete packages whose spec links
	// are created before publication. Discovery/recovery must stay read-only so
	// periodic scans never mutate shared directories or race remote cleanup.
	allowSpecLinkRepair := backend != cow.BackendCubestor && backend != cow.BackendJFS
	if backend == cow.BackendCubestor && templateID != "" {
		// On-demand lookup checks local first and falls back to the shared
		// remote catalog for this specific snapshot ID. Periodic heartbeat
		// scans (templateID == "") intentionally skip the remote JuiceFS tree
		// and fall through to the local-only cubestor root below so idle nodes
		// do not walk remote JuiceFS directories every heartbeat.
		entry, err := storage.GetLocalSnapshotFor(ctx, backend, templateID)
		if err != nil {
			return err
		}
		return h.recoverMetadataHomes(ctx, filepath.Dir(entry.SnapshotPath), media, entry.SnapshotID, allowSpecLinkRepair)
	}
	var first error
	for _, kind := range []string{storage.SnapshotKindNormal, storage.SnapshotKindPause} {
		if err := h.recoverMetadataHomes(ctx, recoverySnapshotKindRoot(backend, kind), media, templateID, allowSpecLinkRepair); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (h *localCubeRunTemplateManager) recoverMetadataHomes(ctx context.Context, kindRoot, media, templateID string, allowSpecLinkRepair bool) error {
	if kindRoot == "" {
		return nil
	}
	pattern := metadataHomeConfigPath(filepath.Join(kindRoot, "*"))
	if templateID != "" {
		pattern = metadataHomeConfigPath(filepath.Join(kindRoot, templateID))
	}
	configPaths, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, configPath := range configPaths {
		metaDir := filepath.Dir(filepath.Dir(configPath))
		home := filepath.Dir(metaDir)
		if media == cow.BackendS3 && storage.S3PackageOperationInProgress(filepath.Base(home)) {
			continue
		}
		template := recoveredS3LocalTemplate(home, metaDir)
		if template == nil {
			continue
		}
		if allowSpecLinkRepair && !storage.IsSharedSnapshotPath(home) {
			if entry, err := storage.ReadSnapshotCatalogAt(home); err == nil && entry != nil {
				_ = storage.EnsureShimSpecDirLink(home, entry.SpecDir)
			}
		}
		if media != "" {
			template.Snapshot.Snapshot.Media = media
		}
		if err := h.store.Update(template); err != nil {
			log.G(ctx).WithFields(CubeLog.Fields{
				"template_id": template.TemplateID,
				"path":        template.Snapshot.Snapshot.Path,
				"err":         err.Error(),
			}).Warn("failed to persist recovered local template")
		}
	}
	return nil
}

func recoveredS3LocalTemplate(home, metaDir string) *templatetypes.LocalRunTemplate {
	if home == "" || metaDir == "" {
		return nil
	}
	home = filepath.Clean(home)
	metaDir = filepath.Clean(metaDir)
	if isTemporarySnapshotPath(home) {
		return nil
	}
	configPath := filepath.Join(metaDir, runTemplateSnapshotDir, runTemplateConfigFile)
	if _, err := os.Stat(configPath); err != nil {
		return nil
	}
	templateID := filepath.Base(home)
	if templateID == "." || templateID == string(filepath.Separator) || templateID == "" {
		return nil
	}
	template := &templatetypes.LocalRunTemplate{
		DistributionReference: templatetypes.DistributionReference{
			Namespace:          "default",
			Name:               "recovered-" + templateID,
			DistributionName:   "recovered-" + templateID,
			DistributionTaskID: "recovered-" + templateID,
			TemplateID:         templateID,
		},
		Snapshot: templatetypes.LocalSnapshot{
			Snapshot: templatetypes.Snapshot{
				ID:    templateID,
				Media: "s3",
				Path:  metaDir,
			},
		},
		Volumes:  map[string]templatetypes.LocalBaseVolume{},
		Componts: map[string]templatetypes.LocalComponent{},
	}
	hydrateLocalTemplateComponentVersions(template)
	return template
}

func (h *localCubeRunTemplateManager) recoverLocalTemplatesFromSnapshotRoot(ctx context.Context, snapshotRoot string, templateID string) error {
	if snapshotRoot == "" {
		return nil
	}
	pattern := filepath.Join(snapshotRoot, "*", "*", "*", "snapshot", "config.json")
	if templateID != "" {
		pattern = filepath.Join(snapshotRoot, "*", templateID, "*", "snapshot", "config.json")
	}
	configPaths, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, configPath := range configPaths {
		basePath := filepath.Dir(filepath.Dir(configPath))
		template := recoveredLocalTemplateFromSnapshotPath(basePath)
		if template == nil {
			continue
		}
		if err := h.store.Update(template); err != nil {
			log.G(ctx).WithFields(CubeLog.Fields{
				"template_id": template.TemplateID,
				"path":        template.Snapshot.Snapshot.Path,
				"err":         err.Error(),
			}).Warn("failed to persist recovered local template")
		}
	}
	return nil
}

func recoveredLocalTemplateFromSnapshotPath(snapshotPath string) *templatetypes.LocalRunTemplate {
	if snapshotPath == "" {
		return nil
	}
	snapshotPath = filepath.Clean(snapshotPath)
	if isTemporarySnapshotPath(snapshotPath) {
		return nil
	}
	configPath := filepath.Join(snapshotPath, "snapshot", "config.json")
	if _, err := os.Stat(configPath); err != nil {
		return nil
	}
	specID := filepath.Base(snapshotPath)
	templateDir := filepath.Dir(snapshotPath)
	templateID := filepath.Base(templateDir)
	if templateID == "." || templateID == string(filepath.Separator) || templateID == "" {
		return nil
	}
	instanceType := filepath.Base(filepath.Dir(templateDir))
	template := &templatetypes.LocalRunTemplate{
		DistributionReference: templatetypes.DistributionReference{
			Namespace:          "default",
			Name:               "recovered-" + templateID,
			DistributionName:   "recovered-" + templateID,
			DistributionTaskID: "recovered-" + templateID,
			TemplateID:         templateID,
		},
		Snapshot: templatetypes.LocalSnapshot{
			Snapshot: templatetypes.Snapshot{
				ID:    specID,
				Media: instanceType,
				Path:  snapshotPath,
			},
		},
		Volumes:  map[string]templatetypes.LocalBaseVolume{},
		Componts: map[string]templatetypes.LocalComponent{},
	}
	hydrateLocalTemplateComponentVersions(template)
	return template
}

func isTemporarySnapshotPath(snapshotPath string) bool {
	base := filepath.Base(filepath.Clean(snapshotPath))
	return strings.HasSuffix(base, ".tmp")
}

func (h *localCubeRunTemplateManager) cloneAndHydrate(templateID string) (*templatetypes.LocalRunTemplate, error) {
	templates, err := h.store.ByIndexGeneric(templateIDIndexerKey, templateID)
	if err != nil {
		return nil, err
	}
	for _, template := range templates {
		if template == nil {
			continue
		}
		cloned := template.Clone()
		hydrateLocalTemplateComponentVersions(cloned)
		return cloned, nil
	}
	return nil, nil
}

func hydrateLocalTemplateComponentVersions(local *templatetypes.LocalRunTemplate) {
	if local == nil {
		return
	}
	if len(templatetypes.VersionMapFromComponts(local)) > 0 {
		return
	}
	snapshotPath := local.Snapshot.Snapshot.Path
	if snapshotPath == "" {
		return
	}
	entry, err := storage.ReadSnapshotCatalogAt(snapshotPath)
	if err != nil || entry == nil || len(entry.ComponentVersions) == 0 {
		return
	}
	templatetypes.ApplyVersionMap(local, entry.ComponentVersions)
}

type unusedTemplate struct {
	localTemplate *templatetypes.LocalRunTemplate
	detectedTime  time.Time
}
