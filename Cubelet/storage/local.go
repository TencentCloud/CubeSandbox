// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/tomlext"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cdp"
	dynamConf "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/multilock"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/multimeta"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/plugin"
	jsoniter "github.com/json-iterator/go"
	bolt "go.etcd.io/bbolt"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/Cubelet/api/services/multimetadb/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

type local struct {
	config *Config

	poolFormat sync.Map

	tmpPoolFormat sync.Map

	otherFormatPath           string
	cubeboxTemplateFormatPath string
	diskSize                  int64
	diskWarningSize           int64
	usedDiskSize              atomic.Int64

	capBlocks, capInodes atomic.Int32
	db                   *utils.CubeStore
	hostInfo             *HostStorageMeta
	cubeboxAPI           cubes.CubeboxAPI
	multiLock            *multilock.MultiLock
	cowEngine            *cubecow.Engine
	cowManager           cowVolumeManager // XFS / xfscow Store (reflink handle)
	cubestorManager      cowVolumeManager // cubestor/nbdkit local-XFS overlay Store
	jfsInitMu            sync.Mutex       // serializes jfs handle initialization and close
	jfsStateMu           sync.RWMutex
	jfsCowEngine         *cubecow.Engine
	jfsCowManager        cowVolumeManager // jfs Store (reflink handle on JuiceFS)
	jfsInitCancel        context.CancelFunc

	// rcDB is the dedicated bbolt DB for the plugin-volume reference-count store.
	// It is a sibling file to meta.db in the same db directory.
	rcDB    *bolt.DB
	rcStore *refcount.Store

	rootfsResizePreflight RootfsResizePreflightFunc
}

// RootfsResizePreflightFunc gates create-time online rootfs expansion before
// storage allocates or resizes the rootfs volume. The needsResize predicate is
// invoked lazily only when the pinned components lack resize capability, so the
// normal resize-capable create path avoids an extra source-size lookup.
type RootfsResizePreflightFunc func(ctx context.Context, opts *workflow.CreateContext, needsResize func() bool) error

// RootfsResizePreflightSetter is implemented by the storage plugin so the
// cubebox service can register its capability gate at init time.
type RootfsResizePreflightSetter interface {
	SetRootfsResizePreflight(fn RootfsResizePreflightFunc)
}

func (l *local) SetRootfsResizePreflight(fn RootfsResizePreflightFunc) {
	if l == nil {
		return
	}
	l.rootfsResizePreflight = fn
}

type HostStorageMeta struct {
	InstanceID string
	IP         string
}

var localStorage = &local{}

var cowResetNodeStorage = func(engine *cubecow.Engine) error {
	return engine.ResetNodeStorage()
}

var (
	defaultPoolSize                = 500
	defaultPoolWorkers             = 8
	defaultPoolTriggerIntervalInMs = 1000
	defaultWarningPercent          = 100
	defaultFormatSize              = "1Gi"
	defaultCmdTimeout              = 30 * time.Second

	unifiedStorageSize        = resource.MustParse(defaultFormatSize)
	otherFormatSize           = "othersv2"
	cubeboxTemplateFormatSize = "cubebox"
	defaultDiskUUID           = "ef5c2893-ddbd-4d6e-bef6-3853c31d5b94"
	emptyDir                  = "emptydir"
	failoverDir               = "failoverdir"
	dbDir                     = "db"

	bucketName                 = "emptydir/v1"
	stubKeyName                = "cube_stub"
	emptyDirInnerSourcePath    = "disk"
	defaultFreeBlocksThreshold = int32(15)
	defaultFreeInodesThreshold = int32(15)

	dbBucketList = []*multimeta.BucketDefineInternal{
		{
			BucketDefine: &multimetadb.BucketDefine{
				Name:     bucketName,
				DbName:   "storage",
				Describe: "storage plugin db",
			},
		},
		{
			BucketDefine: &multimetadb.BucketDefine{
				Name:     nfsBucketName,
				DbName:   "storage",
				Describe: "storage plugin db",
			},
		},
	}
	nfsBucketName  = "nfs/v1"
	failoverNfsDir = "nfsfailoverdir"
	randomSeed     = rand.New(rand.NewSource(time.Now().UnixNano()))
)

const (
	baseFileName         = "base.raw"
	formatFileName       = "format"
	storageMetricDB      = "cube-storage-db"
	storageMetricNewFile = "cube-storage-new"
)

func (l *local) useCowStorage() bool {
	return l != nil && l.config != nil && l.config.StorageBackend == "cubecow"
}

func (l *local) ensureCowManager() error {
	if l.cowEngine == nil {
		// Tests inject Stores without a live cubecow engine. Production
		// plugin init always sets the engine before this runs.
		if l.cowManager != nil {
			return nil
		}
		if l.useCowStorage() {
			return fmt.Errorf("cubecow engine not initialized")
		}
		return nil
	}
	if l.cowManager == nil {
		l.cowManager = newCowVolumeManager(l.cowEngine)
	}
	return nil
}

func (l *local) resetCowNodeStorage() error {
	if !l.useCowStorage() {
		return nil
	}
	if l.cowEngine == nil {
		return fmt.Errorf("cubecow engine not initialized")
	}
	if err := cowResetNodeStorage(l.cowEngine); err != nil {
		return fmt.Errorf("reset cubecow xfs storage: %w", err)
	}
	// JFS is a cluster-wide namespace. A node reset must never call
	// reset_node_storage on that handle because it would erase objects owned
	// by every other node. Normal object lifecycle cleanup is driven by Cube.
	return l.Close()
}

func (l *local) cleanupCowStateOnDisk() error {
	if !l.useCowStorage() {
		return nil
	}
	rootDir, err := l.config.cowReflinkRootDir()
	if err != nil {
		return err
	}
	if rootDir == "" {
		// External cubecow.toml owns its own layout; skip best-effort
		// cleanup rather than reach into a directory we did not pick.
		return nil
	}
	volumesDir := filepath.Join(path.Clean(rootDir), "volumes")
	if err := os.RemoveAll(volumesDir); err != nil {
		return fmt.Errorf("%v RemoveAll cubecow reflink volumes dir failed:%v", volumesDir, err.Error())
	}
	return nil
}

func (l *local) reinitCowEngine() error {
	if !l.useCowStorage() {
		return nil
	}
	if l.cowEngine == nil {
		engine, initSource, err := initCowEngine(l.config)
		if err != nil {
			return err
		}
		l.cowEngine = engine
		CubeLog.Infof("cubecow xfs handle initialized from %s", initSource)
	}
	return nil
}

// isDynamicDeviceBackend reports whether backend hands out transient block
// device paths (/dev/nvmeXn1, /dev/nbdN) that cannot be cached across restarts
// and must be resolved on demand by the live request.
func isDynamicDeviceBackend(backend string) bool {
	return IsCubestorBackend(backend)
}

// resolveDynamicVolumePaths fills empty transient device paths for the volumes
// of one sandbox on dynamically attached backends (cubestor). Call it from the
// request that is about to open those disks. Recorded paths stay cleared across
// restarts because cubestord reassigns /dev/nbd on every attach.
func (l *local) resolveDynamicVolumePaths(ctx context.Context, info *StorageInfo) error {
	if info == nil {
		return nil
	}
	backend := storageBackendFromInfo(info)
	if !isDynamicDeviceBackend(backend) {
		return nil
	}
	store, err := l.storeForBackend(backend)
	if err != nil {
		return err
	}
	for _, volume := range info.Volumes {
		if volume == nil || strings.TrimSpace(volume.VolumeName) == "" || strings.TrimSpace(volume.FilePath) != "" {
			continue
		}
		kind := volume.Kind
		if strings.TrimSpace(kind) == "" {
			kind = cowKindVolume
		}
		path, err := store.ResolveDevPath(ctx, volume.VolumeName, kind)
		if err != nil {
			return fmt.Errorf("resolve %s volume %s: %w", backend, volume.VolumeName, err)
		}
		if strings.TrimSpace(path) == "" {
			return fmt.Errorf("resolve %s volume %s: empty device path", backend, volume.VolumeName)
		}
		volume.FilePath = path
	}
	return nil
}

func (l *local) refreshCowPaths(info *StorageInfo) error {
	if info == nil || len(info.Volumes) == 0 {
		return nil
	}
	backend := storageBackendFromInfo(info)
	if isDynamicDeviceBackend(backend) {
		// Dynamically attached backends hand out transient device paths. A
		// stale /dev/nvmeXn1 or /dev/nbdN can later belong to another object,
		// and resolving every recorded object here would exhaust devices.
		// Drop paths and let the live request resolve only what it needs.
		for _, volume := range info.Volumes {
			if volume != nil && strings.TrimSpace(volume.VolumeName) != "" {
				volume.FilePath = ""
			}
		}
		return nil
	}
	store, err := l.storeForBackend(backend)
	if err != nil {
		if !l.useCowStorage() {
			return nil
		}
		return err
	}
	return refreshStorageInfoPathsWithManager(context.Background(), info, store)
}

type StateRecoverer interface {
	RecoverStorageState(ctx context.Context) error
	RecoverSandboxStorage(ctx context.Context, sandboxID string) error
}

func (l *local) RecoverStorageState(ctx context.Context) error {
	if !l.useCowStorage() || l.db == nil {
		return nil
	}

	all, err := l.readAllFileInfo()
	if err != nil {
		return err
	}
	for id, data := range all {
		if id == stubKeyName {
			continue
		}
		info := &StorageInfo{}
		if err := jsoniter.ConfigFastest.Unmarshal(data, info); err != nil {
			return fmt.Errorf("unmarshal storage info %s during recover: %w", id, err)
		}
		if err := l.recoverStorageInfo(ctx, id, info); err != nil {
			// If the underlying cubecow volume / snapshot is gone (typical
			// after a crash mid-template-build, where the build-rootfs
			// volume has been cleaned up but the storage-info entry was
			// never erased), the storage info is stale by definition.
			// Drop the entry instead of preventing the whole node from
			// coming back online: keeping cubelet hard-fatal here means a
			// single broken sandbox / template build can wedge the node
			// permanently and require manual DB surgery.
			var missingErr *CowObjectMissingError
			if errors.As(err, &missingErr) {
				CubeLog.Warnf("storage recover: dropping stale entry id=%s (cubecow object %q kind=%s gone): %v",
					id, missingErr.VolumeName, missingErr.Kind, err)
				if delErr := l.db.Delete(bucketName, id); delErr != nil &&
					!errors.Is(delErr, utils.ErrorKeyNotFound) &&
					!errors.Is(delErr, utils.ErrorBucketNotFound) {
					CubeLog.Warnf("storage recover: failed to drop stale entry %s from db: %v", id, delErr)
				}
				_ = atomicDelete(filepath.Join(l.failoverDir(), id))
				continue
			}
			// A jfs file path is stable across restarts, so a sandbox
			// recorded before the JuiceFS mount came back keeps a valid
			// one; only the refresh is skipped.
			if errors.Is(err, ErrJFSNotReady) || errors.Is(err, ErrJFSNotConfigured) {
				CubeLog.Warnf("storage recover: skipping id=%s while jfs storage is unavailable: %v", id, err)
				continue
			}
			return err
		}
	}
	return nil
}

func (l *local) RecoverSandboxStorage(ctx context.Context, sandboxID string) error {
	if !l.useCowStorage() || sandboxID == "" {
		return nil
	}

	info, err := l.readBackendFileInfoRaw(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return nil
		}
		return err
	}
	return l.recoverStorageInfo(ctx, sandboxID, info)
}

