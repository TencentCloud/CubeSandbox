// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"gopkg.in/yaml.v3"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/tomlext"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	volpkg "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	volbinary "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/binary"
	volrpc "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/rpc"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/volumeplugin/grpctarget"
)

var cowLookPath = exec.LookPath
var initCowEngine = initCowEngineWithConfig

// StorageBackendCow is the canonical value of `storage_backend` for the
// cubecow (reflink-only copy-on-write) backend. cubelet refuses to boot
// when `storage_backend` is set to anything else under this build.
const StorageBackendCow = "cubecow"

// cowBackendReflink is the cubecow backend.kind Cubelet starts.
const cowBackendReflink = "reflink"

// defaultVolumePluginBaseDir is the fallback parent directory that
// plugin_volume Attach must mount volumes under when Config.VolumePluginBaseDir
// is not set in TOML.
const defaultVolumePluginBaseDir = "/data/cube-shared/volume"

// reflinkExt4InitCommands lists the external commands the **cubelet
// upper layers** need when they initialise an ext4 default-medium
// volume on top of a reflink-backed file. cubecow itself uses zero
// external commands (mkdir/open/FICLONE/statvfs are pure libc) — but
// `initExt4BlockDevice` in `cubecow_volume_manager.go` formats the
// reflink file as ext4 and mounts it, which under the hood pulls in
// `losetup` (auto-loop in mount(8)). Surface those commands here so a
// missing binary is reported at startup rather than at the first
// `CreateDefaultMediumVolume` call.
var reflinkExt4InitCommands = []string{
	"mkfs.ext4",
	"mount",
	"umount",
	"losetup",
}

type Config struct {
	RootPath string `toml:"root_path"`
	DataPath string `toml:"data_path"`

	DiskSize string `toml:"disksize"`

	WarningPercent int64 `toml:"warningPercent"`

	PoolDefaultFormatSizeList []string `toml:"pool_default_format_size_list"`

	BaseDiskUUID string `toml:"base_disk_uuid"`

	PoolSize int `toml:"pool_size"`

	PoolWorkers int `toml:"pool_worker_num"`

	FAdviseSize int `toml:"fadvise_size"`

	PoolType poolType `toml:"pool_type"`

	PoolTriggerIntervalInMs int `toml:"pool_trigger_interval_in_ms"`

	PoolTriggerBurst int `toml:"pool_trigger_burst"`

	DisableDiskCheck bool `toml:"disable_disk_check"`

	FreeBlocksThreshold int32 `toml:"free_blocks_threshold"`

	FreeInodesThreshold int32            `toml:"free_inodes_threshold"`
	ReconcileInterval   tomlext.Duration `toml:"reconcile_interval"`

	StorageBackend        string                       `toml:"storage_backend"`
	VMMWritableLayerCache map[string]disk.VMMCacheMode `toml:"vmm_writable_layer_cache"`
	Cow                   CowInlineConfig              `toml:"cow"`

	// CmdTimeout overrides the per-command timeout for utils.ExecVCtx
	// invocations in shell.go (cp / truncate / e2fsck / resize2fs /
	// mkfs.ext4 / mount / umount). Defaults to defaultCmdTimeout (30s)
	// when zero; this knob lets operators tune it without recompiling.
	CmdTimeout tomlext.Duration `toml:"cmd_timeout"`

	// VolumePlugins lists external volume plugin configurations.
	// Built-in plugins are registered in code and do not need entries here.
	//
	// Example:
	//   [[plugins."io.cubelet.internal.v1.storage".volume_plugins]]
	//     name        = "nfs"
	//     type        = "binary"
	//     binary_path = "/usr/local/bin/cube-volume-nfs"
	VolumePlugins []volpkg.PluginConfig `toml:"volume_plugins"`

	// VolumePluginBaseDir is the parent directory that every plugin_volume
	// Attach must mount its volume under. Cubelet passes this path to the
	// plugin (AttachRequest.VolumeBaseDir / --volume-base-dir) and rejects any
	// attach whose returned host_path is not located inside it. Defaults to
	// defaultVolumePluginBaseDir ("/data/cube-shared/volume") when empty.
	VolumePluginBaseDir string `toml:"volume_plugin_base_dir"`

	// VirtiofsThreadPoolSize sets worker threads per volume virtiofs request queue.
	// Zero (the default) processes requests serially.
	VirtiofsThreadPoolSize int `toml:"virtiofs_thread_pool_size"`

	// Volume virtiofs cache/writeback/readdirplus/xattr tuning. Defaults optimize
	// throughput while preserving snapshot-restore compatibility:
	// cache="auto" (1s dentry/attr cache + page cache), readdirplus=true,
	// writeback=false, xattr=false (linked with killpriv_v2). Set cache="none"
	// for strict real-time cross-sandbox consistency, writeback=true for
	// write-heavy single-writer volumes without memory-snapshot rollback over
	// externally mutated files, or xattr=true when workloads require extended
	// attributes (ACLs, file capabilities, SELinux labels).
	VirtiofsCache       string `toml:"virtiofs_cache"`
	VirtiofsWriteback   *bool  `toml:"virtiofs_writeback"`
	VirtiofsReaddirplus *bool  `toml:"virtiofs_readdirplus"`
	VirtiofsXattr       *bool  `toml:"virtiofs_xattr"`
}

