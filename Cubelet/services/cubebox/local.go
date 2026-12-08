// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/containerd/containerd/api/services/tasks/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/mount"
	v2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/containerd/v2/plugins/services"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cbri"
	cubeconfig "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	protobuf "google.golang.org/protobuf/proto"

	cubeimages "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/netfile"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/rootfs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/runc"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/taskio"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const (
	cubeShimPluginName = "io.containerd.sandbox.controller.v1.cube-shim"
)

type CubeConfig struct {
	RootPath  string `toml:"root_path"`
	StatePath string `toml:"state_path"`

	CubeHostSharedDir  string `toml:"cube_host_shared_dir"`
	CubeHyperVisorPath string `toml:"cube_hypervisor_path"`
	CubeShimPath       string `toml:"cube_shim_path"`
	NetfilePath        string `toml:"-"`

	DisableHostCgroup bool `toml:"disable_host_cgroup"`

	DisableVmCgroup bool `toml:"disable_vm_cgroup"`

	DefaultRuntimeName string `toml:"default_runtime_name"`

	Runtimes map[string]cubeconfig.Runtime `toml:"runtimes"`

	CubeboxGc CubeboxGc `toml:"cubebox_gc"`
}

type CubeboxGc struct {
	Disabled   bool          `toml:"disabled"`
	GcInterval time.Duration `toml:"gc_interval"`
	GcTimeout  time.Duration `toml:"gc_timeout"`
}