func (l *local) recoverStorageInfo(ctx context.Context, id string, info *StorageInfo) error {
	if info == nil {
		return nil
	}
	if isDynamicDeviceBackend(storageBackendFromInfo(info)) {
		// Boot does nothing for a dynamically attached sandbox (cubestor).
		// Every disk it needs is resolved and attached by the request that uses
		// it, and a restarted Cubelet cannot tell a leftover from a disk a live
		// sandbox is reading, so guessing would be unsafe. refreshCowPaths
		// drops the stale device path, so there is nothing to persist here.
		return nil
	}
	if err := l.refreshCowPaths(info); err != nil {
		return fmt.Errorf("recover storage info %s: %w", id, err)
	}
	if err := l.writeBackendFileInfo(ctx, id, info); err != nil {
		return fmt.Errorf("persist recovered storage info %s: %w", id, err)
	}
	return nil
}

func (l *local) init(ic *plugin.InitContext) error {
	l.multiLock = multilock.NewMultiLock(multilock.NewMultiLockOptions())
	if l.config.WarningPercent <= 0 {
		l.config.WarningPercent = int64(defaultWarningPercent)
	}
	if l.config.BaseDiskUUID == "" {
		l.config.BaseDiskUUID = defaultDiskUUID
	}
	if l.config.FAdviseSize <= 0 {
		l.config.FAdviseSize = 256 * 1024
	}
	if l.config.FreeBlocksThreshold <= 0 {
		l.config.FreeBlocksThreshold = defaultFreeBlocksThreshold
	}
	if l.config.FreeInodesThreshold <= 0 {
		l.config.FreeInodesThreshold = defaultFreeInodesThreshold
	}

	if l.useCowStorage() {
		for _, d := range []string{l.config.RootPath, l.config.DataPath} {
			if err := os.MkdirAll(path.Clean(d), os.ModeDir|0755); err != nil {
				return fmt.Errorf("%v  MkdirAll failed:%v", d, err.Error())
			}
		}
		if DirtySnapshotsOn() {
			removeWhatTheProcessesLeft(l.config.DataPath)
			removeWhatTheSnappersLeft()
		}
		if err := l.initDb(); err != nil {
			return err
		}
		if err := l.ensureCowManager(); err != nil {
			return err
		}
		if err := l.RecoverStorageState(ic.Context); err != nil {
			return err
		}
	} else {
		if l.config.PoolSize <= 0 {
			l.config.PoolSize = defaultPoolSize
		}
		if l.config.PoolWorkers <= 0 {
			l.config.PoolWorkers = defaultPoolWorkers
		}
		if l.config.PoolTriggerIntervalInMs <= 0 {
			l.config.PoolTriggerIntervalInMs = defaultPoolTriggerIntervalInMs
		}
		q, err := resource.ParseQuantity(l.config.DiskSize)
		if err != nil {
			CubeLog.Errorf("invalid DiskSize :%s", l.config.DiskSize)
			return err
		}
		l.diskSize = q.Value()
		l.diskWarningSize = l.diskSize * l.config.WarningPercent / 100
		if len(l.config.PoolDefaultFormatSizeList) == 0 {
			l.config.PoolDefaultFormatSizeList = append(l.config.PoolDefaultFormatSizeList, defaultFormatSize)
		}
		for _, d := range []string{l.config.RootPath, l.config.DataPath} {
			if err := os.MkdirAll(path.Clean(d), os.ModeDir|0755); err != nil {
				return fmt.Errorf("%v  MkdirAll failed:%v", d, err.Error())
			}
		}
		if err := l.initDb(); err != nil {
			return err
		}
		if err := l.initEmptyDir(); err != nil {
			return err
		}
	}

	if err := l.initHostInfo(); err != nil {
		return err
	}
	if l.config.ReconcileInterval == 0 {
		l.config.ReconcileInterval = tomlext.FromStdTime(5 * time.Minute)
	}
	go l.loopReconcile(ic.Context)
	go l.loopUpdateStatus(ic.Context)
	return nil
}

func (l *local) loopUpdateStatus(context context.Context) {
	gcTicker := time.NewTicker(tomlext.ToStdTime(l.config.ReconcileInterval))
	defer gcTicker.Stop()

	for {
		select {
		case <-gcTicker.C:
			l.updateBlocksCap()
		case <-context.Done():
			return
		}
	}
}