// VirtiofsOptions holds the resolved virtiofs settings for volume devices.
type VirtiofsOptions struct {
	ThreadPoolSize int
	Cache          int
	CacheName      string
	Writeback      bool
	NoReaddirplus  bool
	Xattr          bool
}

func parseVirtiofsCache(mode string) (int, string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto":
		return constants.VirtiofsCacheAuto, "auto", nil
	case "always":
		return constants.VirtiofsCacheAlways, "always", nil
	case "none":
		return constants.VirtiofsCacheNone, "none", nil
	default:
		return 0, "", fmt.Errorf("invalid virtiofs_cache %q (want auto|always|none)", mode)
	}
}

// VirtiofsConfig returns the effective volume virtiofs options.
func VirtiofsConfig() VirtiofsOptions {
	opts := VirtiofsOptions{
		ThreadPoolSize: 0,
		Cache:          constants.VirtiofsCacheAuto,
		CacheName:      "auto",
		Writeback:      false,
		NoReaddirplus:  false,
		Xattr:          false,
	}
	if localStorage == nil || localStorage.config == nil {
		return opts
	}
	cfg := localStorage.config
	opts.ThreadPoolSize = cfg.VirtiofsThreadPoolSize
	if cache, name, err := parseVirtiofsCache(cfg.VirtiofsCache); err == nil {
		opts.Cache = cache
		opts.CacheName = name
	}
	if cfg.VirtiofsWriteback != nil {
		opts.Writeback = *cfg.VirtiofsWriteback
	}
	if cfg.VirtiofsReaddirplus != nil {
		opts.NoReaddirplus = !*cfg.VirtiofsReaddirplus
	}
	if cfg.VirtiofsXattr != nil {
		opts.Xattr = *cfg.VirtiofsXattr
	}
	return opts
}

// CowInlineConfig mirrors the cubecow `AppConfig` schema. Cubelet owns
// the cubecow init payload. Users may tune `[log]`; reflink `root_dir` is
// derived from `data_path`.
type CowInlineConfig struct {
	Log      CowLogConfig          `toml:"log"`
	Backend  CowBackendConfig      `toml:"-"`
	JFS      CowJFSUserConfig      `toml:"jfs"`
	Cubestor CowCubestorUserConfig `toml:"cubestor"`
	// LegacyS3 only detects a stale `[cow.s3]` block left by a pre-v1.0.0
	// config so startup can reject the removed backend explicitly.
	LegacyS3 LegacyCowS3Config `toml:"s3"`
}

// Parse once during plugin initialization. VMM policy is independent of the
// storage engine's configuration and is never included in its init payload.
func (c *Config) validateWritableLayerCache() error {
	for backend, value := range c.VMMWritableLayerCache {
		var allowed disk.VMMCacheMode
		switch backend {
		case cow.BackendXFS:
			allowed = disk.CacheWriteBehind
		case cow.BackendCubestor:
			allowed = disk.CacheDirect
		default:
			return fmt.Errorf("vmm_writable_layer_cache: unsupported backend %q", backend)
		}
		mode := disk.VMMCacheMode(strings.ToLower(strings.TrimSpace(string(value))))
		switch mode {
		case "buffered":
			mode = disk.CacheBuffered
		case allowed:
		default:
			return fmt.Errorf("vmm_writable_layer_cache.%s: expected buffered or %s, got %q", backend, allowed, value)
		}
		c.VMMWritableLayerCache[backend] = mode
	}
	return nil
}