func init() {
	registry.Register(&plugin.Registration{
		Type: constants.InternalPlugin,
		ID:   constants.CubeboxID.ID(),
		Requires: []plugin.Type{
			plugins.ShimPlugin,
			plugins.EventPlugin,
			plugins.ServicePlugin,
			plugins.SandboxStorePlugin,
			plugins.SandboxControllerPlugin,
			plugins.CRIServicePlugin,
			constants.PluginCBRIManager,
			constants.CubeStorePlugin,
		},
		Config: defaultConfig(),
		InitFn: func(ic *plugin.InitContext) (_ interface{}, err error) {
			config := ic.Config.(*CubeConfig)
			if config.RootPath == "" {
				config.RootPath = ic.Properties[plugins.PropertyRootDir]
			}
			if config.StatePath == "" {
				config.StatePath = ic.Properties[plugins.PropertyStateDir]
			}

			if config.CubeHostSharedDir == "" {
				config.CubeHostSharedDir = defaultCubeHostSharedDir
			}
			if config.CubeHyperVisorPath == "" {
				config.CubeHyperVisorPath = defaultChPath
			}
			if config.CubeShimPath == "" {
				config.CubeShimPath = defaultShimPath
			}
			if err := os.MkdirAll(path.Clean(config.RootPath), os.ModeDir|0755); err != nil {
				return nil, fmt.Errorf("init RootPath dir failed: %w", err)
			}
			if err := os.MkdirAll(path.Clean(config.StatePath), os.ModeDir|0755); err != nil {
				return nil, fmt.Errorf("init StatePath dir failed: %w", err)
			}

			config.NetfilePath = path.Join(config.StatePath, "netfile")

			if config.DefaultRuntimeName == "" {
				return nil, fmt.Errorf("`default_runtime_name` is empty")
			}
			if _, ok := config.Runtimes[config.DefaultRuntimeName]; !ok {
				return nil, fmt.Errorf("no corresponding runtime configured in `runtimes` for `default_runtime_name = \"%s\"", config.DefaultRuntimeName)
			}

			for k, r := range config.Runtimes {
				if !r.PrivilegedWithoutHostDevices && r.PrivilegedWithoutHostDevicesAllDevicesAllowed {
					return nil, errors.New("`privileged_without_host_devices_all_devices_allowed` requires `privileged_without_host_devices` to be enabled")
				}

				if len(r.Sandboxer) == 0 {
					r.Sandboxer = constants.PluginSandboxControllerCubeShim
					config.Runtimes[k] = r
				}

				if len(r.IOType) == 0 {
					r.IOType = cubeconfig.IOTypeFifo
				}
				if r.IOType != cubeconfig.IOTypeStreaming && r.IOType != cubeconfig.IOTypeFifo {
					return nil, errors.New("`io_type` can only be `streaming` or `named_pipe`")
				}
			}

			CubeLog.Infof("%v init config:%+v", fmt.Sprintf("%v.%v", constants.InternalPlugin,
				constants.CubeboxID), config)

			client, err := containerd.New(
				"",
				containerd.WithDefaultPlatform(platforms.Default()),
				containerd.WithInMemoryServices(ic),
			)
			if err != nil {
				return nil, fmt.Errorf("init containerd connect failed.%s", err)
			}

			svcs, err := ic.GetByType(plugins.ServicePlugin)
			if err != nil {
				return nil, fmt.Errorf("failed to get services: %w", err)
			}
			i, ok := svcs[services.TasksService]
			if !ok {
				return nil, errors.New("tasks service not found")
			}

			obj, err := ic.GetByID(plugins.CRIServicePlugin, "images")
			if err != nil {
				return nil, fmt.Errorf("failed to get cri images service: %w", err)
			}

			cbriObj, err := ic.GetByID(constants.PluginCBRIManager, constants.PluginManager)
			if err != nil {
				return nil, fmt.Errorf("failed to get cbri manager: %w", err)
			}
			cbriManager, ok := cbriObj.(cbri.APIManager)
			if !ok {
				return nil, errors.New("cbri manager is not a cbri plugin")
			}
			cubeboxAPIObj, err := ic.GetByID(constants.CubeStorePlugin, constants.CubeboxID.ID())
			if err != nil {
				return nil, fmt.Errorf("get cubebox api client fail:%v", err)
			}
			storagePluginObj, err := ic.GetByID(constants.InternalPlugin, constants.StorageID.ID())
			if err != nil {
				return nil, fmt.Errorf("get storage plugin fail:%v", err)
			}
			storageRecoverer, ok := storagePluginObj.(storage.StateRecoverer)
			if !ok {
				return nil, errors.New("storage plugin does not support state recovery")
			}
			if setter, ok := cubeboxAPIObj.(cubes.ContainerdClientSetter); ok {
				setter.SetContainerdClient(client)
			}

			shimPlugin, err := ic.GetSingle(plugins.ShimPlugin)
			if err != nil {
				return nil, fmt.Errorf("get shim plugin fail:%v", err)
			}

			l := &local{
				client:         client,
				localTask:      i.(tasks.TasksClient),
				config:         config,
				criImage:       obj.(*cubeimages.CubeImageService),
				cbriManager:    cbriManager,
				cubeboxManger:  cubeboxAPIObj.(cubes.CubeboxAPI),
				shims:          shimPlugin.(*v2.ShimManager),
				envdHTTPClient: newEnvdHTTPClient(),
				envdInitPort:   defaultEnvdInitPort,
			}
			if preflightSetter, ok := storagePluginObj.(storage.RootfsResizePreflightSetter); ok {
				preflightSetter.SetRootfsResizePreflight(l.preflightRootfsResizeCapabilities)
			}

			CubeLog.Info("Start recovering state")

			cbriManager.SetCubeRuntimeImplementation(l)
			afterRecover := func(tmpCtx context.Context, cb *cubeboxstore.CubeBox) error {
				return storageRecoverer.RecoverSandboxStorage(tmpCtx, cb.ID)
			}

			if rev, ok := l.cubeboxManger.(cubes.RocoverCubebox); ok {
				if err := rev.RecoverAllCubebox(namespaces.WithNamespace(context.Background(), namespaces.Default), afterRecover); err != nil {
					return nil, fmt.Errorf("recover cubebox: %v", err)
				}
			} else {
				return nil, fmt.Errorf("cubebox manager not support recover")
			}

			virtiofs.Init(config.StatePath)
			runc.Init(config.RootPath)
			taskio.Init(taskio.FIFODir(config.StatePath))
			rootfs.Init(config.RootPath)
			return l, nil
		},
	})
}