func (l *local) Close() error {
	var closeErr error
	if cubestor, ok := l.cubestorManager.(*HybridStore); ok && cubestor != nil {
		if err := cubestor.Close(context.Background()); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	l.cubestorManager = nil
	if l.cowEngine != nil {
		l.cowEngine.Close()
		l.cowEngine = nil
	}
	l.closeJFSCow()
	l.cowManager = nil
	return closeErr
}

func (l *local) initHostInfo() error {
	identity, err := utils.GetHostIdentity()
	if err != nil {
		return fmt.Errorf("get host identity failed: %w", err)
	}
	l.hostInfo = &HostStorageMeta{
		InstanceID: identity.InstanceID,
		IP:         identity.LocalIPv4,
	}

	return nil
}

func (l *local) initEmptyDir() error {
	basePath := filepath.Join(l.config.DataPath, emptyDir)
	l.otherFormatPath = filepath.Join(basePath, otherFormatSize)
	failoverPath := filepath.Join(l.config.DataPath, failoverDir)
	l.cubeboxTemplateFormatPath = filepath.Join(basePath, cubeboxTemplateFormatSize)
	for _, d := range []string{basePath, failoverPath, l.otherFormatPath, l.cubeboxTemplateFormatPath} {
		if err := os.MkdirAll(path.Clean(d), os.ModeDir|0755); err != nil {
			return fmt.Errorf("%v  MkdirAll failed:%v", d, err.Error())
		}
	}

	dirtyList := l.listDirtyStorage()

	if err := l.initFormatPool(basePath, dirtyList); err != nil {
		return err
	}

	if err := l.initOtherFormatPool(dirtyList); err != nil {
		return err
	}

	if err := l.initCubeboxFormatPool(); err != nil {
		return err
	}
	return nil
}

func (l *local) initFormatPool(basePath string, dirtyList map[string]bool) error {

	for _, s := range l.config.PoolDefaultFormatSizeList {
		q, err := resource.ParseQuantity(s)
		if err != nil {
			CubeLog.Errorf("PoolDefaultFormatSizeList :%s parse fail", s)
			continue
		}
		baseFormatPath := filepath.Join(basePath, q.String())
		if err := os.MkdirAll(baseFormatPath, os.ModeDir|0755); err != nil {
			return fmt.Errorf("init dir  [%s]] failed, %s", baseFormatPath, err.Error())
		}

		switch l.config.PoolType {
		case cp_type:
			p := &pool{
				l:                       l,
				format:                  q.String(),
				formatSizeInByte:        q.Value(),
				baseFormatPath:          baseFormatPath,
				cap:                     dynamConf.GetPoolSizeForInit(l.config.PoolSize),
				poolWorkers:             l.config.PoolWorkers,
				triggerIntervalInSecond: l.config.PoolTriggerIntervalInMs,
				triggerBurst:            l.config.PoolTriggerBurst,
				pType:                   l.config.PoolType,
			}
			l.poolFormat.Store(p.format, p)
			if err := p.init(dirtyList); err != nil {
				return fmt.Errorf("init format [%s]  failed, %s", q.String(), err.Error())
			}
			p.start()
		case cp_reflink_type:
			p := &poolWithReflink{
				l:                       l,
				format:                  q.String(),
				formatSizeInByte:        q.Value(),
				baseFormatPath:          baseFormatPath,
				pType:                   l.config.PoolType,
				baseNum:                 100,
				cap:                     dynamConf.GetPoolSizeForInit(l.config.PoolSize),
				poolWorkers:             l.config.PoolWorkers,
				triggerIntervalInSecond: l.config.PoolTriggerIntervalInMs,
				triggerBurst:            l.config.PoolTriggerBurst,
			}
			l.poolFormat.Store(p.format, p)
			if err := p.init(dirtyList); err != nil {
				return fmt.Errorf("init format [%s]  failed, %s", q.String(), err.Error())
			}
			p.start()
		default:
			return fmt.Errorf("invalid pooltype %s", l.config.PoolType)
		}
	}
	return nil
}

func (l *local) listDirtyStorage() map[string]bool {

	all, err := l.readAllFileInfo()
	if err != nil {
		return map[string]bool{}
	}
	ctx := context.WithValue(context.Background(), CubeLog.KeyCaller, constants.StorageID.ID())
	ctx = context.WithValue(ctx, CubeLog.KeyCallee, constants.StorageID.ID())
	dirtyList := make(map[string]bool)
	for id, data := range all {
		logEntry := log.G(ctx).WithFields(CubeLog.Fields{
			string(CubeLog.KeyInstanceId): id,
			"step":                        "storage listDirtyStorage",
			"info":                        string(data),
		})
		if id == stubKeyName {
			continue
		}
		bf := &StorageInfo{}
		err = jsoniter.ConfigFastest.Unmarshal(data, bf)
		if err != nil {
			logEntry.Errorf("storage data leak: failed to unmarshal StorageInfo: %v", err)
			continue
		}

		if bf.InstanceType == cubebox.InstanceType_cubebox.String() && bf.TemplateID != "" {
			if !bf.UpdateAt.IsZero() && time.Since(bf.UpdateAt) > 7*24*time.Hour {
				logEntry.Infof("storage data leak: cubebox template %s is outdated, last update at: %v", bf.TemplateID, bf.UpdateAt)
			}
			continue
		}

		if id != bf.SandboxID {
			logEntry.Warnf("storage data leak: id is not equal to sandbox id:%s,%s", id, bf.SandboxID)
			continue
		}

		cb, err := l.cubeboxAPI.Get(ctx, bf.SandboxID)
		taskExist := err == nil && cb != nil
		if taskExist {
			for _, v := range bf.Volumes {
				if v.Medium == cubebox.StorageMedium_StorageMediumDefault {
					if fileExist, _ := utils.DenExist(v.FilePath); fileExist {
						dirtyList[v.FilePath] = true

						l.incrSize(v.SizeLimit)
					} else {

						logEntry.Fatalf("listDirtyStorage,task %s alive,"+
							" but storage file not exist:%s", bf.SandboxID, v.FilePath)
					}
				}
			}
		} else {
			for range bf.Volumes {
				logEntry.Errorf("storage data leak: local storage may leaked")
			}
			logEntry.Errorf("storage data leak: backend file info for %s may leaked", bf.SandboxID)
		}
	}
	return dirtyList
}

func (l *local) initDb() error {
	basePath := filepath.Join(l.config.RootPath, dbDir)
	if err := os.MkdirAll(path.Clean(basePath), os.ModeDir|0755); err != nil {
		return fmt.Errorf("init dir failed %s", err.Error())
	}
	var err error
	if l.db, err = utils.NewCubeStoreExt(basePath, "meta.db", 10, nil); err != nil {
		return err
	}

	err = l.db.Set(bucketName, stubKeyName, []byte{})
	if err != nil {
		return err
	}

	for _, bucket := range dbBucketList {
		bucket.CubeStore = l.db
		multimeta.RegisterBucket(bucket)
	}

	// Open a dedicated bbolt file for plugin-volume ref-counts.
	// This is separate from the sharded CubeStore so we can use bbolt
	// transactions directly.
	rcDBPath := filepath.Join(basePath, "volume_refcount.db")
	l.rcDB, err = bolt.Open(rcDBPath, 0644, utils.MakeBoltDBOption())
	if err != nil {
		return fmt.Errorf("open volume refcount db %s: %w", rcDBPath, err)
	}
	l.rcStore, err = refcount.New(l.rcDB)
	if err != nil {
		return fmt.Errorf("init volume refcount store: %w", err)
	}
	if l.rcStore.BootID() == "" {
		CubeLog.Warnf("volume refcount: cannot read host boot id; volumes lost in a host reboot will not be remounted")
	}
	return nil
}

func (l *local) ID() string {
	return constants.StorageID.ID()
}

func (l *local) Init(ctx context.Context, opts *workflow.InitInfo) error {
	log.G(ctx).Errorf("Init doing")

	defer log.G(ctx).Errorf("Init end")

	all, err := l.readAllFileInfo()

	if err == nil {
		for k, v := range all {
			if k == stubKeyName {
				continue
			}
			bf := &StorageInfo{}
			err = jsoniter.ConfigFastest.Unmarshal(v, bf)
			if err != nil {
				log.G(ctx).Errorf("Init:load Metadata,unmarshal fail:%v", err)
				continue
			}
			if bf.InstanceType == cubebox.InstanceType_cubebox.String() &&
				bf.TemplateID != "" {
				continue
			}
			err = l.destroy(ctx, bf, nil)
			if err != nil {
				log.G(ctx).Errorf("Init:destroy fail:%v", err)
			}
		}
	}

	l.poolFormat.Range(func(key, value interface{}) bool {
		v := value.(Pool)
		v.Close()
		return true
	})

	_ = l.db.Close()
	if l.useCowStorage() {
		if err := l.resetCowNodeStorage(); err != nil {
			return err
		}
	}

	time.Sleep(time.Second)
	if err := os.RemoveAll(path.Clean(l.config.RootPath)); err != nil {
		return fmt.Errorf("%v  RemoveAll failed:%v", l.config.RootPath, err.Error())
	}
	if err := os.MkdirAll(filepath.Join(l.config.RootPath, failoverDir), os.ModeDir|0755); err != nil {
		return fmt.Errorf("init dir failed %s", err.Error())
	}

	if err := os.MkdirAll(path.Clean(l.config.RootPath), os.ModeDir|0755); err != nil {
		return fmt.Errorf("%v MkdirAll RootPath failed: %s", l.config.RootPath, err.Error())
	}
	if err := os.RemoveAll(path.Clean(l.config.DataPath)); err != nil {
		return fmt.Errorf("%v  RemoveAll failed:%v", l.config.DataPath, err.Error())
	}
	if err := os.MkdirAll(path.Clean(l.config.DataPath), os.ModeDir|0755); err != nil {
		return fmt.Errorf("init DataPath dir failed, %s", err.Error())
	}
	if err := l.cleanupCowStateOnDisk(); err != nil {
		return err
	}

	if err := l.initDb(); err != nil {
		return err
	}
	if l.useCowStorage() {
		if err := l.reinitCowEngine(); err != nil {
			return err
		}
		if err := l.ensureCowManager(); err != nil {
			return err
		}
		if l.config.Cow.Cubestor.Enable {
			cubestor, err := newCubestorStore(l.config)
			switch {
			case err == nil:
				// InitHost resets the node to zero live sandboxes; do not consult
				// cubeboxAPI so pre-reset rows can never create ghost memory refs.
				// Any surviving tmpfs attachments still load and drain via TTL.
				if err := l.initCubestorMemoryFor(cubestor, false); err != nil {
					_ = cubestor.Close(context.Background())
					l.cubestorManager = nil
					return err
				}
				l.cubestorManager = cubestor
			case errors.Is(err, ErrCubestorNotReady):
				// Same rollout window as startup: the backend is enabled but
				// cubestor/mount.sh has not produced cubestor.conf yet.
				CubeLog.Warnf("cubestor storage enabled but not ready yet: %v", err)
				l.cubestorManager = nil
			default:
				return fmt.Errorf("reinitialize cubestor storage: %w", err)
			}
		}
	} else {
		if err := l.initEmptyDir(); err != nil {
			return err
		}
	}
	if err := l.initHostInfo(); err != nil {
		return err
	}

	return nil
}

func (l *local) CreateCubeboxBaseStorage(ctx context.Context, opts *workflow.CreateContext) (retErr error) {
	if l.useCowStorage() {
		return ret.Err(errorcode.ErrorCode_PreConditionFailed, "cubecow snapshot create is not supported in this phase")
	}
	templateID, ok := opts.GetSnapshotTemplateID()
	if !ok || templateID == "" {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, "templateID is empty")
	}
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}

	result := &StorageInfo{Namespace: ns, SandboxID: opts.GetSandboxID(), Volumes: make(map[string]*BackendFileInfo),
		TemplateID: templateID, InstanceType: opts.GetInstanceType(), Backend: optionalCreateContextBackend(opts)}
	defer func() {
		start := time.Now()
		var errs error
		if err := l.writeBackendFileInfo(ctx, opts.GetSandboxID(), result); err != nil {
			errs = errors.Join(errs, err)
		}

		templateResult := &StorageInfo{Namespace: ns, SandboxID: templateID,
			TemplateID: templateID, InstanceType: opts.GetInstanceType(), CreateAt: time.Now(), UpdateAt: time.Now()}
		if err := l.writeBackendFileInfo(ctx, templateID, templateResult); err != nil {
			errs = errors.Join(errs, err)
		}
		workflow.RecordCreateMetric(ctx, errs, storageMetricDB, time.Since(start))
		if retErr != nil || errs != nil {

			if errs != nil {
				retErr = ret.Err(errorcode.ErrorCode_CreateStorageFailed, errs.Error())
				log.G(ctx).Fatalf("saveBackendFileInfo fail:%v", errs)
			}
			l.Destroy(ctx, &workflow.DestroyContext{
				BaseWorkflowInfo: workflow.BaseWorkflowInfo{
					SandboxID:  opts.GetSandboxID(),
					IsRollBack: true,
				},
				DestroyInfo: &cubebox.DestroyCubeSandboxRequest{
					SandboxID: opts.GetSandboxID(),
				},
			})
			return
		}
		opts.StorageInfo = result
	}()

	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(ctx).Fatalf("Create panic info:%s, stack:%s", panicError, string(debug.Stack()))
		retErr = ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "%s", panicError)
	})
	for _, v := range opts.ReqInfo.Volumes {
		if v.GetVolumeSource() == nil || v.GetVolumeSource().GetEmptyDir() == nil {
			continue
		}
		if v.GetVolumeSource().GetEmptyDir().GetMedium() == cubebox.StorageMedium_StorageMediumDefault {
			sizeLimit := v.GetVolumeSource().GetEmptyDir().SizeLimit
			sizeq, err := resource.ParseQuantity(sizeLimit)
			if err != nil {
				log.G(ctx).Errorf("invalid EmptyDir SizeLimit")
				return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat,
					"invalid EmptyDir SizeLimit:%v", sizeLimit)
			}
			info := &BackendFileInfo{
				Name:       v.Name,
				SizeLimit:  sizeq.Value() + diskSizeOverheadInBytes,
				Type:       "ext4",
				SourcePath: "disk",
				SizeLimitQ: sizeq.String(),
				FSQuota:    sizeq.Value() + diskSizeExtendInBytes,
				Medium:     cubebox.StorageMedium_StorageMediumDefault,
			}
			result.Volumes[v.Name] = info
			info.FilePath, err = l.newCubeboxFormatPool(ctx, templateID, sizeLimit)
			if err != nil {
				return ret.Err(errorcode.ErrorCode_CreateStorageFailed, err.Error())
			}
			return nil
		}
	}

	return ret.Err(errorcode.ErrorCode_CreateStorageFailed, "not found default medium")
}

func (l *local) Create(ctx context.Context, opts *workflow.CreateContext) (retErr error) {
	select {

	case <-ctx.Done():
		return
	default:
	}
	if opts == nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, "workflow.CreateContext nil")
	}
	if workflow.ReuseFor(opts).Storage {
		info, err := l.readBackendFileInfo(ctx, opts.SandboxID)
		if err != nil {
			return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "restart storage %s: %v", opts.SandboxID, err)
		}
		// readBackendFileInfo drops recorded dynamic device paths (cubestor).
		// This restart is the request that opens those disks, so resolve them
		// before cube.disk is emitted. An empty path becomes a virtio-block of ""
		// and the VM fails to boot.
		if err := l.resolveDynamicVolumePaths(ctx, info); err != nil {
			return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "restart storage %s: %v", opts.SandboxID, err)
		}
		opts.StorageInfo = info
		return nil
	}
	realReq := opts.ReqInfo

	if opts.IsCreateSnapshot() && !opts.IsCubeboxV2() {
		if l.useCowStorage() {
			return ret.Err(errorcode.ErrorCode_PreConditionFailed, "cubecow snapshot create is not supported in this phase")
		}

		info, err := l.readBackendFileInfo(ctx, opts.GetSandboxID())
		if err == nil && info.SandboxID == opts.GetSandboxID() {
			return ret.Err(errorcode.ErrorCode_PreConditionFailed, "already exists")
		}
		return l.CreateCubeboxBaseStorage(ctx, opts)
	}

	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}

	result := &StorageInfo{Namespace: ns, SandboxID: opts.SandboxID, Volumes: make(map[string]*BackendFileInfo),
		Backend: optionalCreateContextBackend(opts)}
	var releaseMemory func()
	defer func() {
		if retErr == nil {
			return
		}
		if releaseMemory != nil {
			releaseMemory()
		}
		// The VM will not start: nobody comes for the memory the prefetcher holds.
		stopPrefetchOf(opts.SandboxID)
		if cleanupErr := l.cleanupCreateResult(ctx, result, opts); cleanupErr != nil {
			retErr = ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "%v (cleanup failed: %v)", retErr, cleanupErr)
		}
	}()
	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(ctx).Fatalf("Create panic info:%s, stack:%s", panicError, string(debug.Stack()))
		retErr = ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "%s", panicError)
	})
	var restoreMemoryVolURL, importedMemoryVol string
	eg, groupCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					CubeLog.Errorf("[plugin_volume] prepareRequestVolumes PANIC: %v", r)
					err = fmt.Errorf("prepareRequestVolumes panic: %v", r)
				}
			}()
			err = l.prepareRequestVolumes(groupCtx, opts, realReq, result)
		}()
		if err != nil {
			CubeLog.Errorf("[plugin_volume] prepareRequestVolumes error: %v", err)
		}
		return err
	})
	eg.Go(func() error {
		url, release, imported, err := l.prefetchRestoreMemoryVolURL(groupCtx, opts)
		if err != nil {
			return err
		}
		restoreMemoryVolURL = url
		releaseMemory = release
		importedMemoryVol = imported
		return nil
	})
	err = eg.Wait()
	if err != nil {
		return ret.WrapWithDefaultError(err, errorcode.ErrorCode_CreateStorageFailed)
	}
	result.RestoreMemoryVolURL = restoreMemoryVolURL
	result.ImportedMemoryVol = importedMemoryVol
	if f := prefetcherFor(opts.SandboxID); f != nil {
		// The snapshot is restored by mapping its base image and having the
		// modified pages written over it before the VM starts: the hypervisor
		// hands the memory to the prefetcher on this socket.
		result.RestoreMemoryPrefetchSock = f.Sock
	}

	start := time.Now()
	err = l.writeBackendFileInfo(ctx, opts.SandboxID, result)
	workflow.RecordCreateMetric(ctx, err, storageMetricDB, time.Since(start))
	if err != nil {
		return ret.Err(errorcode.ErrorCode_CreateStorageFailed, err.Error())
	}

	templateID, ok := opts.GetSnapshotTemplateID()
	if ok && !opts.IsCubeboxV2() {
		if err = l.updateCubeBoxBaseInfo(ctx, templateID); err != nil {
			return ret.Err(errorcode.ErrorCode_CreateStorageFailed, err.Error())
		}
	}
	opts.StorageInfo = result

	return nil
}