// WritableLayerCacheFor returns the node policy for a resolved storage backend.
func WritableLayerCacheFor(backend string) disk.VMMCacheMode {
	if !localStorage.useCowStorage() {
		return disk.CacheBuffered
	}
	cfg := localStorage.config
	if len(cfg.VMMWritableLayerCache) == 0 {
		return disk.CacheBuffered
	}
	// Same routing as the CoW store, including the default XFS backend.
	backend, err := cow.NormalizeBackend(backend)
	if err != nil {
		return disk.CacheBuffered
	}
	if backend == cow.BackendCubestor && !cfg.Cow.Cubestor.Enable {
		return disk.CacheBuffered
	}
	return cfg.VMMWritableLayerCache[backend]
}

// LegacyCowS3Config detects the removed CubeS3lvol opt-in.
type LegacyCowS3Config struct {
	Enable bool `toml:"enable"`
}

// CowCubestorUserConfig configures the cubestord local-overlay backend over a
// shared POSIX directory. It is deliberately opt-in.
type CowCubestorUserConfig struct {
	Enable bool `toml:"enable"`
	// ConfigPath is the cubestor.conf consumed by both cubestord and
	// cubestorcli. It carries socket, local-dir and shared-dir, so Cubelet's
	// calls only name the operation and the object.
	ConfigPath       string `toml:"config_path"`
	CubestorCLIPath  string `toml:"cubestorcli_path"`
	SocketPath       string `toml:"socket_path"`
	LocalDir         string `toml:"local_dir"`
	SharedDir        string `toml:"shared_dir"`
	CommandTimeoutMS uint64 `toml:"command_timeout_ms"`
	// SyncTimeoutMS overrides the bound for `cubestorcli sync` alone, which
	// merges the local overlay into the shared image. Zero uses the 5 minute
	// default; a non-zero value replaces it (raising or lowering it) without
	// touching CommandTimeoutMS.
	SyncTimeoutMS uint64 `toml:"sync_timeout_ms"`
	// VerifyCRC enables per-page CRC32C checksums by passing --verify to
	// `cubestorcli create`. Defaults to false.
	VerifyCRC           bool   `toml:"verify_crc"`
	MemoryDeviceIdleTTL uint32 `toml:"memory_device_idle_ttl"`
	ImageDeviceIdleTTL  uint32 `toml:"image_device_idle_ttl"`
}

// CowJFSUserConfig is the operator-facing `[cow.jfs]` block. backend=jfs
// runs one cluster-wide reflink Store on a JuiceFS mount. All nodes share
// <mount_path>/<root>/{objects,snapshots,pause-snapshots}; Cube guarantees
// globally unique object names and serializes each object's lifecycle.
type CowJFSUserConfig struct {
	Enable    bool   `toml:"enable"`
	MountPath string `toml:"mount_path"`
	Root      string `toml:"root"`
	// CacheDir is the juicefs mount --cache-dir. A package counts as
	// uploaded, and so restorable on another node, once none of its blocks
	// is left in the writeback staging area under it.
	CacheDir string `toml:"cache_dir"`
}

type CowLogConfig struct {
	Level    *string `toml:"level"`
	Format   *string `toml:"format"`
	File     *string `toml:"file"`
	Rotation *string `toml:"rotation"`
}

// CowBackendConfig is filled in by cubelet at init time, never by the
// user, and shipped to cubecow as the `[backend]` block.
type CowBackendConfig struct {
	Kind    string `toml:"-"`
	Reflink CowReflinkBackendConfig
}

// CowReflinkBackendConfig is the `[backend.reflink]` payload.
// cubelet always derives `RootDir` from `data_path` so reflink files
// live on the same FICLONE-capable filesystem as the rest of
// cubelet's state.
type CowReflinkBackendConfig struct {
	RootDir     *string `toml:"-"`
	CloneMethod *string `toml:"-"`
}

func (c *Config) BuildCowInitJSON() ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("nil storage config")
	}
	return c.buildCowInitJSON(c.Cow.Backend)
}

func (c *Config) buildCowInitJSON(backend CowBackendConfig) ([]byte, error) {
	payload := map[string]any{}
	if logBlock := c.Cow.Log.toMap(); len(logBlock) > 0 {
		payload["log"] = logBlock
	}
	if backendBlock := backend.toMap(); len(backendBlock) > 0 {
		payload["backend"] = backendBlock
	}
	return json.Marshal(payload)
}