func defaultConfig() *CubeConfig {
	return &CubeConfig{
		CubeHostSharedDir:  defaultCubeHostSharedDir,
		CubeHyperVisorPath: defaultChPath,
		CubeShimPath:       defaultShimPath,
		CubeboxGc: CubeboxGc{
			GcInterval: 10 * time.Minute,
			GcTimeout:  10 * time.Minute,
		},
	}
}

type local struct {
	client    *containerd.Client
	localTask tasks.TasksClient
	config    *CubeConfig
	shims     *v2.ShimManager

	criImage       *cubeimages.CubeImageService
	cbriManager    cbri.APIManager
	cubeboxManger  cubes.CubeboxAPI
	envdHTTPClient *http.Client
	envdInitPort   int
	// Optional per-instance retry policy for deterministic, bounded tests.
	envdInitRetryPolicy *envdRetryPolicy

	// newContainerFn is the container-creation step the create flow starts
	// with. It is a field so a test can drive the record bookkeeping that has
	// to happen before the shim is spawned without standing up a containerd
	// client; nil means the real client.
	newContainerFn func(context.Context, string, ...containerd.NewContainerOpts) (containerd.Container, error)

	// shimIntentTTL bounds how long the "a shim may have been spawned" record
	// may keep this sandbox's tap, IP and volumes allocated when no process can
	// be found for it anywhere on the host. It is pushed in once at startup by
	// the cubebox-service plugin, which owns the cleanup-policy configuration,
	// and read by the destroy path, whose cleanup runs from a sibling plugin.
	// The two can be initialized concurrently, so the handover is atomic rather
	// than a plain field. Zero — the value before that call, and the
	// fail-closed one — means the intent never ages out. Nanoseconds.
	shimIntentTTL atomic.Int64

	// admissionMu protects the shared create/resume ledger, not workflow I/O.
	// Each reservation holds full demand; accounting adds only the part not
	// already represented by its current store row.
	admissionMu    sync.Mutex
	admissionQuota atomic.Pointer[admissionQuota]
	reserved       map[string]*resourceReservation

	// A failed Create-from-pause restores its PAUSED row on rollback. Because a
	// late rollback can overlap with a client retry that already claimed or
	// replaced the same sandbox ID, pausedTombstoneMu serializes the read /
	// decide / write sequence against the next attempt's arm, Save, and delete
	// transitions. pausedTombstoneEpoch tracks the latest attempt epoch per
	// paused/resumed sandbox ID (without retaining CubeBox pointers across
	// attempts).
	pausedTombstoneMu    sync.Mutex
	pausedTombstoneEpoch map[string]uint64
	pausedTombstoneSeq   uint64
}

const (
	defaultCubeHostSharedDir = "/run/cube-containers/shared/sandboxes"
	cmdTimeout               = time.Second * 3
	defaultChPath            = "/usr/local/services/cubetoolbox/cube-hypervisor/cube-hypervisor"
	defaultShimPath          = "/usr/local/services/cubetoolbox/cube-shim/bin/containerd-shim-cube-rs"
)

func (l *local) ID() string {
	return constants.CubeboxID.ID()
}

// SetShimIntentTTL hands the destroy path the age at which an unresolved
// shim-spawn intent stops blocking resource cleanup. It is called once, from
// the cubebox-service plugin init, before any workflow step runs.
func (l *local) SetShimIntentTTL(ttl time.Duration) {
	if l == nil {
		return
	}
	l.shimIntentTTL.Store(int64(ttl))
}

// ShimIntentTTL exposes the configured bound so the cubebox-service plugin can
// report it alongside the rest of the cleanup policy.
func (l *local) ShimIntentTTL() time.Duration {
	if l == nil {
		return 0
	}
	return time.Duration(l.shimIntentTTL.Load())
}