func (l *local) prepareRequestVolumes(ctx context.Context, opts *workflow.CreateContext, realReq *cubebox.RunCubeSandboxRequest, result *StorageInfo) error {
	for _, v := range realReq.Volumes {
		if v.VolumeSource == nil {
			continue
		}
		if err := l.prepareDefaultMedium(ctx, opts, v, result); err != nil {
			return err
		}

		if err := l.prepareImageVolume(ctx, opts, v, result); err != nil {
			return err
		}

		if err := l.prepareHostDirVolume(ctx, opts, v, result); err != nil {
			return err
		}

		// plugin_volume: routed entirely through the VolumePlugin framework.
		if err := l.attachPluginVolume(ctx, opts, v, result); err != nil {
			return err
		}
	}
	return nil
}

func (l *local) cleanupCreateResult(ctx context.Context, result *StorageInfo, create *workflow.CreateContext) error {
	if result == nil {
		return nil
	}
	cleanupOpts := &workflow.DestroyContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{
			SandboxID:  result.SandboxID,
			IsRollBack: true,
		},
	}
	if create != nil && !create.PluginVolumeAttachUncertain {
		cleanupOpts.CreateVolumeRollback = create
	}
	var errs error
	if err := l.destroy(ctx, result, cleanupOpts); err != nil {
		errs = errors.Join(errs, err)
	}
	l.cleanupHostDirVolumes(ctx, result)
	if _, err := l.readBackendFileInfoRaw(ctx, result.SandboxID); err == nil {
		if err := l.deleteBackendFileInfo(ctx, result.SandboxID); err != nil {
			errs = errors.Join(errs, fmt.Errorf("delete storage metadata after create rollback: %w", err))
		}
	} else if !errors.Is(err, utils.ErrorKeyNotFound) && !errors.Is(err, utils.ErrorBucketNotFound) {
		errs = errors.Join(errs, fmt.Errorf("check storage metadata after create rollback: %w", err))
	}
	return errs
}

// prefetchRestoreMemoryVolURL resolves the memory image the shim restores from.
// With it come what Create undoes when the VM does not start after all (nil
// when there is nothing), and the memory volume the sandbox was given of its
// own, if any: a sandbox resumed from an encoded pause package runs on a
// decoded copy, which Destroy deletes.
func (l *local) prefetchRestoreMemoryVolURL(ctx context.Context, opts *workflow.CreateContext) (string, func(), string, error) {
	var release func()
	if opts == nil || opts.ReqInfo == nil || opts.IsCreateSnapshot() {
		return "", nil, "", nil
	}
	// A cold boot starts a fresh VM without guest memory: there is no memory
	// artifact to resolve, and looking one up would either fail on a node that
	// never had the package or attach the pre-restart image to a new VM.
	if opts.IsColdBoot() {
		return "", nil, "", nil
	}
	// Emptydir / file pools do not use the cubecow snapshot catalog.
	if !l.useCowStorage() {
		return "", nil, "", nil
	}
	snapshotID, ok := opts.GetSnapshotTemplateID()
	if !ok {
		return "", nil, "", nil
	}
	annotations := opts.ReqInfo.GetAnnotations()
	// Do not trust AnnotationVMSnapshotMemoryVolURL: it may be a stale
	// file:///dev/nvmeXn1 from a previous activate on this or another node.
	// Always resolve the catalog vol name and Activate for the live path.
	backend := createContextStorageBackend(opts)
	volumeName, volumeKind, entry, err := l.resolveSnapshotMemoryVolFromCatalog(ctx, backend, annotations)
	if err != nil {
		return "", nil, "", err
	}
	if volumeName == "" {
		// Only a runtime snapshot or a pause package must carry memory: both
		// restore guest memory. An app-snapshot template may legitimately be
		// rootfs-only (the template itself has no memory to prefetch), so it
		// keeps the historical empty result instead of failing.
		runtimeSnapshotID := strings.TrimSpace(annotations[constants.MasterAnnotationRuntimeSnapshotID])
		if opts.IsPauseResume() || runtimeSnapshotID != "" {
			reference := runtimeSnapshotID
			if reference == "" {
				reference = opts.GetSandboxID()
			}
			return "", nil, "", fmt.Errorf("%s: snapshot %s has no memory volume for memory restore",
				snapshotmode.ErrSnapshotMemoryMissing, reference)
		}
		return "", nil, "", nil
	}
	if MemoryImageEncoded(entry) {
		url, imported, err := l.materializeEncodedMemory(ctx, backend, opts, volumeName, volumeKind, entry)
		return url, nil, imported, err
	}
	normalizedKind, err := normalizeCowKind(volumeKind)
	if err != nil {
		return "", nil, "", fmt.Errorf("invalid snapshot memory volume kind %q: %w", volumeKind, err)
	}
	store, err := l.storeForBackend(backend)
	if err != nil {
		return "", nil, "", err
	}
	var devPath string
	// A runtime snapshot may still be publishing. Hybrid seals its completed
	// memory before sharing it, allowing background upload during restore reads.
	// Other read-only restores (such as published templates) use the read-only
	// resolver so a newly materialized local cache gets READONLY | RECLAIMABLE.
	if hybrid, ok := store.(*HybridStore); ok && hybrid.memory != nil {
		var refID string
		devPath, _, refID, err = hybrid.acquireMemory(ctx, volumeName, opts.GetSandboxID(), snapshotID)
		if err == nil && refID != "" {
			release = func() { hybrid.releaseMemory(volumeName, refID) }
		}
	} else if resolver, ok := store.(snapshotMemoryResolver); ok &&
		strings.TrimSpace(annotations[constants.MasterAnnotationRuntimeSnapshotID]) != "" {
		devPath, err = resolver.ResolveSnapshotMemory(ctx, volumeName, normalizedKind)
	} else if roResolver, ok := store.(readOnlyVolumeResolver); ok {
		devPath, err = roResolver.ResolveReadOnlyDevPath(ctx, volumeName, normalizedKind)
	} else {
		devPath, err = store.ResolveDevPath(ctx, volumeName, normalizedKind)
	}
	if err != nil {
		return "", nil, "", fmt.Errorf("resolve snapshot memory volume %s: %w", volumeName, err)
	}
	return cowFileURLFromPath(devPath), release, "", nil
}

// snapshotMemoryResolver prepares an immutable runtime snapshot before its
// memory is mapped by a restore. Capture paths must continue using ResolveDevPath.
type snapshotMemoryResolver interface {
	ResolveSnapshotMemory(context.Context, string, string) (string, error)
}

// readOnlyVolumeResolver attaches a committed read-only volume, materializing
// a missing local overlay with read-only and reclaimable policy flags when
// supported by the backend. Capture/writable paths must use ResolveDevPath.
type readOnlyVolumeResolver interface {
	ResolveReadOnlyDevPath(context.Context, string, string) (string, error)
}

// materializeEncodedMemory decodes an encoded memory image into a volume the
// sandbox owns and returns that volume for the hypervisor to map. The
// package keeps its encoded image; the sandbox's copy is raw and is what the
// next pause or commit overlays on. It is the sandbox's imported memory disk
// (StorageInfo.ImportedMemoryVol), which Destroy deletes.
func (l *local) materializeEncodedMemory(
	ctx context.Context,
	backend string,
	opts *workflow.CreateContext,
	volumeName, volumeKind string,
	entry *SnapshotCatalogEntry,
) (string, string, error) {
	// The id of the create context is also what the prefetcher of the sandbox
	// is found by again (prefetcherFor), so nothing else may stand in for it.
	owner := strings.TrimSpace(opts.GetSandboxID())
	if owner == "" {
		return "", "", fmt.Errorf("decoding memory volume %s needs the id of the sandbox that will own the copy", volumeName)
	}
	store, err := l.storeForBackend(backend)
	if err != nil {
		return "", "", err
	}
	encodedPath, err := store.ResolveDevPath(ctx, volumeName, volumeKind)
	if err != nil {
		return "", "", fmt.Errorf("resolve snapshot memory volume %s: %w", volumeName, err)
	}
	if strings.TrimSpace(entry.MemoryEncoding) == MemoryEncodingCubeIAADirty {
		// For a dirty-page snapshot, MemoryVol holds the raw base image
		// (MAP_PRIVATE mapped by the hypervisor), and MemoryStream holds the
		// compressed modified pages written over it before the VM starts.
		if !PrefetchMemoryImage(entry.MemoryEncoding) {
			return "", "", fmt.Errorf("snapshot memory volume %s is %s-encoded and this node has no cubeiaa codec",
				volumeName, entry.MemoryEncoding)
		}
		return l.materializeDirtyMemory(ctx, owner, encodedPath, entry.ResolveMemoryStreamPath())
	}
	if !MemoryImageLooksEncoded(encodedPath, entry.MemoryEncoding) {
		// Encoding replaces an image only once the encoded form is
		// complete, so an image without the signature is guest RAM as it
		// was written.
		log.G(ctx).Warnf("snapshot memory volume %s is recorded as %s-encoded but is raw; mapping it as it is",
			volumeName, entry.MemoryEncoding)
		return cowFileURLFromPath(encodedPath), "", nil
	}
	cloned, err := cloneSandboxMemory(ctx, store, owner, volumeName)
	if err != nil {
		return "", "", fmt.Errorf("clone encoded memory %s for sandbox %s: %w", volumeName, owner, err)
	}
	if cloned == nil || strings.TrimSpace(cloned.FilePath) == "" {
		return "", "", fmt.Errorf("clone encoded memory %s for sandbox %s: empty device path", volumeName, owner)
	}
	started := time.Now()
	if err := DecodeMemoryImage(ctx, entry.MemoryEncoding, encodedPath, cloned.FilePath); err != nil {
		_ = store.DeactivateByKind(ctx, cloned.VolumeName, cowKindVolume)
		if deleteErr := store.DeleteByKind(ctx, cloned.VolumeName, cowKindVolume); deleteErr != nil {
			log.G(ctx).Warnf("decode memory volume %s for sandbox %s failed (%v) and its clone %s was not removed: %v",
				volumeName, owner, err, cloned.VolumeName, deleteErr)
		}
		return "", "", fmt.Errorf("decode memory volume %s for sandbox %s: %w", volumeName, owner, err)
	}
	log.G(ctx).Infof("decoded %s memory volume %s into %s for sandbox %s in %s",
		entry.MemoryEncoding, volumeName, cloned.FilePath, owner, time.Since(started))
	return cowFileURLFromPath(cloned.FilePath), cloned.VolumeName, nil
}

// sandboxMemoryCloner is what a Store needs to copy a memory object into the
// memory volume a sandbox owns (sb-<id>-memory). The reflink Stores (XFS and
// jfs, both *XfsCow) have it; the block device backend (cubestor) does not,
// and its packages are never encoded.
type sandboxMemoryCloner interface {
	createOrResolveVolumeFromSnapshot(ctx context.Context, sourceSnapshot, volumeName string) (string, error)
	ResolveDevPath(ctx context.Context, name, kind string) (string, error)
}

// cloneSandboxMemory copies the memory object sourceName into the memory
// volume of sandboxID and returns that volume. A copy an earlier attempt of
// the same restore left behind is reused.
func cloneSandboxMemory(ctx context.Context, store cow.Store, sandboxID, sourceName string) (*cowVolume, error) {
	cloner, ok := store.(sandboxMemoryCloner)
	if !ok {
		return nil, fmt.Errorf("store %s cannot copy a memory image into a sandbox volume", store.Name())
	}
	volumeName := SandboxMemoryName(sandboxID)
	devPath, err := cloner.createOrResolveVolumeFromSnapshot(ctx, sourceName, volumeName)
	if err != nil {
		return nil, err
	}
	if resolved, err := cloner.ResolveDevPath(ctx, volumeName, cowKindVolume); err == nil && resolved != "" {
		devPath = resolved
	}
	return newCowVolume(volumeName, cowKindVolume, 0, devPath), nil
}