// PrepareCowInlineConfig stamps cubelet-owned defaults (currently the
// reflink backend kind and its `root_dir` derived from `data_path`)
// onto the config so BuildCowInitJSON has everything cubecow needs.
func (c *Config) PrepareCowInlineConfig() error {
	if c == nil {
		return fmt.Errorf("nil storage config")
	}
	c.Cow.Backend.Kind = cowBackendReflink
	autoDir := defaultReflinkAutoRootDir(c.DataPath)
	c.Cow.Backend.Reflink.RootDir = &autoDir
	return nil
}

// cowReflinkRootDir returns the effective reflink root_dir for this
// deployment so cleanup/diagnostics can act on the right directory.
func (c *Config) cowReflinkRootDir() (string, error) {
	if c == nil {
		return "", fmt.Errorf("nil storage config")
	}
	return defaultReflinkAutoRootDir(c.DataPath), nil
}

// defaultReflinkAutoRootDir is the cubecow reflink pool: <work>/xfs/objects.
func defaultReflinkAutoRootDir(dataPath string) string {
	work := stripStoragePluginDataDir(filepath.Clean(dataPath))
	if work == "" || work == "." {
		work = filepath.Join(constants.CubeConfigBasePath, "storage")
	}
	return filepath.Join(work, cow.BackendXFS, SnapshotObjectsDir)
}

func (c *Config) cowStartupCommands() []string {
	return append([]string{}, reflinkExt4InitCommands...)
}