// BackfillShimIntentTimestamps stamps an age onto every recorded shim intent
// that predates Endpoint.ShimSpawnedAt.
//
// Those records are otherwise "unknown age", which the destroy path treats as
// never-stale — the very state this field exists to bound. Stamping them at
// startup gives them a fresh, full TTL instead: they are not released early,
// and they are not stuck forever either.
func (l *local) BackfillShimIntentTimestamps(ctx context.Context) {
	if l == nil || l.cubeboxManger == nil {
		return
	}
	now := time.Now()
	for _, cb := range l.cubeboxManger.List() {
		if cb == nil {
			continue
		}
		if err := l.stampShimIntentAge(ctx, cb, now); err != nil {
			log.G(ctx).Errorf("stamp shim intent age on %s: %v; it will stay fail-closed until the "+
				"intent is rewritten by a new create", cb.ID, err)
		}
	}
}

// stampShimIntentAge gives one recorded intent an age under that record's own
// lock. The check, the stamp and the persist have to see the same record state,
// and every other in-place writer of Endpoint takes this lock too.
func (l *local) stampShimIntentAge(ctx context.Context, cb *cubeboxstore.CubeBox, now time.Time) error {
	cb.Lock()
	defer cb.Unlock()
	if !cb.Endpoint.ShimSpawned || !cb.Endpoint.ShimSpawnedAt.IsZero() {
		return nil
	}
	cb.Endpoint.ShimSpawnedAt = now
	return l.cubeboxManger.SyncByID(ctx, cb.ID, cubes.WithNoEvent)
}

func (l *local) Init(ctx context.Context, opts *workflow.InitInfo) error {

	CubeLog.WithContext(ctx).Errorf("Init doing")
	defer CubeLog.WithContext(ctx).Errorf("Init end")

	nses, err := l.client.NamespaceService().List(ctx)
	if err != nil {
		return err
	}
	for _, ns := range nses {
		ctx = context.WithValue(ctx, CubeLog.KeyNamespace, ns)
		CubeLog.WithContext(ctx).Debugf("loading tasks in %v namespace", ns)
		ctx = namespaces.WithNamespace(ctx, ns)
		containers, err := l.client.Containers(ctx)
		if err != nil {
			CubeLog.WithContext(ctx).Warnf("loading tasks in %v namespace fail:%v", err)
			continue
		}
		for _, cnt := range containers {
			opts := &workflow.DestroyContext{
				BaseWorkflowInfo: workflow.BaseWorkflowInfo{
					SandboxID: cnt.ID(),
				},
			}
			err := l.Destroy(ctx, opts)
			if err != nil {
				CubeLog.WithContext(ctx).Errorf("Destroy %v fail:%v", cnt.ID(), err)
				continue
			}
		}
	}

	exist, _ := utils.DenExist(l.config.CubeHostSharedDir)
	if exist {
		sandBoxDirs, err := os.ReadDir(l.config.CubeHostSharedDir)
		if err != nil {
			return err
		}
		for _, sandBoxID := range sandBoxDirs {
			if !sandBoxID.IsDir() {
				continue
			}

			containerDirs, err := os.ReadDir(l.getMountPath(sandBoxID.Name()))
			if err != nil {
				mountPath := l.GetSharePath(sandBoxID.Name())
				if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
					CubeLog.WithContext(ctx).Errorf("unmount %v fail:%v", mountPath, er)
				}
				continue
			}
			for _, cnt := range containerDirs {
				if _, err := uuid.Parse(cnt.Name()); err == nil {

					mountPath := l.getMountPathRootfsPath(sandBoxID.Name(), cnt.Name())
					if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
						CubeLog.WithContext(ctx).Errorf("unmount %v fail:%v", mountPath, er)
					}
				} else {
					mountPath := filepath.Join(l.getMountPath(sandBoxID.Name()), cnt.Name())
					if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
						CubeLog.WithContext(ctx).Errorf("unmount %v fail:%v", mountPath, er)
					}
				}
				mountPath := l.GetSharePath(sandBoxID.Name())
				if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
					CubeLog.WithContext(ctx).Errorf("unmount %v fail:%v", mountPath, er)
				}
			}
		}
	}

	removeContainers(ctx, l.client)

	time.Sleep(time.Second)

	for _, d := range []string{l.config.RootPath, l.config.CubeHostSharedDir, l.config.NetfilePath} {
		remove := os.RemoveAll
		if d == l.config.RootPath {
			remove = removeCubeboxRootKeepingRollback
		}
		if err := remove(d); err != nil {
			return fmt.Errorf("%v  RemoveAll failed:%v", d, err.Error())
		}
	}

	for _, d := range []string{l.config.RootPath, l.config.CubeHostSharedDir} {
		if err := os.MkdirAll(d, 0711); err != nil {
			return fmt.Errorf("%v  MkdirAll failed:%v", d, err.Error())
		}
	}

	err = l.cubeboxManger.Init(ctx)
	if err != nil {
		return fmt.Errorf("cubeboxManger Init failed:%v", err.Error())
	}

	taskio.Init(taskio.FIFODir(l.config.StatePath))
	return nil
}