// releaseImportedMemoryVol deletes the memory disk this sandbox cloned or
// imported. Driven by what Create recorded rather than by the naming
// convention, so a restore that still reads a package snapshot (empty field)
// is untouched.
func (l *local) releaseImportedMemoryVol(ctx context.Context, backend string, info *StorageInfo) {
	name := strings.TrimSpace(info.ImportedMemoryVol)
	if name == "" {
		return
	}
	store, err := l.storeForBackend(backend)
	if err != nil || store == nil {
		return
	}
	if err := store.DeactivateByKind(ctx, name, cowKindVolume); err != nil {
		log.G(ctx).Warnf("destroy sandbox %s: deactivate sandbox memory %s: %v", info.SandboxID, name, err)
	}
	if err := store.DeleteByKind(ctx, name, cowKindVolume); err != nil {
		warnVolumeDeleteDeferred(ctx, name, cowKindVolume, err)
	}
}

// resolveSnapshotMemoryVolFromCatalog returns the (memory_vol, memory_kind)
// pair and the catalog entry for the snapshot or template referenced by
// annotations, looking it up in cubelet's local catalog.
//
// Semantics:
//   - No logical id annotation -> ("", "", nil, nil): non-snapshot create
//     path, caller skips memory prefetch entirely.
//   - Logical id present, catalog miss -> error: deliberately fails the
//     surrounding create flow rather than silently degrading to a cold start
//     for what was meant to be a memory-snapshot restore.
//   - Logical id present, catalog hit with empty memory_vol ->
//     ("", "", entry, nil): the snapshot/template legitimately has no memory
//     image (e.g. rootfs-only template), so memory prefetch is correctly a
//     no-op.
//   - Logical id present, catalog hit with memory_vol -> normal restore.
func (l *local) resolveSnapshotMemoryVolFromCatalog(ctx context.Context, backend string, annotations map[string]string) (string, string, *SnapshotCatalogEntry, error) {
	storageID := strings.TrimSpace(annotations[constants.MasterAnnotationRuntimeSnapshotID])
	if storageID == "" &&
		annotations[constants.MasterAnnotationJFSTemplateVariantPolicy] == constants.MasterJFSTemplateVariantPolicyV1 {
		storageID = strings.TrimSpace(annotations[constants.MasterAnnotationJFSTemplateVariantID])
	}
	if storageID == "" {
		storageID = strings.TrimSpace(annotations[constants.MasterAnnotationAppSnapshotTemplateID])
	}
	if storageID == "" {
		return "", "", nil, nil
	}
	if strings.TrimSpace(backend) == "" {
		backend = annotations[constants.MasterAnnotationStorageBackend]
	}
	entry, err := GetLocalSnapshotFor(ctx, backend, storageID)
	if err != nil {
		return "", "", nil, fmt.Errorf("resolve snapshot %s from local catalog: %w", storageID, err)
	}
	if entry == nil {
		return "", "", nil, fmt.Errorf("snapshot %s missing from local catalog", storageID)
	}
	volumeName := strings.TrimSpace(entry.MemoryVol)
	if volumeName == "" {
		return "", "", entry, nil
	}
	volumeKind := strings.TrimSpace(entry.MemoryKind)
	if volumeKind == "" {
		volumeKind = CowKindVolume
	}
	return volumeName, volumeKind, entry, nil
}

func cowFileURLFromPath(value string) string {
	if strings.Contains(value, "://") {
		return value
	}
	return "file://" + filepath.Clean(value)
}

func (l *local) prepareDefaultMedium(ctx context.Context, opts *workflow.CreateContext,
	v *cubebox.Volume, result *StorageInfo) error {
	if v.GetVolumeSource() == nil || v.GetVolumeSource().GetEmptyDir() == nil ||
		v.GetVolumeSource().GetEmptyDir().GetMedium() != cubebox.StorageMedium_StorageMediumDefault {
		return nil
	}
	// Plugin volumes are handled by attachPluginVolume (via the
	// plugin-volume-sources annotation). Keep this skip for mixed-version
	// clusters: a CubeMaster that still injects Default EmptyDir placeholders
	// for plugin volumes must not cause a second rootfs derive
	// (sb-<id>-rootfs-gen0) that collides with cube_rootfs_rw.
	if isPluginVolume(opts.ReqInfo.GetAnnotations(), v.GetName()) {
		return nil
	}
	sizeLimit := v.GetVolumeSource().GetEmptyDir().SizeLimit

	templateID, hasSnapshotTemplate := opts.GetSnapshotTemplateID()
	if hasSnapshotTemplate && opts.IsCreateSnapshot() && l.useCowStorage() {
		if err := l.dealCowTemplateBuildRootfs(ctx, opts, templateID, v.Name, sizeLimit, result); err != nil {
			return ret.WrapWithDefaultError(err, errorcode.ErrorCode_CreateStorageFailed)
		}
	} else if hasSnapshotTemplate && !opts.IsCubeboxV2() {
		if err := l.dealCubeboxSnapV1Medium(ctx, opts, opts.SandboxID, templateID, v.Name, sizeLimit, result); err != nil {
			return ret.WrapWithDefaultError(err, errorcode.ErrorCode_CreateStorageFailed)
		}
	} else if hasSnapshotTemplate && opts.IsCubeboxV2() && l.useCowStorage() {
		if err := l.dealCowV2SandboxDefaultMedium(ctx, opts, opts.SandboxID, templateID, v.Name, sizeLimit, result); err != nil {
			return ret.WrapWithDefaultError(err, errorcode.ErrorCode_CreateStorageFailed)
		}
	} else if err := l.dealDefaultMedium(ctx, opts, opts.SandboxID, v.Name, sizeLimit, result); err != nil {
		return ret.WrapWithDefaultError(err, errorcode.ErrorCode_CreateStorageFailed)
	}
	return nil
}

type normalizedRootfsSizes struct {
	backendAllocSize       resource.Quantity
	snapshotComparableSize resource.Quantity
	fsQuotaSize            resource.Quantity
}

func normalizeRootfsSizes(requested resource.Quantity) normalizedRootfsSizes {
	backendAllocSize := requested.DeepCopy()
	if backendAllocSize.Value() < unifiedStorageSize.Value() {
		backendAllocSize = unifiedStorageSize.DeepCopy()
	}

	snapshotComparableSize := backendAllocSize.DeepCopy()
	snapshotComparableSize.Add(*resource.NewQuantity(diskSizeOverheadInBytes, resource.BinarySI))

	fsQuotaSize := requested.DeepCopy()
	fsQuotaSize.Add(*resource.NewQuantity(diskSizeExtendInBytes, resource.BinarySI))

	return normalizedRootfsSizes{
		backendAllocSize:       backendAllocSize,
		snapshotComparableSize: snapshotComparableSize,
		fsQuotaSize:            fsQuotaSize,
	}
}

func newDefaultMediumBackendInfo(name, filePath string, requested resource.Quantity, sizes normalizedRootfsSizes, volume *cowVolume) *BackendFileInfo {
	info := &BackendFileInfo{
		Name:     name,
		FilePath: filePath,
		// SizeLimit is the normalized comparable disk size persisted into
		// StorageInfo, emitted as cube.disk.size, and later checked against
		// snapshot metadata during restore. It is not the raw user request.
		SizeLimit:  sizes.snapshotComparableSize.Value(),
		Type:       "ext4",
		SourcePath: "disk",
		SizeLimitQ: requested.String(),
		FSQuota:    sizes.fsQuotaSize.Value(),
		Medium:     cubebox.StorageMedium_StorageMediumDefault,
	}
	if volume != nil {
		info.VolumeName = volume.VolumeName
		info.Kind = volume.Kind
		info.Gen = volume.Gen
		info.NeedResize = volume.Resized
	}
	return info
}

func (l *local) dealCowTemplateBuildRootfs(ctx context.Context, opts *workflow.CreateContext, templateID, name, sizeStr string, result *StorageInfo) error {
	size, err := resource.ParseQuantity(sizeStr)
	log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s", sizeStr, name)
	if err != nil {
		log.G(ctx).Errorf("invalid EmptyDir SizeLimit: %s", sizeStr)
		return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "invalid EmptyDir SizeLimit:%v", size)
	}
	store, err := l.storeForBackend(createContextStorageBackend(opts))
	if err != nil {
		return err
	}
	sizes := normalizeRootfsSizes(size)
	volume, err := store.CreateTemplateBuildRootfs(ctx, templateID, uint64(sizes.backendAllocSize.Value()))
	if err != nil {
		log.G(ctx).Errorf("allocate cubecow template build rootfs fail:%v", err)
		return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "allocate cubecow template build rootfs fail:%v", err)
	}
	result.Volumes[name] = newDefaultMediumBackendInfo(name, volume.FilePath, size, sizes, volume)
	return nil
}

func (l *local) dealCowV2SandboxDefaultMedium(ctx context.Context, opts *workflow.CreateContext, sandboxID, templateID, name, sizeStr string, result *StorageInfo) error {
	size, err := resource.ParseQuantity(sizeStr)
	log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s", sizeStr, name)
	if err != nil {
		log.G(ctx).Errorf("invalid EmptyDir SizeLimit: %s", sizeStr)
		return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "invalid EmptyDir SizeLimit:%v", size)
	}
	sizes := normalizeRootfsSizes(size)
	volume, err := l.allocateSnapshotRootfs(ctx, opts, sandboxID, templateID, uint64(sizes.backendAllocSize.Value()), result)
	if err != nil {
		log.G(ctx).Errorf("derive v2 default-medium from template fail: %v", err)
		if _, ok := ret.FromError(err); ok {
			return err
		}
		return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "derive v2 default-medium from template fail: %v", err)
	}
	result.Volumes[name] = newDefaultMediumBackendInfo(name, volume.FilePath, size, sizes, volume)
	return nil
}

func createContextStorageBackend(opts *workflow.CreateContext) string {
	if backend := optionalCreateContextBackend(opts); backend != "" {
		return backend
	}
	return cow.BackendXFS
}

// storeForBackend returns this node's Store for the request / persisted
// backend. Empty / unknown aliases normalize to XFS.
func (l *local) storeForBackend(backend string) (cow.Store, error) {
	if l == nil {
		return nil, fmt.Errorf("storage is not initialized")
	}
	normalized, err := cow.NormalizeBackend(backend)
	if err != nil {
		return nil, err
	}
	switch normalized {
	case cow.BackendJFS:
		_, manager := l.loadJFSCowState()
		if manager != nil {
			return manager, nil
		}
		if !l.config.jfsConfigured() {
			return nil, ErrJFSNotConfigured
		}
		return nil, ErrJFSNotReady
	case cow.BackendCubestor:
		if l.cubestorManager != nil {
			return l.cubestorManager, nil
		}
		if l.config == nil || !l.config.Cow.Cubestor.Enable {
			return nil, ErrCubestorNotConfigured
		}
		return nil, ErrCubestorNotReady
	default:
		if l.cowManager != nil {
			return l.cowManager, nil
		}
	}
	if err := l.ensureCowManager(); err != nil {
		return nil, err
	}
	switch normalized {
	case cow.BackendCubestor:
		if l.cubestorManager == nil {
			if l.config == nil || !l.config.Cow.Cubestor.Enable {
				return nil, ErrCubestorNotConfigured
			}
			return nil, ErrCubestorNotReady
		}
		return l.cubestorManager, nil
	default:
		if l.cowManager == nil {
			return nil, fmt.Errorf("xfs cow store is not initialized")
		}
		return l.cowManager, nil
	}
}