func (c *Config) validateCowStartupDeps() error {
	cmds := c.cowStartupCommands()
	missing := make([]string, 0)
	for _, cmd := range cmds {
		if _, err := cowLookPath(cmd); err != nil {
			missing = append(missing, cmd)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf(
		"cubecow startup dependency check failed, missing commands in PATH: %s (required commands: %s)",
		strings.Join(missing, ", "),
		strings.Join(cmds, ", "),
	)
}

func initCowEngineWithConfig(cfg *Config) (*cubecow.Engine, string, error) {
	if cfg == nil {
		return nil, "", fmt.Errorf("nil storage config")
	}
	if err := cfg.PrepareCowInlineConfig(); err != nil {
		return nil, "", err
	}
	payload, err := cfg.BuildCowInitJSON()
	if err != nil {
		return nil, "", err
	}
	engine, err := cubecow.InitWithoutLoggingFromJSON(string(payload))
	return engine, "inline storage.cow reflink handle", err
}

func (c CowLogConfig) toMap() map[string]any {
	m := map[string]any{}
	setIfNotNil(m, "level", c.Level)
	setIfNotNil(m, "format", c.Format)
	setIfNotNil(m, "file", c.File)
	setIfNotNil(m, "rotation", c.Rotation)
	return m
}

func (c CowBackendConfig) toMap() map[string]any {
	m := map[string]any{}
	if c.Kind != "" {
		m["kind"] = c.Kind
	}
	if sub := c.Reflink.toMap(); len(sub) > 0 {
		m["reflink"] = sub
	}
	return m
}

func (c CowReflinkBackendConfig) toMap() map[string]any {
	m := map[string]any{}
	setIfNotNil(m, "root_dir", c.RootDir)
	setIfNotNil(m, "clone_method", c.CloneMethod)
	return m
}

func setIfNotNil[T any](dst map[string]any, key string, value *T) {
	if value != nil {
		dst[key] = *value
	}
}

func init() {
	registry.Register(&plugin.Registration{
		Type:   constants.InternalPlugin,
		ID:     constants.StorageID.ID(),
		Config: &Config{},
		Requires: []plugin.Type{
			constants.CubeStorePlugin,
			constants.CubeMetaStorePlugin,
		},
		InitFn: func(ic *plugin.InitContext) (interface{}, error) {

			localStorage.config = ic.Config.(*Config)
			if err := localStorage.config.validateWritableLayerCache(); err != nil {
				return nil, err
			}
			if localStorage.config.RootPath == "" {
				localStorage.config.RootPath = ic.Properties[plugins.PropertyStateDir]
			}
			if localStorage.config.DataPath == "" {
				localStorage.config.DataPath = localStorage.config.RootPath
			} else {
				localStorage.config.DataPath = filepath.Join(localStorage.config.DataPath,
					fmt.Sprintf("%v.%v", constants.InternalPlugin, constants.StorageID))
			}
			if localStorage.config.Cow.LegacyS3.Enable {
				return nil, fmt.Errorf(`storage config [cow.s3] enable = true: backend "s3" (CubeS3lvol) was removed in v1.0.0; use "cubestor" or "jfs" for cross-node workloads or "xfs" for single-node`)
			}
			if localStorage.config.PoolType == "" {
				localStorage.config.PoolType = cp_type
			}
			if localStorage.config.VolumePluginBaseDir == "" {
				localStorage.config.VolumePluginBaseDir = defaultVolumePluginBaseDir
			}
			if size := localStorage.config.VirtiofsThreadPoolSize; size < 0 {
				return nil, fmt.Errorf("virtiofs_thread_pool_size must be non-negative, got %d", size)
			}
			if _, _, err := parseVirtiofsCache(localStorage.config.VirtiofsCache); err != nil {
				return nil, err
			}
			if localStorage.config.CmdTimeout == 0 {
				localStorage.config.CmdTimeout = tomlext.FromStdTime(defaultCmdTimeout)
			}
			if tomlext.ToStdTime(localStorage.config.CmdTimeout) < 0 {
				return nil, fmt.Errorf("cmd_timeout must be non-negative, got %v",
					tomlext.ToStdTime(localStorage.config.CmdTimeout))
			}
			cmdTimeout = tomlext.ToStdTime(localStorage.config.CmdTimeout)
			if localStorage.config.StorageBackend != StorageBackendCow {
				checkPoolType(localStorage.config)
			}
			if localStorage.config.StorageBackend == StorageBackendCow {
				if err := localStorage.config.validateCowStartupDeps(); err != nil {
					CubeLog.Errorf("plugin %s cubecow dependency check fail:%v", constants.StorageID, err)
					return nil, err
				}
				eng, initSource, err := initCowEngine(localStorage.config)
				if err != nil {
					CubeLog.Errorf("plugin %s cubecow init fail:%v", constants.StorageID, err)
					return nil, err
				}
				localStorage.cowEngine = eng
				CubeLog.Infof("cubecow xfs handle initialized from %s", initSource)
			}

			cubeboxAPIObj, err := ic.GetByID(constants.CubeStorePlugin, constants.CubeboxID.ID())
			if err != nil {
				return nil, fmt.Errorf("get cubebox api client fail:%v", err)
			}
			localStorage.cubeboxAPI = cubeboxAPIObj.(cubes.CubeboxAPI)
			CubeLog.Debugf("%v init config:%+v",
				fmt.Sprintf("%v.%v", constants.InternalPlugin, constants.StorageID), localStorage.config)

			SetSnapshotCatalogRootsFor(cow.BackendXFS, catalogKindRoots(cow.BackendXFS)...)
			if localStorage.config.jfsConfigured() {
				SetSnapshotCatalogRootsFor(cow.BackendJFS, catalogKindRoots(cow.BackendJFS)...)
			}
			if localStorage.config.Cow.Cubestor.Enable {
				SetSnapshotCatalogRootsFor(cow.BackendCubestor, catalogKindRoots(cow.BackendCubestor)...)
				cubestor, err := newCubestorStore(localStorage.config)
				switch {
				case err == nil:
					localStorage.cubestorManager = cubestor
					CubeLog.Infof("cubestor storage initialized: socket=%s local=%s shared=%s",
						cubestor.socketPath, cubestor.localDir, cubestor.sharedDir)
				case errors.Is(err, ErrCubestorNotReady):
					// Enabling the backend is a two-step rollout: cubestor.conf
					// only appears once cubestor/init.sh and mount.sh have
					// run. Until then xfs/jfs must keep working, so this is a
					// warning rather than a boot failure. cubestor requests fail
					// with ErrCubestorNotReady; mounting restarts Cubelet.
					CubeLog.Warnf("cubestor storage enabled but not ready yet: %v", err)
				default:
					return nil, fmt.Errorf("initialize cubestor storage: %w", err)
				}
			}
			localStorage.initJFSCow(ic.Context)

			if err := localStorage.init(ic); err != nil {
				CubeLog.Errorf("plugin %s init fail:%v", constants.StorageID, err)
				return nil, err
			}

			// initialise external volume plugins declared in TOML
			if err := initVolumePlugins(ic.Context, localStorage.config); err != nil {
				CubeLog.Errorf("volume plugin init fail: %v", err)
				return nil, err
			}

			return localStorage, nil
		},
	})
}

func checkPoolType(c *Config) {
	if c.PoolType == cp_reflink_type {
		baseFormatFile := filepath.Join(c.DataPath, "base.raw")
		targetFile := filepath.Join(c.DataPath, "target.raw")
		defer func() {
			_ = os.RemoveAll(baseFormatFile)
			_ = os.RemoveAll(targetFile)
		}()
		if err := newExt4BaseRaw(baseFormatFile, c.BaseDiskUUID, 512000); err != nil {
			c.PoolType = cp_type
			return
		}

		if err := newExt4RawByReflinkCopy(baseFormatFile, targetFile, 0); err != nil {
			c.PoolType = cp_type
			return
		}
	}
}

// collectLiveSandboxIDs returns the IDs of all sandboxes with persisted
// StorageInfo. It must not use the in-memory cubebox store: storage init runs
// before that store is recovered, so its list is still empty here. StorageInfo
// is deleted only after destroy has detached the plugin volumes, so every
// sandbox listed here may still own a holder.
func collectLiveSandboxIDs() (map[string]struct{}, error) {
	all, err := localStorage.readAllFileInfo()
	if err != nil {
		return nil, fmt.Errorf("readAllFileInfo: %w", err)
	}
	live := make(map[string]struct{}, len(all))
	for k := range all {
		if k == stubKeyName {
			continue
		}
		live[k] = struct{}{}
	}
	return live, nil
}

const extraVolumePluginsFileEnv = "CUBE_EXTRA_VOLUME_PLUGINS_FILE"

var validExtraVolumePluginName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type extraVolumePluginSpec struct {
	Name       string            `yaml:"name"`
	Type       volpkg.PluginType `yaml:"type"`
	BinaryPath string            `yaml:"binary_path"`
	SocketPath string            `yaml:"socket_path"`
}

type extraVolumePluginsFile struct {
	VolumePlugins []extraVolumePluginSpec `yaml:"volume_plugins"`
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func loadExtraVolumePlugins(path string) ([]volpkg.PluginConfig, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s (%q): %w", extraVolumePluginsFileEnv, path, err)
	}
	defer f.Close()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)

	var doc extraVolumePluginsFile
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("decode %s (%q): %w", extraVolumePluginsFileEnv, path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("decode %s (%q): multiple YAML documents are not supported", extraVolumePluginsFileEnv, path)
		}
		return nil, fmt.Errorf("decode %s (%q): %w", extraVolumePluginsFileEnv, path, err)
	}

	out := make([]volpkg.PluginConfig, 0, len(doc.VolumePlugins))
	for i, pc := range doc.VolumePlugins {
		if pc.Name == "" || !validExtraVolumePluginName.MatchString(pc.Name) {
			return nil, fmt.Errorf("extra volume plugin[%d]: invalid name %q (must match [A-Za-z0-9_-]+)", i, pc.Name)
		}
		if pc.BinaryPath != "" && pc.SocketPath != "" {
			return nil, fmt.Errorf("extra volume plugin %q: binary_path and socket_path are mutually exclusive", pc.Name)
		}
		switch pc.Type {
		case volpkg.PluginTypeBinary:
			if strings.TrimSpace(pc.BinaryPath) == "" || pc.BinaryPath != strings.TrimSpace(pc.BinaryPath) || hasControlChar(pc.BinaryPath) {
				return nil, fmt.Errorf("extra volume plugin %q: binary_path must be a non-empty string without control characters or surrounding whitespace", pc.Name)
			}
		case volpkg.PluginTypeRPC:
			if strings.TrimSpace(pc.SocketPath) == "" || pc.SocketPath != strings.TrimSpace(pc.SocketPath) || hasControlChar(pc.SocketPath) {
				return nil, fmt.Errorf("extra volume plugin %q: socket_path must be a non-empty string without control characters or surrounding whitespace", pc.Name)
			}
			target := grpctarget.Normalize(pc.SocketPath)
			_, host := grpctarget.ParseListen(target)
			if host == "" || strings.HasSuffix(target, "://") {
				return nil, fmt.Errorf("extra volume plugin %q: invalid socket_path %q", pc.Name, pc.SocketPath)
			}
		case volpkg.PluginTypeBuiltin:
			return nil, fmt.Errorf("extra volume plugin %q: type %q is not allowed in %s", pc.Name, pc.Type, extraVolumePluginsFileEnv)
		default:
			return nil, fmt.Errorf("extra volume plugin %q: unknown type %q (want binary|rpc)", pc.Name, pc.Type)
		}
		out = append(out, volpkg.PluginConfig{
			Name:       pc.Name,
			Type:       pc.Type,
			BinaryPath: pc.BinaryPath,
			SocketPath: pc.SocketPath,
		})
	}

	return out, nil
}