func removeContainers(ctx context.Context, client *containerd.Client) {
	nslist, err := client.NamespaceService().List(ctx)
	if err != nil {
		CubeLog.WithContext(ctx).Warnf("loading namespaces fail:%v", err)
		return
	}
	for _, ns := range nslist {
		ctx = namespaces.WithNamespace(ctx, ns)
		containers, err := client.Containers(ctx)
		if err != nil {
			CubeLog.WithContext(ctx).Warnf("loading container fail: %v", err)
			return
		}

		for _, cnt := range containers {
			if err = client.ContainerService().Delete(ctx, cnt.ID()); err != nil && !errdefs.IsNotFound(err) {
				CubeLog.WithContext(ctx).Errorf("remove container %q: %v", cnt.ID(), err)
			}
		}
	}
}

func (l *local) GetSharePath(id string) string {
	return filepath.Join(l.config.CubeHostSharedDir, id, "shared")
}

func (l *local) getMountPath(id string) string {
	return filepath.Join(l.config.CubeHostSharedDir, id, "mounts")
}

func (l *local) getSandboxPath(id string) string {
	return filepath.Join(l.config.CubeHostSharedDir, id)
}

func (l *local) getMountPathRootfsPath(sandBoxID, id string) string {
	return filepath.Join(l.config.CubeHostSharedDir, sandBoxID, "mounts", id, "rootfs")
}

const UmountNoFollow = 0x8

func unmountNoFollow(path string) error {

	return mount.UnmountAll(path, 0)
}