func storageBackendFromInfo(info *StorageInfo) string {
	if info == nil || strings.TrimSpace(info.Backend) == "" {
		return cow.BackendXFS
	}
	backend, err := cow.NormalizeBackend(info.Backend)
	if err != nil {
		CubeLog.Warnf("storage %s: unrecognized backend %q (%v); treating as xfs",
			info.SandboxID, info.Backend, err)
		return cow.BackendXFS
	}
	return backend
}

func destroyStorageBackend(info *StorageInfo, opts *workflow.DestroyContext) string {
	if info != nil && strings.TrimSpace(info.Backend) != "" {
		return storageBackendFromInfo(info)
	}
	if opts != nil && opts.DestroyInfo != nil {
		raw := strings.TrimSpace(opts.DestroyInfo.GetAnnotations()[constants.MasterAnnotationStorageBackend])
		if raw != "" {
			if backend, err := cow.NormalizeBackend(raw); err == nil {
				return backend
			}
		}
	}
	return cow.BackendXFS
}

// rootfsGenerationFromAnnotations maps Master's rootfs generation onto the
// on-disk name; missing values keep gen 0.
func rootfsGenerationFromAnnotations(ann map[string]string) uint32 {
	return parseUint32Annotation(ann[constants.MasterAnnotationRootfsGeneration])
}

func parseUint32Annotation(raw string) uint32 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

func optionalCreateContextBackend(opts *workflow.CreateContext) string {
	if opts == nil || opts.ReqInfo == nil {
		return ""
	}
	if raw := strings.TrimSpace(opts.ReqInfo.GetBackend()); raw != "" {
		if backend, err := cow.NormalizeBackend(raw); err == nil {
			return backend
		} else {
			CubeLog.Warnf("create request: unrecognized backend %q (%v); using the default", raw, err)
		}
	}
	raw := strings.TrimSpace(opts.ReqInfo.GetAnnotations()[constants.MasterAnnotationStorageBackend])
	if raw == "" {
		return ""
	}
	backend, err := cow.NormalizeBackend(raw)
	if err != nil {
		CubeLog.Warnf("create request: unrecognized backend annotation %q (%v); using the default", raw, err)
		return ""
	}
	return backend
}

func (l *local) allocateSnapshotRootfs(ctx context.Context, opts *workflow.CreateContext, sandboxID, templateID string, desiredSizeBytes uint64, result *StorageInfo) (*cowVolume, error) {
	backend := createContextStorageBackend(opts)
	store, err := l.storeForBackend(backend)
	if err != nil {
		return nil, err
	}
	// Fail fast before cloning/resizing the rootfs volume if this sandbox pins
	// an older shim or guest agent that lacks online rootfs resize support.
	if l.rootfsResizePreflight != nil && desiredSizeBytes > 0 {
		if err := l.rootfsResizePreflight(ctx, opts, func() bool {
			sourceSize, sizeErr := store.GetSizeBytes(ctx, cowTemplateRootfsName(templateID))
			return sizeErr == nil && sourceSize > 0 && sourceSize < desiredSizeBytes
		}); err != nil {
			return nil, err
		}
	}
	// The ownership generation doubles as the rootfs generation. A sandbox
	// rebuilt on another node must never reuse the source node's on-disk name,
	// which matters on the shared JFS namespace.
	gen := rootfsGenerationFromAnnotations(opts.ReqInfo.GetAnnotations())
	volume, err := l.createSnapshotRootfsFor(ctx, opts, store, sandboxID, templateID, gen, desiredSizeBytes, result)
	if err != nil {
		return nil, err
	}
	// A full snapshot restored for its rootfs alone was captured while the
	// guest was running, so the image is crash-consistent rather than clean.
	// Replay its journal before the VM boots on it. A filesystem-only capture
	// is already clean, and every other create has no snapshot rootfs at all.
	if rootfsOnlySnapshotRestore(opts) {
		if err := repairSnapshotRootfs(ctx, volume.FilePath); err != nil {
			// Unusable image: report failure and delete this attempt's artifact
			// so a retry cannot inherit it.
			if delErr := store.DeleteByKind(ctx, volume.VolumeName, cowKindVolume); delErr != nil {
				log.G(ctx).Warnf("snapshot rootfs cleanup %s after repair failure: %v", volume.VolumeName, delErr)
			}
			return nil, fmt.Errorf("%s: sandbox %s: %w", snapshotmode.ErrSnapshotRootfsUnusable, sandboxID, err)
		}
	}
	return volume, nil
}

// createSnapshotRootfsFor materializes the rootfs a restore runs on.
func (l *local) createSnapshotRootfsFor(
	ctx context.Context, opts *workflow.CreateContext, store cow.Store,
	sandboxID, templateID string, gen uint32, desiredSizeBytes uint64, result *StorageInfo,
) (*cowVolume, error) {
	// Cold start and same-node Pause Resume: always clone the package rootfs
	// snapshot into a sandbox-private RW volume (sb-<id>-rootfs-genN). Do not
	// attach the package snap as the live disk — snaps are RO and Commit
	// requires a volume source (volume follows sandbox lifecycle).
	volume, err := store.CreateSandboxRootfsFromTemplate(ctx, sandboxID, templateID, gen, desiredSizeBytes)
	if err == nil || !errors.Is(err, ErrCowObjectAlreadyExists) ||
		!staleResumeRootfsReplaceable(createContextStorageBackend(opts), opts, sandboxID, result) {
		return volume, err
	}
	return replaceStaleResumeRootfs(ctx, store, sandboxID, templateID, gen, desiredSizeBytes, err)
}

// replaceStaleResumeRootfs replaces the sb-<id>-rootfs-gen<gen> volume left by
// an earlier failed resume: resolve the pause source, keep the volume while it
// is in use or the check cannot tell, then delete it and derive it again from
// the source.
//
// Not covered: the check and delete are not atomic; when leases are
// unavailable the volume is kept; a volume already removed outside cubecow has
// no path left to check.
func staleResumeRootfsKind(existsErr error) string {
	var alreadyExists *CowObjectAlreadyExistsError
	if errors.As(existsErr, &alreadyExists) && alreadyExists.Kind != "" {
		return alreadyExists.Kind
	}
	return cowKindSnapshot
}

func replaceStaleResumeRootfs(ctx context.Context, store cow.Store, sandboxID, templateID string, gen uint32, desiredSizeBytes uint64, existsErr error) (*cowVolume, error) {
	name := SandboxRootfsName(sandboxID, gen)
	source := cowTemplateRootfsName(templateID)
	staleKind := staleResumeRootfsKind(existsErr)
	if _, err := store.ResolveDevPath(ctx, source, cowKindSnapshot); err != nil {
		return nil, fmt.Errorf("%w; keeping it: resolving %s to derive it again failed: %w", existsErr, source, err)
	}
	path, err := store.ResolveDevPath(ctx, name, staleKind)
	// The volume may have been removed outside cubecow (by hand, say) after
	// the collision. It is still deleted below: in FICLONE mode (the xfs
	// default) the engine keeps the name taken until it is deleted, and
	// DeleteByKind treats an object that is not found as deleted.
	gone := isCowSemantic(err, cubecow.SemNotFound)
	if err != nil && !gone {
		return nil, fmt.Errorf("%w; resolving the existing copy failed: %w", existsErr, err)
	}
	if !gone {
		inUse, err := fileInUse(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			gone = true
		case err != nil:
			// Unlike a holder, this may never clear up by itself, so the
			// error says the check failed rather than that the object is in
			// use.
			return nil, fmt.Errorf("%w; keeping it, cannot check whether a process still uses it: %w", existsErr, err)
		case inUse:
			log.G(ctx).Warnf("resume %s: keeping %s left by an earlier failed resume, %s is still open or mapped",
				sandboxID, name, path)
			return nil, fmt.Errorf("%w; keeping it, %s is still open or mapped on this node", existsErr, path)
		}
	}
	if err := store.DeleteByKind(ctx, name, staleKind); err != nil {
		return nil, fmt.Errorf("%w; removing the stale copy failed: %w", existsErr, err)
	}
	if gone {
		log.G(ctx).Infof("resume %s: %s left by an earlier failed resume was already gone from disk, deriving it again from %s",
			sandboxID, name, source)
	} else {
		log.G(ctx).Warnf("resume %s: removed %s left by an earlier failed resume, deriving it again from %s",
			sandboxID, name, source)
	}
	volume, err := store.CreateSandboxRootfsFromTemplate(ctx, sandboxID, templateID, gen, desiredSizeBytes)
	if err != nil {
		return nil, fmt.Errorf("replacing %s left by an earlier failed resume: deriving it again from %s failed: %w",
			name, source, err)
	}
	return volume, nil
}

// staleResumeRootfsReplaceable reports whether the existing sb-<id>-rootfs-gen<gen> volume
// may be considered for deletion and a fresh derive. It holds only for a
// same-node resume of a local PAUSED sandbox on the local xfs backend; the
// caller still checks that no process on this node has the object open:
//   - PausedTombstone is set only when that PAUSED row exists. The resume
//     holds the sandbox lifecycle lock for the whole create, and the rollback
//     of an earlier failed resume finished under that lock, so no other create
//     or destroy on this node is using the object.
//   - jfs keeps the volume on a JuiceFS mount shared by every node, and a
//     resume there can run on any of them: the VM of a failed attempt on
//     another node may still hold it, and neither the lock, the PAUSED row
//     nor a check on this node can see it.
//   - A second Default emptyDir volume of this same create collides with the
//     rootfs derived a moment ago; that one must not be deleted. Without the
//     create's volumes (nil result) there is no telling, so the object is kept.
func staleResumeRootfsReplaceable(backend string, opts *workflow.CreateContext, sandboxID string, result *StorageInfo) bool {
	if normalized, err := cow.NormalizeBackend(backend); err != nil || normalized != cow.BackendXFS {
		return false
	}
	if opts == nil || opts.ReqInfo == nil || !opts.IsPauseResume() || result == nil {
		return false
	}
	paused := opts.PausedTombstone
	if paused == nil || opts.PausedTombstoneGuard == nil || paused.SandboxID != sandboxID {
		return false
	}
	name := SandboxRootfsName(sandboxID, rootfsGenerationFromAnnotations(opts.ReqInfo.GetAnnotations()))
	for _, v := range result.Volumes {
		if v != nil && v.VolumeName == name {
			return false
		}
	}
	return true
}

// rootfsOnlySnapshotRestore reports that this create boots a fresh VM on a
// full snapshot's rootfs instead of restoring its memory.
func rootfsOnlySnapshotRestore(opts *workflow.CreateContext) bool {
	return opts != nil && !opts.IsRestart && opts.IsRootfsOnlyRestore()
}