func mergeVolumePluginConfigs(base, extra []volpkg.PluginConfig) ([]volpkg.PluginConfig, error) {
	all := make([]volpkg.PluginConfig, 0, len(base)+len(extra))
	all = append(all, base...)
	all = append(all, extra...)

	seen := make(map[string]volpkg.PluginType, len(all))
	for _, pc := range all {
		if pc.Name == "" {
			return nil, fmt.Errorf("volume_plugins entry has empty name")
		}
		if prev, dup := seen[pc.Name]; dup {
			return nil, fmt.Errorf(
				"volume plugin %q: duplicate driver name (already declared as type %q); "+
					"each plugin must have a unique name because the SDK selects plugins by driver only",
				pc.Name, prev,
			)
		}
		switch pc.Type {
		case volpkg.PluginTypeBuiltin, volpkg.PluginTypeBinary, volpkg.PluginTypeRPC:
		default:
			return nil, fmt.Errorf("volume plugin %q: unknown type %q (want builtin|binary|rpc)", pc.Name, pc.Type)
		}
		seen[pc.Name] = pc.Type
	}
	return all, nil
}

// initVolumePlugins registers binary and RPC plugins declared in TOML config
// and any extra YAML file referenced by CUBE_EXTRA_VOLUME_PLUGINS_FILE,
// attaches the persistent RefCountStore from localStorage to the global Manager,
// runs a recovery pass to reconcile ref-counts against live sandboxes, and
// then calls InitAll so every registered plugin receives its PluginConfig.
func initVolumePlugins(ctx context.Context, cfg *Config) error {
	extra, err := loadExtraVolumePlugins(os.Getenv(extraVolumePluginsFileEnv))
	if err != nil {
		return err
	}
	plugins, err := mergeVolumePluginConfigs(cfg.VolumePlugins, extra)
	if err != nil {
		return err
	}

	mgr := volpkg.Global()
	cfgByName := make(map[string]volpkg.PluginConfig, len(plugins))

	for _, pc := range plugins {
		cfgByName[pc.Name] = pc
		switch pc.Type {
		case volpkg.PluginTypeBuiltin:
			continue
		case volpkg.PluginTypeBinary:
			mgr.Register(volbinary.New(pc.Name))
		case volpkg.PluginTypeRPC:
			mgr.Register(volrpc.New(pc.Name))
		}
	}

	if localStorage.rcStore != nil {
		mgr.SetRefCountStore(localStorage.rcStore)

		liveIDs, err := collectLiveSandboxIDs()
		if err != nil {
			CubeLog.Warnf("[plugin_volume] refcount recovery: collect live sandboxes: %v", err)
		} else {
			res, err := localStorage.rcStore.RecoverRefCounts(liveIDs)
			if err != nil {
				CubeLog.Warnf("[plugin_volume] refcount recovery: %v", err)
			} else {
				CubeLog.Infof("[plugin_volume] refcount recovery: scanned=%d stale_removed=%d records_deleted=%d",
					res.RecordsScanned, res.StaleRefsRemoved, res.RecordsDeleted)
			}
		}
	}

	if err := mgr.InitAll(ctx, cfgByName); err != nil {
		return err
	}
	for _, pc := range plugins {
		switch pc.Type {
		case volpkg.PluginTypeBuiltin:
			continue
		case volpkg.PluginTypeBinary:
			CubeLog.Infof("[plugin_volume] initialized binary plugin %q at %s", pc.Name, pc.BinaryPath)
		case volpkg.PluginTypeRPC:
			CubeLog.Infof("[plugin_volume] initialized rpc plugin %q at %s", pc.Name, pc.SocketPath)
		}
	}
	return nil
}