func (l *local) CleanUp(ctx context.Context, opts *workflow.CleanContext) error {

	if opts == nil {
		return nil
	}
	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"cubeboxID": opts.SandboxID,
		"step":      "cubeboxCleanUp",
	})
	stepLog.Errorf("CleanUp sandBox:%s", opts.SandboxID)
	sandBoxID := opts.SandboxID
	info, err := l.cubeboxManger.Get(ctx, sandBoxID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return nil
		}
		CubeLog.WithContext(ctx).Warnf("clean up getSandBoxInfo [%s] fail:%v", sandBoxID, err)
		return err
	}

	ns := info.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)

	err = l.cbriManager.DestroySandbox(ctx, info.SandboxID)
	if err != nil {
		log.G(ctx).Errorf("faild to destroy cbri sandbox %s", err.Error())
		return fmt.Errorf("faild to destroy cbri sandbox")
	}

	var ctrLists []*cubeboxstore.Container
	for id := range info.All() {
		ctr, err := info.Get(id)
		if err != nil {
			stepLog.Warnf("CleanUp get container %s fail: %v", sandBoxID, err)
			continue
		}
		ctrLists = append(ctrLists, ctr)
	}
	ctrLists = append(ctrLists, info.FirstContainer())
	runtimeEvidence := l.collectSandboxRuntimeEvidence(ctx, info)
	for _, ctr := range ctrLists {
		err = l.stopTask(ctx, ctr.Container)
		if err != nil {
			stepLog.Warnf("CleanUp stopTask %s fail: %v", sandBoxID, err)
		}
	}
	if err := waitSandboxRuntimeGone(ctx, sandBoxID, runtimeEvidence); err != nil {
		return fmt.Errorf("shim process still Exists [%s]: %w", sandBoxID, err)
	}

	var (
		result *multierror.Error
	)

	umountFn := func(sandBoxID, id string) error {
		var (
			result *multierror.Error
		)

		containerDirs, err := os.ReadDir(l.getMountPath(sandBoxID))
		if err != nil && !os.IsNotExist(err) {
			return err
		}

		for _, cnt := range containerDirs {
			if cnt.Name() == id {

				mountPath := l.getMountPathRootfsPath(sandBoxID, id)
				if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
					result = multierror.Append(result, fmt.Errorf("umount [%s] fail: %w", mountPath, er))
				}
			} else {
				mountPath := filepath.Join(l.getMountPath(sandBoxID), cnt.Name())
				if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
					result = multierror.Append(result, fmt.Errorf("umount [%s] fail: %w", mountPath, er))
				}
			}
		}
		return result.ErrorOrNil()
	}

	for id := range info.All() {
		if er := umountFn(sandBoxID, id); er != nil {
			result = multierror.Append(result, err)
		}
	}

	if er := umountFn(sandBoxID, sandBoxID); er != nil {
		result = multierror.Append(result, err)
	}

	mountPath := l.GetSharePath(sandBoxID)
	if er := unmountNoFollow(mountPath); er != nil && er != syscall.ENOENT {
		result = multierror.Append(result, fmt.Errorf("umount [%s] fail: %w", mountPath, er))
	}

	rmPath := l.getMountPath(sandBoxID)
	if er := os.RemoveAll(rmPath); er != nil {
		result = multierror.Append(result, fmt.Errorf("remove [%s] fail: %w", rmPath, er))
	}

	rmPath = filepath.Join("/run/vc/sbs", sandBoxID)
	if er := os.RemoveAll(rmPath); er != nil {
		result = multierror.Append(result, fmt.Errorf("remove [%s] fail: %w", rmPath, er))
	}

	cleanFn := func(id string) error {
		var (
			result *multierror.Error
		)

		cntr, er := l.client.LoadContainer(ctx, id)
		if er != nil {
			if !errdefs.IsNotFound(er) {
				result = multierror.Append(result, fmt.Errorf("LoadContainer [%s] fail: %w", id, er))
			}
		} else {
			if er := deleteContainer(ctx, cntr); er != nil {
				if !errdefs.IsNotFound(er) {
					result = multierror.Append(result, fmt.Errorf("deleteContainer [%s] fail: %w", id, er))
				}
			}
		}

		if er := netfile.Clean(ctx, id); er != nil {
			stepLog.Warnf("clean hostname file failed.%s", er)
		}

		if er := rootfs.CleanRootfs(ctx, id); er != nil {
			stepLog.Warnf("clean rootfs failed.%s", er)
		}

		if er := taskio.Clean(ctx, id); er != nil {
			result = multierror.Append(result, fmt.Errorf("clean up taskio [%s] fail: %w", rmPath, er))
		}
		return result.ErrorOrNil()
	}

	for id, _ := range info.All() {
		if er := cleanFn(id); er != nil {
			result = multierror.Append(result, fmt.Errorf("clean up [%s] fail: %w", id, er))
			stepLog.Warnf("clean up [%s] fail: %s", id, er)
		}
	}

	if er := cleanFn(sandBoxID); er != nil {
		result = multierror.Append(result, fmt.Errorf("clean up [%s] fail: %w", sandBoxID, er))
		stepLog.Warnf("clean up [%s] fail: %s", sandBoxID, er)
	}

	if er := result.ErrorOrNil(); er != nil {
		stepLog.Fatalf("cleanUp [%s] error: %s", constants.CubeboxID, er)
		return er
	}

	err = l.cubeboxManger.Delete(ctx, &cubes.DeleteOption{
		CubeboxID: sandBoxID,
	})
	if err != nil && err != utils.ErrorKeyNotFound {
		stepLog.Errorf("clean up deleteSandBoxInfo fail:%v", err)
		return err
	}
	l.advancePausedTombstoneEpochIfTracked(sandBoxID)
	return nil
}