func (l *local) dealCubeboxSnapV1Medium(ctx context.Context, opts *workflow.CreateContext, sandboxID, templateID, name, sizeStr string, result *StorageInfo) error {
	if l.useCowStorage() {
		size, err := resource.ParseQuantity(sizeStr)
		log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s", sizeStr, name)
		if err != nil {
			log.G(ctx).Errorf("invalid EmptyDir SizeLimit: %s", sizeStr)
			return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "invalid EmptyDir SizeLimit:%v", size)
		}
		if err := l.ensureCowManager(); err != nil {
			return err
		}
		sizes := normalizeRootfsSizes(size)
		volume, err := l.allocateSnapshotRootfs(ctx, opts, sandboxID, templateID, uint64(sizes.backendAllocSize.Value()), result)
		if err != nil {
			log.G(ctx).Errorf("allocate cubebox storage fail:%v", err)
			if _, ok := ret.FromError(err); ok {
				return err
			}
			return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "allocate cubebox storage fail:%v", err)
		}
		result.Volumes[name] = newDefaultMediumBackendInfo(name, volume.FilePath, size, sizes, volume)
		return nil
	}

	isOk := l.checkDiskAvailable(ctx)
	if !isOk && !l.config.DisableDiskCheck {
		return fmt.Errorf("disk exceed limit")
	}
	size, err := resource.ParseQuantity(sizeStr)
	log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s", sizeStr, name)
	if err != nil {
		log.G(ctx).Errorf("invalid EmptyDir SizeLimit: %s", sizeStr)
		return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "invalid EmptyDir SizeLimit:%v", size)
	}

	p, ok := l.poolFormat.Load(templateID)
	if !ok {
		// Template may still be in the create-time tmp pool until the
		// creating sandbox is Destroy'd and promoted into poolFormat.
		p, ok = l.tmpPoolFormat.Load(templateID)
	}
	if !ok {
		return fmt.Errorf("failed to get v1 template storage pool for templateID %s", templateID)
	}
	pool := p.(Pool)
	if devInfo, err := pool.Get(ctx, 0); err != nil {
		log.G(ctx).Errorf("allocate cubebox storage fail:%v", err)
		return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "allocate cubebox storage fail:%v", err)
	} else {
		info := &BackendFileInfo{
			Name:       name,
			FilePath:   devInfo.FilePath,
			SizeLimit:  size.Value() + diskSizeOverheadInBytes,
			Type:       "ext4",
			SourcePath: "disk",
			SizeLimitQ: size.String(),
			FSQuota:    size.Value() + diskSizeExtendInBytes,
			Medium:     cubebox.StorageMedium_StorageMediumDefault,
		}
		result.Volumes[name] = info
		return nil
	}
}

func (l *local) dealDefaultMedium(ctx context.Context, opts *workflow.CreateContext, sandboxID, name, sizeStr string, result *StorageInfo) error {
	size, err := resource.ParseQuantity(sizeStr)
	log.G(ctx).Debugf("req GetEmptyDir:%+v,vName:%s", sizeStr, name)
	if err != nil {
		log.G(ctx).Errorf("invalid EmptyDir SizeLimit: %s", sizeStr)
		return ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "invalid EmptyDir SizeLimit:%v", size)
	}
	sizes := normalizeRootfsSizes(size)

	if l.useCowStorage() {
		store, err := l.storeForBackend(createContextStorageBackend(opts))
		if err != nil {
			return err
		}
		gen := rootfsGenerationFromAnnotations(opts.ReqInfo.GetAnnotations())
		volume, err := store.CreateDefaultMediumVolume(ctx, sandboxID, name, gen, uint64(sizes.backendAllocSize.Value()))
		if err != nil {
			log.G(ctx).Errorf("allocate storage fail:%v", err)
			return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "allocate storage fail:%v", err)
		}
		result.Volumes[name] = newDefaultMediumBackendInfo(name, volume.FilePath, size, sizes, volume)
		return nil
	}

	if devInfo, err := l.getDevInfo(ctx, sizes.backendAllocSize); err != nil {
		log.G(ctx).Errorf("allocate storage fail:%v", err)
		return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "allocate storage fail:%v", err)
	} else {
		info := &BackendFileInfo{
			Name:       name,
			FilePath:   devInfo.FilePath,
			SizeLimit:  sizes.snapshotComparableSize.Value(),
			Type:       "ext4",
			SourcePath: "disk",
			SizeLimitQ: size.String(),
			FSQuota:    sizes.fsQuotaSize.Value(),
			Medium:     cubebox.StorageMedium_StorageMediumDefault,
		}
		result.Volumes[name] = info
		return nil
	}
}

func (l *local) getDevInfo(ctx context.Context, q resource.Quantity) (*devInfo, error) {
	isOk := l.checkDiskAvailable(ctx)
	if !isOk && !l.config.DisableDiskCheck {
		return nil, fmt.Errorf("disk exceed limit")
	}

	if p, ok := l.poolFormat.Load(q.String()); ok {
		return p.(Pool).Get(ctx, 0)
	} else if p, ok := l.poolFormat.Load(otherFormatSize); ok {
		return p.(Pool).GetSync(ctx, q.Value())
	}
	return nil, fmt.Errorf("failed to get default medium storage device info for size %s", q.String())
}

func (l *local) Destroy(ctx context.Context, opts *workflow.DestroyContext) (err error) {
	if opts == nil {
		return ret.Err(errorcode.ErrorCode_InvalidParamFormat, "workflow.DestroyContext nil")
	}
	if hybrid, ok := l.cubestorManager.(*HybridStore); ok {
		hybrid.releaseSandboxMemory(opts.SandboxID, "")
	}
	if workflow.RetainFor(opts).Storage {
		// The guest crashed without unmounting. Repair the retained ext4 and
		// confirm it is clean before the next cold boot; a torn directory
		// entry fails the guest before it can listen.
		return l.repairRetainedRootfs(ctx, opts.SandboxID)
	}
	log.G(ctx).Debugf("Destroy doing")
	start := time.Now()
	info, err := l.readBackendFileInfo(ctx, opts.SandboxID)
	if err != nil && errors.Is(err, ErrCowObjectMissing) {
		log.G(ctx).Warnf("storage metadata drift detected for %s: %v", opts.SandboxID, err)
		info, err = l.readBackendFileInfoRaw(ctx, opts.SandboxID)
	}
	workflow.RecordDestroyMetric(ctx, err, storageMetricDB, time.Since(start))
	if err != nil {

		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return nil
		}
		log.G(ctx).Fatalf("readBackendFileInfo fail:%v", err)
		return ret.Err(errorcode.ErrorCode_DestroyStorageFailed, err.Error())
	}
	defer func() {
		if err == nil {

			l.deleteBackendFileInfo(ctx, opts.SandboxID)
		}
	}()

	log.G(ctx).Debugf("Destroy_info:%s", utils.InterfaceToString(info))
	return l.destroy(ctx, info, opts)
}

func (l *local) destroy(ctx context.Context, info *StorageInfo, opts *workflow.DestroyContext) error {
	isRollback := false
	if opts != nil {
		isRollback = opts.IsRollBack
	}
	err := cdp.PreDelete(ctx, &cdp.DeleteOption{
		ID:                  info.SandboxID,
		ResourceType:        cdp.ResourceDeleteProtectionTypeStorage,
		SkipDeleteFlagCheck: isRollback,
	})
	if err != nil {
		return fmt.Errorf("storage destroy: pre delete storage failed: %w", err)
	}

	var errs error
	if err := l.destroyCubeBoxTemplateBase(ctx, info, opts); err != nil {
		errs = errors.Join(errs, err)
	}

	if err := l.destroyDefaultMediumVolumes(ctx, info, opts); err != nil {
		errs = errors.Join(errs, err)
	}

	if l.useCowStorage() && info != nil && strings.TrimSpace(info.SandboxID) != "" {
		backend := destroyStorageBackend(info, opts)
		l.releaseImportedMemoryVol(ctx, backend, info)
		if home := SnapshotHome(backend, SnapshotKindNormal, info.SandboxID); home != "" {
			if err := os.RemoveAll(home); err != nil && !os.IsNotExist(err) {
				log.G(ctx).Warnf("destroy sandbox %s: remove package dir %s: %v", info.SandboxID, home, err)
			}
		}
	}

	// plugin_volume: unmount all volumes that were provisioned via VolumePlugin.
	if err := l.detachPluginVolumes(ctx, info, opts); err != nil {
		errs = errors.Join(errs, err)
	}

	if err := l.cleanupHostDirVolumes(ctx, info); err != nil {
		errs = errors.Join(errs, err)
	}

	if errs != nil {
		return ret.Err(errorcode.ErrorCode_DestroyStorageFailed, errs.Error())
	}
	return nil
}

func (l *local) destroyDefaultMediumVolumes(ctx context.Context, info *StorageInfo, opts *workflow.DestroyContext) error {
	var errs error
	var store cow.Store
	for _, v := range info.Volumes {
		if v == nil {
			continue
		}
		if v.VolumeName != "" {
			if store == nil {
				selected, err := l.storeForBackend(destroyStorageBackend(info, opts))
				if err != nil {
					errs = errors.Join(errs, err)
					continue
				}
				store = selected
			}
			err := store.DeleteByKind(ctx, v.VolumeName, v.Kind)
			if err != nil {
				// Busy / in-flight export is not a Cubelet leak. The
				// backend collects the object; leak detection greps
				// volumeDeleteDeferredLog and ignores this name.
				warnVolumeDeleteDeferred(ctx, v.VolumeName, v.Kind, err)
			}
			continue
		}
		err := atomicDelete(v.FilePath)
		if err != nil {
			errs = errors.Join(errs, err)
			log.G(ctx).Errorf("delete:%s,fail:%v", v.FilePath, err)
		} else {
			l.DecrSize(v.SizeLimit)
		}
	}
	return errs
}

func (l *local) destroyCubeBoxTemplateBase(ctx context.Context, info *StorageInfo, opts *workflow.DestroyContext) error {
	if l.useCowStorage() {
		return nil
	}
	if opts == nil {
		return nil
	}

	if info.InstanceType != cubebox.InstanceType_cubebox.String() ||
		info.TemplateID == "" || info.SandboxID == info.TemplateID ||
		l.config.PoolType != cp_reflink_type {
		return nil
	}

	templateID := info.TemplateID

	log.G(ctx).Debugf("destroyCubeBoxTemplateBase:%s", info.TemplateID)
	if ctx.Value(cleanupCtx{}) != nil || opts.IsRollBack {

		log.G(ctx).Warnf("destroyCubeBoxTemplateBase:%s from cleanup/failover, no need to init base file", templateID)
		l.tmpPoolFormat.Delete(templateID)
		return nil
	}

	p, ok := l.tmpPoolFormat.Load(templateID)
	if !ok {
		log.G(ctx).Errorf("templateID not found: %s", templateID)
		return ret.Errorf(errorcode.ErrorCode_AppSnapshotNotExist, "templateID not found: %s", templateID)
	}
	defer l.tmpPoolFormat.Delete(templateID)
	if err := p.(Pool).InitBaseFile(ctx); err != nil {
		return err
	}
	l.poolFormat.Store(templateID, p)
	// The creating sandbox's EmptyDir volume points at the template base.
	// Keep that file for the pool; do not let destroyDefaultMediumVolumes
	// atomicDelete it afterward.
	for name, v := range info.Volumes {
		if v == nil || v.VolumeName != "" {
			continue
		}
		delete(info.Volumes, name)
	}
	return nil
}

func (l *local) updateBlocksCap() {
	capBlocks, capInodes, err := utils.GetDeviceIdleRatio(l.config.DataPath)
	if err == nil {
		l.capBlocks.Store(int32(capBlocks))
		l.capInodes.Store(int32(capInodes))
	}
}
func (l *local) CleanUp(ctx context.Context, opts *workflow.CleanContext) error {
	log.G(ctx).Errorf("CleanUp doing")
	sandBoxID := opts.SandboxID
	ctx = context.WithValue(ctx, cleanupCtx{}, struct{}{})
	if err := l.Destroy(ctx, &workflow.DestroyContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{
			SandboxID: sandBoxID,
		},
	}); err != nil {

		log.G(ctx).Errorf("CleanUp fail:%v", err)
		return err
	}

	return nil
}