func makeContainerConfigToSave(cfg *cubebox.ContainerConfig) *cubebox.ContainerConfig {
	ret := &cubebox.ContainerConfig{
		Name:        cfg.GetName(),
		Annotations: maps.Clone(cfg.GetAnnotations()),
		Image:       cfg.GetImage(),
		// Keep recreate-critical fields for Pause→Resume (sandbox_spec.json).
		Command:         append([]string{}, cfg.GetCommand()...),
		Args:            append([]string{}, cfg.GetArgs()...),
		WorkingDir:      cfg.GetWorkingDir(),
		Envs:            cfg.GetEnvs(),
		RLimit:          cfg.GetRLimit(),
		Probe:           cfg.GetProbe(),
		LivenessProbe:   cfg.GetLivenessProbe(),
		Lifecycle:       cfg.GetLifecycle(),
		SecurityContext: cfg.GetSecurityContext(),
		Resources: &cubebox.Resource{
			Cpu:      cfg.GetResources().GetCpu(),
			CpuLimit: cfg.GetResources().GetCpuLimit(),
			Mem:      cfg.GetResources().GetMem(),
			MemLimit: cfg.GetResources().GetMemLimit(),
		},
		VolumeMounts: cfg.GetVolumeMounts(),
		OciConfig:    cfg.GetOciConfig(),
	}
	if ret.Image.Annotations != nil {

		if _, ok := ret.Image.Annotations[constants.MasterAnnotationsImageUserName]; ok {
			ret.Image.Annotations[constants.MasterAnnotationsImageUserName] = "*"
		}
		if _, ok1 := ret.Image.Annotations[constants.MasterAnnotationsImagetoken]; ok1 {
			ret.Image.Annotations[constants.MasterAnnotationsImagetoken] = "*"
		}
	}
	if cfg.GetPrestop() != nil && cfg.GetPrestop().GetLifecyleHandler() != nil {
		handler := cfg.GetPrestop().GetLifecyleHandler()
		if httpGet := handler.GetHttpGet(); httpGet != nil {
			ret.Prestop = &cubebox.PreStop{}
			inPreStop, _ := protobuf.Marshal(cfg.GetPrestop())
			_ = protobuf.Unmarshal(inPreStop, ret.Prestop)
		}
	}
	if cfg.GetPoststop() != nil && cfg.GetPoststop().GetLifecyleHandler() != nil {
		handler := cfg.GetPoststop().GetLifecyleHandler()
		if httpGet := handler.GetHttpGet(); httpGet != nil {
			ret.Poststop = &cubebox.PostStop{}
			inPostStop, _ := protobuf.Marshal(cfg.GetPoststop())
			_ = protobuf.Unmarshal(inPostStop, ret.Poststop)
		}
	}
	if ret.Annotations == nil {
		ret.Annotations = make(map[string]string)
	}
	return ret
}

func cloneVolumesToSave(volumes []*cubebox.Volume) []*cubebox.Volume {
	if len(volumes) == 0 {
		return nil
	}
	cloned := make([]*cubebox.Volume, 0, len(volumes))
	for _, volume := range volumes {
		if volume == nil {
			continue
		}
		copied, ok := protobuf.Clone(volume).(*cubebox.Volume)
		if !ok {
			continue
		}
		cloned = append(cloned, copied)
	}
	return cloned
}

func (l *local) CubeboxStore() cubes.CubeboxAPI {
	return l.cubeboxManger
}

func (l *local) GetImageService() *cubeimages.CubeImageService {
	return l.criImage
}

func (l *local) GetSnapshotter(snapshotter string) (snapshots.Snapshotter, error) {
	sn := l.client.SnapshotService(snapshotter)
	if sn == nil {
		return nil, fmt.Errorf("snapshotter %s not found: %w", snapshotter, errdefs.ErrNotFound)
	}
	return sn, nil
}

func (l *local) IsCubeboxExists(ctx context.Context, sandBoxID string) (bool, error) {
	_, err := l.cubeboxManger.Get(ctx, sandBoxID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// InitHost resets runtime files, but the coordinator and its durable cleanup
// ownership outlive that reset. Never remove their journal directory. A pending
// same-node task may restore its journaled PAUSED row once safe cleanup finishes;
// this does not recreate a running VM or restore unrelated sandboxes.
func removeCubeboxRootKeepingRollback(root string) error {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "resume-rollbacks" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