func (l *local) failoverDir() string {
	return filepath.Join(l.config.RootPath, failoverDir)
}

func (l *local) deleteBackendFileInfo(ctx context.Context, id string) error {

	err := l.db.Delete(bucketName, id)
	if err != nil {
		log.G(ctx).Warnf("db delete id :%s,err:%s", id, err)
		err = atomicDelete(filepath.Join(l.failoverDir(), id))
		if err != nil {
			log.G(ctx).Warnf("db delete failover id :%s,err:%s", id, err)
		}
	}
	return err
}

func (l *local) readBackendFileInfoRaw(ctx context.Context, id string) (*StorageInfo, error) {
	b, err := l.db.Get(bucketName, id)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			fileName := filepath.Join(l.failoverDir(), id)
			if fileName == l.failoverDir() {

				return nil, utils.ErrorKeyNotFound
			}
			if exist, _ := utils.DenExist(fileName); exist {
				b, err = os.ReadFile(fileName)
				if err != nil {
					return nil, err
				}
			} else {
				return nil, utils.ErrorKeyNotFound
			}
		} else {
			return nil, utils.ErrorKeyNotFound
		}
	}
	bf := &StorageInfo{}
	err = jsoniter.ConfigFastest.Unmarshal(b, bf)
	if err != nil {
		return nil, err
	}
	return bf, nil
}

func (l *local) readBackendFileInfo(ctx context.Context, id string) (*StorageInfo, error) {
	bf, err := l.readBackendFileInfoRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := l.refreshCowPaths(bf); err != nil {
		return nil, err
	}
	return bf, nil
}

func (l *local) writeBackendFileInfo(ctx context.Context, id string, info *StorageInfo) error {
	b, _ := jsoniter.ConfigFastest.Marshal(info)
	err := l.db.Set(bucketName, id, b)
	if err != nil {

		er := os.WriteFile(filepath.Join(l.failoverDir(), id), b, 0666)
		if er != nil {
			_ = atomicDelete(filepath.Join(l.failoverDir(), id))
			return fmt.Errorf("%w:%s", err, er)
		}
	}
	return nil
}

func (l *local) updateCubeBoxBaseInfo(ctx context.Context, templateID string) error {
	info, err := l.readBackendFileInfo(ctx, templateID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return nil
		}
		return err
	}
	info.UpdateAt = time.Now()
	b, _ := jsoniter.ConfigFastest.Marshal(info)
	err = l.db.Set(bucketName, templateID, b)
	if err != nil {

		er := os.WriteFile(filepath.Join(l.failoverDir(), templateID), b, 0666)
		if er != nil {
			_ = atomicDelete(filepath.Join(l.failoverDir(), templateID))
			return fmt.Errorf("%w:%s", err, er)
		}
	}
	return nil
}

func (l *local) readAllFileInfo() (map[string][]byte, error) {
	all, _ := l.db.ReadAll(bucketName)
	denList, err := ReadDir(l.failoverDir())
	if err != nil {
		return all, nil
	}
	for _, den := range denList {
		if den.IsDir() {
			continue
		}
		filePath := filepath.Join(l.failoverDir(), den.Name())
		b, err := os.ReadFile(filePath)
		if err != nil {
			continue
		}
		if all == nil {
			all = map[string][]byte{}
		}
		all[den.Name()] = b
	}
	return all, nil
}

func (l *local) readAllStorageInfo() (map[string]*StorageInfo, error) {
	all, err := l.readAllFileInfo()
	if err != nil {
		return nil, err
	}
	storageInfo := make(map[string]*StorageInfo)
	for id, data := range all {
		info := &StorageInfo{}
		err := jsoniter.ConfigFastest.Unmarshal(data, info)
		if err != nil {
			continue
		}
		if err := l.refreshCowPaths(info); err != nil {
			continue
		}
		storageInfo[id] = info
	}
	return storageInfo, nil
}

func (l *local) incrSize(s int64) {
	l.usedDiskSize.Add(s)
}

func (l *local) DecrSize(s int64) {
	l.usedDiskSize.Add(-s)
}

func (l *local) checkDiskAvailable(ctx context.Context) bool {

	if l.capBlocks.Load() != 0 && l.capInodes.Load() != 0 {
		if l.capBlocks.Load() < l.config.FreeBlocksThreshold || l.capInodes.Load() < l.config.FreeInodesThreshold {
			log.G(ctx).Fatalf("Storage freeBlocks:%d freeInodes:%d is exceed (%d:%d)",
				l.capBlocks.Load(), l.capInodes.Load(), l.config.FreeBlocksThreshold, l.config.FreeInodesThreshold)
			return false
		}
	}
	return true
}

func GetPCIDiskInfo(ctx context.Context, id string) (*disk.CubePCIDiskInfo, error) {
	if localStorage == nil {
		return nil, nil
	}
	info, err := localStorage.readBackendFileInfo(ctx, id)
	if err != nil && !errors.Is(err, utils.ErrorKeyNotFound) {
		CubeLog.WithContext(ctx).Errorf("GetPCIDiskInfo fail %w", err)
		return nil, err
	}
	if errors.Is(err, utils.ErrorKeyNotFound) {
		return nil, nil
	}
	return info.CubePCIDiskInfo, nil
}

type BackendFileInfo struct {
	Name string

	SizeLimit int64

	FSQuota int64

	FilePath string

	VolumeName string

	Kind string

	Gen uint32

	Type string

	SourcePath string

	SizeLimitQ string

	Medium cubebox.StorageMedium

	BDF string

	// NeedResize is a transient create-time signal telling CubeShim to run
	// online ext4 expansion on first boot; never persisted across restarts.
	NeedResize bool `json:"-"`
}

type StorageInfo struct {
	Namespace string

	SandboxID string
	Volumes   map[string]*BackendFileInfo

	CubePCIDiskInfo *disk.CubePCIDiskInfo

	CubePCISystemDiskInfo *disk.CubePCISystemDiskInfo

	InstanceType string    `json:"instanceType,omitempty"`
	TemplateID   string    `json:"templateId,omitempty"`
	Backend      string    `json:"backend,omitempty"`
	CreateAt     time.Time `json:"createAt,omitempty"`
	UpdateAt     time.Time `json:"updateAt,omitempty"`

	HostDirBackendInfos map[string]*HostDirBackendInfo `json:"hostDirBackendInfos,omitempty"`

	RestoreMemoryVolURL string `json:"-"`

	// RestoreMemoryPrefetchSock is the Unix socket the hypervisor hands the
	// memory to before the VM starts when the snapshot it is restored from
	// keeps a stream of its modified pages (EnvCubeIAASnapshot=dirty): the
	// prefetcher on it writes the decoded pages over the mapped base image.
	// Empty when the VM maps its image itself and nothing is written over it.
	RestoreMemoryPrefetchSock string `json:"-"`

	// ImportedMemoryVol is a sandbox-private memory disk recorded by older
	// releases. Destroy deletes it. New creates leave it empty and read the
	// package memory snapshot directly.
	ImportedMemoryVol string `json:"importedMemoryVol,omitempty"`

	// PluginVolumeBackendInfos records the result of every plugin_volume attach.
	// Keyed by Volume.name (the RunCubeSandboxRequest name, not volumeID).
	// Persisted in the same DB bucket as the rest of StorageInfo so
	// Destroy / CleanUp can reconstruct what to detach.
	PluginVolumeBackendInfos map[string]*PluginVolumeBackendInfo `json:"pluginVolumeBackendInfos,omitempty"`
}

func (i *StorageInfo) GetNICQueues() int64 {
	var queues int64 = 0

	if i.CubePCIDiskInfo != nil && i.CubePCIDiskInfo.Queues > 0 {
		queues = i.CubePCIDiskInfo.Queues
	}

	if i.CubePCISystemDiskInfo != nil && i.CubePCISystemDiskInfo.Queues > 0 {
		queues += i.CubePCISystemDiskInfo.Queues
	}

	return queues
}

func atomicDelete(path string) error {

	atomicPath := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s", filepath.Base(path)))
	if err := os.Rename(path, atomicPath); err != nil && !os.IsExist(err) {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.RemoveAll(atomicPath)
}

func ReadDir(name string) ([]os.DirEntry, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dirs, err := f.ReadDir(-1)
	return dirs, err
}

func (l *local) ensureSymlink(ctx context.Context, uniquePath string, targetPath string) error {
	lock := l.multiLock.Get(uniquePath)
	lock.Lock()
	defer lock.Unlock()

	if linkInfo, err := os.Lstat(uniquePath); err == nil {
		if linkInfo.Mode()&os.ModeSymlink != 0 {

			target, err := os.Readlink(uniquePath)
			if err == nil && target == targetPath {
				log.G(ctx).Debugf("symlink already exists: %s -> %s", uniquePath, target)
				return nil
			}

			log.G(ctx).Warnf("symlink target mismatch, removing: %s", uniquePath)
			if err := os.Remove(uniquePath); err != nil {
				return fmt.Errorf("failed to remove old symlink: %w", err)
			}
		} else {

			return fmt.Errorf("path exists but is not a symlink: %s", uniquePath)
		}
	}

	parentDir := filepath.Dir(uniquePath)

	if _, err := os.Stat(parentDir); os.IsNotExist(err) {

		if err := os.MkdirAll(parentDir, os.ModeDir|0755); err != nil {
			return fmt.Errorf("failed to create parent directory %s: %w", parentDir, err)
		}
	}

	if err := os.Symlink(targetPath, uniquePath); err != nil {
		return fmt.Errorf("failed to create symlink from %s to %s: %w", uniquePath, targetPath, err)
	}

	log.G(ctx).Infof("created symlink: %s -> %s", uniquePath, targetPath)
	return nil
}

func (l *local) readStorageInfo(ctx context.Context, id string, bucketName string, failoverDirFunc func() string, infoType interface{}) error {
	b, err := l.db.Get(bucketName, id)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			fileName := filepath.Join(failoverDirFunc(), id)
			if fileName == failoverDirFunc() {

				return utils.ErrorKeyNotFound
			}
			if exist, _ := utils.DenExist(fileName); exist {
				b, err = os.ReadFile(fileName)
				if err != nil {
					return err
				}
			} else {
				return utils.ErrorKeyNotFound
			}
		} else {
			return utils.ErrorKeyNotFound
		}
	}
	err = jsoniter.ConfigFastest.Unmarshal(b, infoType)
	if err != nil {
		return err
	}
	return nil
}

func (l *local) writeStorageInfo(ctx context.Context, id string, info interface{}, bucketName string, failoverDirFunc func() string) error {
	b, _ := jsoniter.ConfigFastest.Marshal(info)
	err := l.db.Set(bucketName, id, b)
	if err != nil {

		er := os.WriteFile(filepath.Join(failoverDirFunc(), id), b, 0666)
		if er != nil {
			if delErr := atomicDelete(filepath.Join(failoverDirFunc(), id)); delErr != nil {
				return fmt.Errorf("write file failed: %w, delete failed: %v", er, delErr)
			}
			return fmt.Errorf("%w:%s", err, er)
		}
	}
	return nil
}

func (l *local) deleteStorageInfo(ctx context.Context, id string, bucketName string, failoverDirFunc func() string) error {
	err := l.db.Delete(bucketName, id)
	if err != nil {
		log.G(ctx).Warnf("db delete id :%s,err:%s", id, err)
		delErr := atomicDelete(filepath.Join(failoverDirFunc(), id))
		if delErr != nil {
			log.G(ctx).Warnf("db delete failover id :%s,err:%s", id, delErr)
		}
	}
	return err
}
