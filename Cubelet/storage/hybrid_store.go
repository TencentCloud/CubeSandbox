// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const (
	defaultCubestorCLIPath    = "cubestorcli"
	defaultCubestorSocketPath = "/run/cubestor/cubestord.ctl"
	// defaultCubestorTimeout bounds a single cubestorcli call. Metadata
	// operations (create/clone/attach/info) are local and finish in
	// milliseconds, so a tight bound surfaces a wedged cubestord quickly.
	defaultCubestorTimeout = 30 * time.Second
	// defaultCubestorSyncTimeout bounds merges into the shared image. `sync`
	// copies the local overlay's written pages into JuiceFS and waits for the
	// object store to accept them, which scales with the volume's dirty data and
	// the object-storage bandwidth -- minutes, not seconds. Sharing the 30s
	// default would abort healthy publishes and leave remote_status stuck.
	defaultCubestorSyncTimeout = 5 * time.Minute

	cubestorCLIErrorVersion = 1

	cubestorErrVolumeNotFound      = "VOLUME_NOT_FOUND"
	cubestorErrSourceNotFound      = "SOURCE_NOT_FOUND"
	cubestorErrVolumeAlreadyExists = "VOLUME_ALREADY_EXISTS"
	cubestorErrVolumeBusy          = "VOLUME_BUSY"
	cubestorErrVolumeMapped        = "VOLUME_MAPPED"
	cubestorErrVolumeAlreadySynced = "VOLUME_ALREADY_SYNCED"
	cubestorErrVolumeCorrupt       = "VOLUME_CORRUPT"
	cubestorErrDeviceNotAttached   = "DEVICE_NOT_ATTACHED"
	cubestorErrBusy                = "BUSY"
	cubestorErrUnsupported         = "UNSUPPORTED"
	cubestorErrIOError             = "IO_ERROR"
)

var (
	ErrCubestorNotConfigured = errors.New("cubestor storage is not configured")
	// ErrCubestorNotReady means the backend is enabled but its data plane is not
	// up yet: cubestor.conf is missing because cubestor/init.sh and
	// mount.sh have not run on this node. Enabling the backend in config.toml
	// must not keep Cubelet from booting -- xfs/jfs requests have to keep
	// working, and cubestor requests fail with this sentinel until the mount
	// lands and Cubelet is restarted.
	ErrCubestorNotReady = errors.New("cubestor storage is not ready; run cubestor/init.sh then mount.sh and restart Cubelet")
	// ErrCubestorBusy indicates a cubestor volume or device is currently busy
	// or mapped to a block device (VOLUME_BUSY, VOLUME_MAPPED, or BUSY).
	ErrCubestorBusy = errors.New("cubestor volume is busy")
	// errCubestorPublishBusy means the object cannot be merged into the shared
	// image right now because an export still holds its overlay lock. It is not
	// a failure: the publisher retries while remote_status stays in progress.
	errCubestorPublishBusy = errors.New("cubestor object is busy")
	// errCubestorInfoIncomplete marks `info` output whose header fields are not
	// yet populated (missing or zero virtual_size) during concurrent import.
	errCubestorInfoIncomplete = errors.New("incomplete cubestor info")
)

// cubestorCLIError represents the structured JSON error object written to
// stderr by `cubestorcli --error-format=json`.
type cubestorCLIError struct {
	Version int    `json:"version"`
	Code    string `json:"code"`
	Command string `json:"command,omitempty"`
	Message string `json:"message"`

	args  []string
	cause error
}

func (e *cubestorCLIError) Error() string {
	message := strings.TrimSpace(e.Message)
	if message == "" {
		return fmt.Sprintf("cubestorcli %s: [%s] %v", strings.Join(e.args, " "), e.Code, e.cause)
	}
	return fmt.Sprintf("cubestorcli %s: [%s] %s: %v", strings.Join(e.args, " "), e.Code, message, e.cause)
}

func (e *cubestorCLIError) Unwrap() error {
	return e.cause
}

func (e *cubestorCLIError) Is(target error) bool {
	if target == ErrCubestorBusy {
		return e.Code == cubestorErrVolumeBusy ||
			e.Code == cubestorErrVolumeMapped ||
			e.Code == cubestorErrBusy
	}
	return false
}

func parseCubestorCLIError(raw []byte, expectedCommand string) (*cubestorCLIError, bool) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.ContainsRune(trimmed, '\n') {
		return nil, false
	}
	var parsed cubestorCLIError
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, false
	}
	if parsed.Version != cubestorCLIErrorVersion || parsed.Code == "" {
		return nil, false
	}
	if parsed.Command != "" && expectedCommand != "" && parsed.Command != expectedCommand {
		return nil, false
	}
	return &parsed, true
}

func isCubestorProcessSignaled(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() < 0
}

func isCubestorErrorCode(err error, codes ...string) bool {
	var cliErr *cubestorCLIError
	if !errors.As(err, &cliErr) {
		return false
	}
	for _, code := range codes {
		if cliErr.Code == code {
			return true
		}
	}
	return false
}

type cubestorCommandRunner func(context.Context, string, ...string) ([]byte, error)

// HybridStore adapts cubestor's persistent local overlay to Cube's CoW Store
// contract. cubestor owns the on-disk format and kernel block device lifecycle
// (selected via cubestor.conf); Cube stores only stable export names and
// resolves transient /dev/... block device paths on demand.
//
// Locking: there is deliberately no store-wide lock around the cubestorcli
// invocations. create/clone are subprocess calls whose duration grows with the
// volume size (and on JuiceFS they used to grow with the page-map entry count),
// so a single mutex serialized every concurrent sandbox creation and made
// template start scale linearly worse with concurrency. Instead:
//
//   - devMu guards ownedDevice, unattached, and bindings; every critical section is a map read or write.
//   - nameLocks serializes the attach/detach lifecycle of ONE object, which is
//     what actually needs ordering: two attaches for the same export would
//     otherwise race on the same image. Unrelated objects run in parallel.
//
// Device allocation itself needs no lock here: cubestorcli / cubestord
// arbitrate slot assignment on attach.
type HybridStore struct {
	cubestorCLIPath string
	configPath      string
	socketPath      string
	listenEndpoint  string
	controlSocket   string
	localDir        string
	sharedDir       string
	timeout         time.Duration
	// syncTimeout bounds `sync` (the merge into the shared image) separately
	// from timeout: publishing copies dirty pages to object storage and takes
	// minutes, while metadata commands must fail fast.
	syncTimeout time.Duration
	verifyCRC   bool
	run         cubestorCommandRunner

	memory *memoryDevices

	imagePinMu      sync.Mutex
	imagePins       map[string]imagePin
	imagePinsClosed bool
	imageOpenFn     func(string) (*os.File, error)

	devMu         sync.Mutex
	devEpoch      uint64
	ownedDevice   map[string]string
	unattached    map[string]bool // Objects created here and not yet attached; guarded by devMu.
	nameLocks     keyedMutex
	prepareLocks  keyedMutex
	restoreLocks  keyedMutex
	bindings      map[string]cubestorDeviceIdentity
	bindingEpoch  map[string]uint64
	readDevice    func(string) (cubestorDeviceIdentity, error)
	discovery     singleflight.Group
	publisherOnce sync.Once
	publisher     *cubestorPublisher
}

type cubestorDiscoveryResult struct {
	devices map[string]string
	epoch   uint64
}

// keyedMutex serializes mutations per key (one CoW object name), while
// permitting shared readers of immutable template memory. The entry is dropped when its last holder releases, so a
// long-lived Cubelet does not accumulate one mutex per volume ever seen.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedMutexEntry
}

type keyedMutexEntry struct {
	mu   sync.RWMutex
	refs int
}

// lock acquires the mutex for name and returns its release function.
func (k *keyedMutex) lock(name string) func()  { return k.acquire(name, false) }
func (k *keyedMutex) rlock(name string) func() { return k.acquire(name, true) }

func (k *keyedMutex) acquire(name string, shared bool) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedMutexEntry)
	}
	entry := k.locks[name]
	if entry == nil {
		entry = &keyedMutexEntry{}
		k.locks[name] = entry
	}
	entry.refs++
	k.mu.Unlock()

	if shared {
		entry.mu.RLock()
	} else {
		entry.mu.Lock()
	}
	return func() {
		if shared {
			entry.mu.RUnlock()
		} else {
			entry.mu.Unlock()
		}
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.locks, name)
		}
		k.mu.Unlock()
	}
}

var _ cow.Store = (*HybridStore)(nil)

// CubestorConfigured reports whether this node has the cubestor backend enabled.
func CubestorConfigured() bool {
	if localStorage == nil {
		return false
	}
	if localStorage.cubestorManager != nil {
		return true
	}
	return localStorage.config != nil && localStorage.config.Cow.Cubestor.Enable
}

func newCubestorStore(cfg *Config) (*HybridStore, error) {
	if cfg == nil || !cfg.Cow.Cubestor.Enable {
		return nil, ErrCubestorNotConfigured
	}
	h := cfg.Cow.Cubestor
	cubestorCLIPath := strings.TrimSpace(h.CubestorCLIPath)
	if cubestorCLIPath == "" {
		cubestorCLIPath = defaultCubestorCLIPath
	}
	resolved, err := exec.LookPath(cubestorCLIPath)
	if err != nil {
		return nil, fmt.Errorf("find cubestorcli %q: %w", cubestorCLIPath, err)
	}
	configPath := strings.TrimSpace(h.ConfigPath)
	var parsedCfg cubestorConfig
	if configPath != "" {
		parsed, parseErr := parseCubestorConfig(os.ReadFile, configPath)
		if parseErr != nil {
			// A missing file is the normal pre-mount state: cubestor.conf is
			// generated by cubestor/mount.sh when cubestord starts. Report
			// it as not-ready so Cubelet still boots and other backends keep
			// serving. Any other read error is a real misconfiguration.
			if errors.Is(parseErr, fs.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s", ErrCubestorNotReady, configPath)
			}
			return nil, fmt.Errorf("cubestor config %q: %w", configPath, parseErr)
		}
		parsedCfg = parsed
		if parsedCfg.listenEndpoint() == "" && parsedCfg.controlEndpoint() == "" {
			return nil, fmt.Errorf("cubestor config %q: missing [frontend] listen and [common] control-socket", configPath)
		}
	}
	// When cubestor.conf is configured, it is the single source of truth for
	// the frontend endpoint (NBD Unix socket, NBD TCP listen, or NVMe/TCP
	// listen), overriding any legacy socket_path in Cubelet's config.toml.
	socketPath := strings.TrimSpace(h.SocketPath)
	if configPath != "" {
		socketPath = parsedCfg.frontendEndpoint()
	}
	if socketPath == "" {
		socketPath = defaultCubestorSocketPath
	}
	if strings.HasPrefix(socketPath, "/") {
		socketPath = filepath.Clean(socketPath)
	}
	localDir := strings.TrimSpace(h.LocalDir)
	if localDir == "" && parsedCfg.LocalDir != "" {
		localDir = parsedCfg.LocalDir
	}
	if localDir == "" {
		localDir = filepath.Join(stripStoragePluginDataDir(cfg.DataPath), cow.BackendCubestor, "local")
	}
	sharedDir := strings.TrimSpace(h.SharedDir)
	if sharedDir == "" && parsedCfg.SharedDir != "" {
		sharedDir = parsedCfg.SharedDir
	}
	if sharedDir == "" {
		sharedDir = filepath.Join(stripStoragePluginDataDir(cfg.DataPath), cow.BackendCubestor, "share")
	}
	dirsToCreate := []string{localDir}
	if !parsedCfg.HasSharedPlugin {
		if err := checkJFSMount(sharedDir); err != nil {
			return nil, fmt.Errorf("cubestor shared storage is not mounted: %w", err)
		}
		dirsToCreate = append(dirsToCreate, sharedDir)
	}
	for _, dir := range dirsToCreate {
		if err := os.MkdirAll(filepath.Clean(dir), 0o755); err != nil {
			return nil, fmt.Errorf("create cubestor directory %s: %w", dir, err)
		}
	}
	timeout := defaultCubestorTimeout
	if h.CommandTimeoutMS > 0 {
		timeout = time.Duration(h.CommandTimeoutMS) * time.Millisecond
	}
	syncTimeout := defaultCubestorSyncTimeout
	if h.SyncTimeoutMS > 0 {
		syncTimeout = time.Duration(h.SyncTimeoutMS) * time.Millisecond
	}
	store := &HybridStore{
		cubestorCLIPath: resolved,
		configPath:      configPath,
		socketPath:      socketPath,
		listenEndpoint:  parsedCfg.listenEndpoint(),
		controlSocket:   parsedCfg.controlEndpoint(),
		localDir:        filepath.Clean(localDir),
		sharedDir:       filepath.Clean(sharedDir),
		timeout:         timeout,
		syncTimeout:     syncTimeout,
		verifyCRC:       h.VerifyCRC,
		run:             runCubestorCommand,
		ownedDevice:     make(map[string]string),
		unattached:      make(map[string]bool),
		bindings:        make(map[string]cubestorDeviceIdentity),
		bindingEpoch:    make(map[string]uint64),
		imagePins:       make(map[string]imagePin),
	}
	store.publisher = newCubestorPublisher(store)
	return store, nil
}

func runCubestorCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stderr.Bytes(), err
	}
	return stdout.Bytes(), nil
}

func (s *HybridStore) Name() string {
	return cow.NameCubestor
}

// commandTimeout picks the bound for one cubestorcli invocation. `sync` merges
// the local overlay into the shared image and is bounded by syncTimeout; every
// other verb is a local metadata operation bounded by timeout.
func (s *HybridStore) commandTimeout(args []string) time.Duration {
	if len(args) > 0 && (args[0] == "sync" || args[0] == "import") {
		return s.syncTimeout
	}
	return s.timeout
}

func (s *HybridStore) command(ctx context.Context, args ...string) ([]byte, error) {
	if s == nil || s.run == nil {
		return nil, ErrCubestorNotReady
	}
	runCtx := ctx
	cancel := func() {}
	if limit := s.commandTimeout(args); limit > 0 {
		runCtx, cancel = context.WithTimeout(ctx, limit)
	}
	defer cancel()
	// cubestorcli and cubestord share one config file: it carries the socket
	// path, local-dir and shared-dir, so every subcommand below only passes
	// the operation and the object name. Cubelet consumes results
	// programmatically, so success notices are suppressed: --quiet keeps the
	// daemon log free of "cloned x -> y" style lines that nobody reads and that
	// used to be parsed here by accident. Commands whose stdout IS the result
	// (info/list/devices/attach/check/diff) are unaffected by the flag.
	// --error-format=json emits a stable single-line JSON error on stderr.
	full := append([]string{"--quiet", "--error-format=json"}, args...)
	if s.configPath != "" {
		full = append([]string{"-c", s.configPath}, full...)
	}
	out, err := s.run(runCtx, s.cubestorCLIPath, full...)
	if err != nil {
		if runCtx.Err() == nil && !isCubestorProcessSignaled(err) {
			var cmdName string
			if len(args) > 0 {
				cmdName = args[0]
			}
			if cliErr, ok := parseCubestorCLIError(out, cmdName); ok {
				cliErr.args = full
				cliErr.cause = err
				return out, cliErr
			}
		}
		message := strings.TrimSpace(string(out))
		if message == "" {
			return out, fmt.Errorf("cubestorcli %s: %w", strings.Join(full, " "), err)
		}
		return out, fmt.Errorf("cubestorcli %s: %s: %w", strings.Join(full, " "), message, err)
	}
	return out, nil
}

func validateCubestorName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid empty cubestor object name")
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return fmt.Errorf("invalid cubestor object name %q", name)
	}
	return nil
}

func validateCubestorKind(kind string) error {
	switch kind {
	case cowKindVolume, cowKindSnapshot:
		return nil
	default:
		return fmt.Errorf("unsupported cubestor object kind %q", kind)
	}
}

// Cubestor volume types passed to `cubestorcli create/clone/import --type`.
// cubestorcli maps these to reclaim priorities 0 / 10 / 20 / 30 / 40, where
// higher values are evicted later by cubestord level-2 reclaim.
const (
	CubestorVolumeTypeTemporary  = "temporary"
	CubestorVolumeTypeSnapshot   = "snapshot"
	CubestorVolumeTypeCheckpoint = "checkpoint"
	CubestorVolumeTypeTemplate   = "template"
	CubestorVolumeTypeImage      = "image"
)

type cubestorVolumeTypeKey struct{}

// WithCubestorVolumeType attaches a Cubestor volume type to ctx so shared
// storage helpers (such as CreateMemoryVolumeFor and CommitMemoryFromBaseFor)
// can propagate `--type` without widening the cow.Store interface.
func WithCubestorVolumeType(ctx context.Context, volumeType string) context.Context {
	return context.WithValue(ctx, cubestorVolumeTypeKey{}, strings.TrimSpace(volumeType))
}

// CubestorVolumeTypeFromContext returns the Cubestor volume type attached to
// ctx and reports whether a volume type was explicitly set.
func CubestorVolumeTypeFromContext(ctx context.Context) (string, bool) {
	if ctx != nil {
		if v, ok := ctx.Value(cubestorVolumeTypeKey{}).(string); ok && v != "" {
			return v, true
		}
	}
	return "", false
}

func cubestorVolumeTypeFromContext(ctx context.Context, fallback string) string {
	if v, ok := CubestorVolumeTypeFromContext(ctx); ok {
		return v
	}
	return fallback
}

func (s *HybridStore) createWithType(ctx context.Context, name string, sizeBytes uint64, kind, volumeType string) (*cowVolume, error) {
	if err := validateCubestorName(name); err != nil {
		return nil, err
	}
	if err := validateCubestorKind(kind); err != nil {
		return nil, err
	}
	if sizeBytes == 0 {
		return nil, fmt.Errorf("cubestor object %s size must be positive", name)
	}
	if sizeBytes > ^uint64(0)-(4096-1) {
		return nil, fmt.Errorf("cubestor object %s size overflows block alignment", name)
	}
	sizeBytes = (sizeBytes + 4095) &^ uint64(4095)
	// Hold the per-name lock across create + attach so concurrent creators of
	// the same name serialize cleanly. Check local XFS first to fail fast on
	// local/orphan collisions without touching JuiceFS; shared-dir collisions
	// are rejected atomically by cubestorcli create (O_CREAT|O_EXCL).
	unlock := s.nameLocks.lock(name)
	defer unlock()
	if _, err := os.Stat(filepath.Join(s.localDir, name)); err == nil {
		return nil, fmt.Errorf("%w: name=%s kind=%s", ErrCowObjectAlreadyExists, name, kind)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat cubestor object %s: %w", name, err)
	}
	volumeType = strings.TrimSpace(volumeType)
	if volumeType == "" {
		volumeType = CubestorVolumeTypeTemporary
	}
	createArgs := []string{
		"create",
		"--size", strconv.FormatUint(sizeBytes, 10),
		"--name", name,
		"--type", volumeType,
	}
	if s.verifyCRC {
		createArgs = append(createArgs, "--verify")
	}
	if _, err := s.command(ctx, createArgs...); err != nil {
		if isCubestorErrorCode(err, cubestorErrVolumeAlreadyExists) {
			return nil, fmt.Errorf("%w: name=%s kind=%s", ErrCowObjectAlreadyExists, name, kind)
		}
		return nil, err
	}
	dev, err := s.attachLocked(ctx, name)
	if err != nil {
		cleanupErr := s.deleteLocked(context.Background(), name)
		return nil, errors.Join(err, cleanupErr)
	}
	return newCowVolumeWithSize(name, kind, 0, dev, sizeBytes), nil
}

// ImportVolume imports a regular file (such as an XFS/JFS reflink rootfs or
// memory snapshot) directly into a published Cubestor volume via
// `cubestorcli import`. Zero pages are skipped automatically and the resulting
// shared + local images are marked FULL and SYNCED without attaching a block
// device.
func (s *HybridStore) ImportVolume(ctx context.Context, srcPath, name, volumeType string) error {
	srcPath = strings.TrimSpace(srcPath)
	if srcPath == "" {
		return errors.New("cubestor import source path is required")
	}
	if err := validateCubestorName(name); err != nil {
		return err
	}
	volumeType = strings.TrimSpace(volumeType)
	if volumeType == "" {
		volumeType = CubestorVolumeTypeTemporary
	}
	unlock := s.nameLocks.lock(name)
	defer unlock()
	importArgs := []string{"import", "--file", srcPath, "--name", name, "--type", volumeType}
	if s.verifyCRC {
		importArgs = append(importArgs, "--verify")
	}
	if s.configPath == "" {
		importArgs = append(importArgs, "--dir", s.sharedDir, "--local-dir", s.localDir)
	}
	if _, err := s.command(ctx, importArgs...); err != nil {
		if isCubestorErrorCode(err, cubestorErrVolumeAlreadyExists) {
			return fmt.Errorf("%w: name=%s kind=%s", ErrCowObjectAlreadyExists, name, cowKindVolume)
		}
		return err
	}
	return nil
}

// cubestorImmutableCloneSource reports whether name is a committed read-only
// template or snapshot image. Committed images have no active writer, so
// cloning from them does not need an NBD device lookup or pre-clone flush.
func cubestorImmutableCloneSource(name string) bool {
	if !strings.HasPrefix(name, "tpl-") || strings.HasSuffix(name, "-build-rootfs") {
		return false
	}
	return strings.HasSuffix(name, "-rootfs") || strings.HasSuffix(name, "-memory")
}

// ensureImmutableSource materializes a missing local overlay for an immutable
// clone source under a dedicated per-source prepare lock so concurrent cold
// callers queue on prepareLocks rather than as writers on nameLocks (which
// would block readers on Go's writer-preferring sync.RWMutex).
// Lock order: prepareLocks(source) -> nameLocks(source); no caller holding
// nameLocks may acquire prepareLocks.
func (s *HybridStore) ensureImmutableSource(ctx context.Context, source string) error {
	local := filepath.Join(s.localDir, source)
	if _, err := os.Stat(local); !errors.Is(err, os.ErrNotExist) {
		return err
	}

	unlockPrepare := s.prepareLocks.lock(source)
	defer unlockPrepare()

	// Exit before acquiring nameLocks.lock(source) if an earlier waiter
	// already materialized the local source.
	if _, err := os.Stat(local); !errors.Is(err, os.ErrNotExist) {
		return err
	}

	unlockSource := s.nameLocks.lock(source)
	defer unlockSource()

	if _, err := os.Stat(local); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.prepareLocked(ctx, source, true); err != nil {
		return fmt.Errorf("materialize cubestor source %s: %w", source, err)
	}
	return nil
}

func (s *HybridStore) cloneWithOptions(ctx context.Context, source, destination, kind string, follow, readOnly bool, volumeType string) (*cowVolume, error) {
	if err := validateCubestorName(source); err != nil {
		return nil, err
	}
	if err := validateCubestorName(destination); err != nil {
		return nil, err
	}
	if err := validateCubestorKind(kind); err != nil {
		return nil, err
	}
	// Completed template images and snapshot packages are immutable: materialize
	// a missing local side under prepareLocks first so concurrent cold callers
	// do not serialize their clones on an exclusive source lock, then clone
	// through a shared source lock paired with the destination lock.
	immutableSource := cubestorImmutableCloneSource(source)
	localSource := filepath.Join(s.localDir, source)
	sharedSource := immutableSource && source != destination
	if sharedSource {
		if err := s.ensureImmutableSource(ctx, source); err != nil {
			if isCubestorObjectMissing(err) {
				return nil, &CowObjectMissingError{VolumeName: source, Kind: kind, Cause: err}
			}
			return nil, err
		}
	}
	lockPair := func(shared bool) func() {
		lockName := func(name string) func() {
			if shared && name == source {
				return s.nameLocks.rlock(name)
			}
			return s.nameLocks.lock(name)
		}
		// Acquire both names in lexical order, regardless of reader/writer mode.
		first, second := source, destination
		if first > second {
			first, second = second, first
		}
		unlockFirst := lockName(first)
		var unlockSecond func()
		if second != first {
			unlockSecond = lockName(second)
		}
		return func() {
			if unlockSecond != nil {
				unlockSecond()
			}
			unlockFirst()
		}
	}
	unlock := lockPair(sharedSource)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	if _, err := os.Stat(localSource); err != nil {
		if sharedSource && errors.Is(err, os.ErrNotExist) {
			// Level-2 reclaim (or a concurrent delete) may have removed the
			// local parent between the optimistic stat and acquiring the read
			// lock. Drop both locks and reacquire exclusively before calling
			// prepare; if the shared baseline was also deleted, prepare will
			// report VOLUME_NOT_FOUND.
			unlock()
			unlock = nil
			sharedSource = false
			unlock = lockPair(false)
			_, err = os.Stat(localSource)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if prepErr := s.prepareLocked(ctx, source, immutableSource); prepErr != nil {
					if isCubestorObjectMissing(prepErr) {
						return nil, &CowObjectMissingError{VolumeName: source, Kind: kind, Cause: prepErr}
					}
					return nil, fmt.Errorf("materialize cubestor source %s: %w", source, prepErr)
				}
			} else {
				return nil, err
			}
		}
	}
	if !immutableSource {
		device, err := s.findDevice(ctx, source)
		if err != nil {
			return nil, fmt.Errorf("find cubestor source device %s: %w", source, err)
		}
		if device != "" {
			if _, err := s.command(ctx, "flush", "--device", device); err != nil {
				return nil, err
			}
		}
	}
	if source != destination && s.localDir != "" {
		if _, statErr := os.Lstat(filepath.Join(s.localDir, destination)); statErr == nil {
			if delErr := s.deleteObjectLocked(ctx, destination); delErr != nil {
				return nil, fmt.Errorf("clean stale cubestor clone destination %s: %w", destination, delErr)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat cubestor clone destination %s: %w", destination, statErr)
		}
	}
	volumeType = strings.TrimSpace(volumeType)
	if volumeType == "" {
		volumeType = CubestorVolumeTypeTemporary
	}
	cloneArgs := []string{"clone"}
	if follow {
		cloneArgs = append(cloneArgs, "--follow", "true")
	}
	if readOnly {
		cloneArgs = append(cloneArgs, "--readonly")
	}
	cloneArgs = append(cloneArgs, "--type", volumeType, source, destination)
	if _, err := s.command(ctx, cloneArgs...); err != nil {
		if isCubestorErrorCode(err, cubestorErrVolumeAlreadyExists) {
			return nil, fmt.Errorf("%w: name=%s kind=%s", ErrCowObjectAlreadyExists, destination, kind)
		}
		if source != destination {
			if cleanupErr := s.cleanupFailedCloneLocked(destination); cleanupErr != nil {
				return nil, errors.Join(err, cleanupErr)
			}
		}
		if isCubestorObjectMissing(err) {
			return nil, &CowObjectMissingError{VolumeName: source, Kind: kind, Cause: err}
		}
		return nil, err
	}
	// clone reports only what it copied, so the size is read back with the
	// header-only `info --size`: one pread, no block-map or delta scan.
	size, err := s.infoSizeBytes(ctx, destination)
	if err != nil {
		cleanupErr := s.deleteLocked(context.Background(), destination)
		return nil, errors.Join(err, cleanupErr)
	}
	s.devMu.Lock()
	if s.unattached == nil {
		s.unattached = make(map[string]bool)
	}
	s.unattached[destination] = true
	s.devMu.Unlock()
	return newCowVolumeWithSize(destination, kind, 0, "", size), nil
}

func (s *HybridStore) CreateDefaultMediumVolume(ctx context.Context, sandboxID, volumeName string, gen uint32, sizeBytes uint64) (*cowVolume, error) {
	name := defaultMediumVolumeName(sandboxID, volumeName, gen)
	volume, err := s.createWithType(ctx, name, sizeBytes, cowKindVolume, CubestorVolumeTypeTemporary)
	if err != nil {
		return nil, err
	}
	if err := initDefaultMediumDevice(volume.FilePath); err != nil {
		cleanupErr := s.DeleteByKind(context.Background(), name, cowKindVolume)
		return nil, fmt.Errorf("initialize cubestor default medium %s: %w", name, errors.Join(err, cleanupErr))
	}
	return volume, nil
}

func (s *HybridStore) CreateSandboxRootfsFromTemplate(ctx context.Context, sandboxID, templateID string, gen uint32, desiredSizeBytes uint64) (*cowVolume, error) {
	return s.RollbackDeriveNewGen(ctx, sandboxID, cowTemplateRootfsName(templateID), gen, desiredSizeBytes)
}

func (s *HybridStore) RollbackDeriveNewGen(ctx context.Context, sandboxID, sourceName string, gen uint32, desiredSizeBytes uint64) (*cowVolume, error) {
	name := fmt.Sprintf("sb-%s-rootfs-gen%d", sandboxID, gen)
	volume, err := s.cloneWithOptions(ctx, sourceName, name, cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
	if err != nil {
		return nil, err
	}
	if desiredSizeBytes > volume.SizeBytes {
		resizedBytes, resizeErr := s.resizeUnattached(ctx, name, desiredSizeBytes)
		if resizeErr != nil {
			cleanupErr := s.DeleteByKind(context.Background(), name, cowKindSnapshot)
			return nil, errors.Join(resizeErr, cleanupErr)
		}
		volume.SizeBytes = resizedBytes
		volume.Resized = true
	}
	dev, err := s.ResolveDevPath(ctx, name, cowKindSnapshot)
	if err != nil {
		cleanupErr := s.DeleteByKind(context.Background(), name, cowKindSnapshot)
		return nil, errors.Join(err, cleanupErr)
	}
	volume.FilePath = dev
	volume.Gen = gen
	return volume, nil
}

func (s *HybridStore) resizeUnattached(ctx context.Context, name string, desiredSizeBytes uint64) (uint64, error) {
	if err := validateCubestorName(name); err != nil {
		return 0, err
	}
	if desiredSizeBytes > ^uint64(0)-(4096-1) {
		return 0, fmt.Errorf("cubestor object %s size overflows block alignment", name)
	}
	aligned := (desiredSizeBytes + 4095) &^ uint64(4095)
	unlock := s.nameLocks.lock(name)
	defer unlock()
	// If level-2 reclaim removed the clone source right before `clone`,
	// cubestorcli falls back to a shared-only clone and leaves localDir/<name>
	// absent, which would make `resize` fail with VOLUME_NOT_FOUND. Materialize
	// the writable volume without policy flags first (non-reclaimable).
	if s.localDir != "" {
		if _, err := os.Stat(filepath.Join(s.localDir, name)); errors.Is(err, os.ErrNotExist) {
			if prepErr := s.prepareLocked(ctx, name, false); prepErr != nil {
				return 0, fmt.Errorf("materialize cubestor volume %s before resize: %w", name, prepErr)
			}
		} else if err != nil {
			return 0, fmt.Errorf("stat cubestor volume %s before resize: %w", name, err)
		}
	}
	if _, err := s.command(ctx, "resize", "--name", name, "--size", strconv.FormatUint(aligned, 10)); err != nil {
		return 0, fmt.Errorf("resize cubestor volume %s to %d bytes: %w", name, aligned, err)
	}
	return aligned, nil
}

func (s *HybridStore) CreateTemplateBuildRootfs(ctx context.Context, templateID string, sizeBytes uint64) (*cowVolume, error) {
	name := cowTemplateBuildRootfsName(templateID)
	// The build rootfs is scratch space that is never committed in place: the
	// template is published by cloning it into <template>-rootfs. A failed or
	// abandoned build therefore leaves this name behind in the shared remote
	// directory, and a retry with the same template ID would otherwise fail
	// with "already exists" forever. Drop the stale scratch pair first; the
	// shared-remote backend builds on a single node, so no concurrent writer
	// owns it. DeleteByKind is a no-op when the pair is already gone.
	if err := s.DeleteByKind(ctx, name, cowKindVolume); err != nil {
		return nil, fmt.Errorf("clear stale cubestor build rootfs %s: %w", name, err)
	}
	volume, err := s.createWithType(ctx, name, sizeBytes, cowKindVolume, CubestorVolumeTypeTemporary)
	if err != nil {
		return nil, err
	}
	if err := initDefaultMediumDevice(volume.FilePath); err != nil {
		cleanupErr := s.DeleteByKind(context.Background(), name, cowKindVolume)
		return nil, fmt.Errorf("initialize cubestor template rootfs %s: %w", name, errors.Join(err, cleanupErr))
	}
	return volume, nil
}

// isCubestorAlreadyPublished reports whether a sync failed only because the volume
// was already synced/published (VOLUME_ALREADY_SYNCED), which is the desired
// state -- a background publish retry must treat it as success rather than as a
// broken package.
func isCubestorAlreadyPublished(err error) bool {
	return isCubestorErrorCode(err, cubestorErrVolumeAlreadySynced)
}

// syncToShared publishes a completed volume by merging its local overlay into
// the shared image. Callers must finish all writes; templates additionally
// detach the export first, which is why the common path does not have to.
func (s *HybridStore) syncToShared(ctx context.Context, name string) error {
	if _, err := s.command(ctx, "sync", "--name", name); err != nil {
		if isCubestorAlreadyPublished(err) {
			return nil
		}
		return err
	}
	return nil
}

// CommitTemplateRootfs clones the build rootfs into the template's canonical
// rootfs name.
//
// This entry point is used both by template construction (AppSnapshot, via
// CommitRootfsFromBuildFor) and by runtime snapshots (CommitSandbox, via
// CommitRootfsFor). Template construction has no background publisher, so the
// clone here must reach the shared image before it returns or the template would
// only be readable on the node that built it. Runtime snapshots publish
// asynchronously, so the sync would be pure added latency on the critical path.
//
// The [publishingStore] interface lets the runtime path opt out of the inline
// sync without changing the shared Store contract.
func (s *HybridStore) CommitTemplateRootfs(ctx context.Context, sourceName, templateID string) (*cowVolume, error) {
	destination := cowTemplateRootfsName(templateID)
	// Do not follow the ephemeral build rootfs: on legacy capture paths the
	// build VM resumes before this commit runs, and the build rootfs is
	// removed immediately after template creation anyway.
	volume, err := s.cloneWithOptions(ctx, sourceName, destination, cowKindSnapshot, false, true, CubestorVolumeTypeTemplate)
	if err != nil {
		return nil, err
	}
	if err := s.syncToShared(ctx, destination); err != nil {
		cleanupErr := s.DeleteByKind(context.Background(), destination, cowKindSnapshot)
		return nil, errors.Join(fmt.Errorf("publish cubestor template rootfs %s: %w", destination, err), cleanupErr)
	}
	if err := s.markShared(ctx, destination); err != nil {
		cleanupErr := s.DeleteByKind(context.Background(), destination, cowKindSnapshot)
		return nil, errors.Join(fmt.Errorf("mark cubestor template rootfs %s shared: %w", destination, err), cleanupErr)
	}
	return volume, nil
}

// CommitSnapshotRootfs clones a sandbox rootfs into a snapshot package without
// publishing it. The publisher merges it into the shared image in the
// background, so the snapshot RPC does not pay for the copy.
//
// follow must be false when the source sandbox continues running after commit
// (CommitSandbox), and true when the source is permanently paused (Pause).
func (s *HybridStore) CommitSnapshotRootfs(ctx context.Context, sourceName, snapshotID string, follow bool) (*cowVolume, error) {
	defaultType := CubestorVolumeTypeSnapshot
	if follow {
		defaultType = CubestorVolumeTypeCheckpoint
	}
	volumeType := cubestorVolumeTypeFromContext(ctx, defaultType)
	return s.cloneWithOptions(ctx, sourceName, cowTemplateRootfsName(snapshotID), cowKindSnapshot, follow, true, volumeType)
}

func (s *HybridStore) CreateMemoryVolume(ctx context.Context, templateID string, sizeBytes uint64) (*cowVolume, error) {
	volumeType := cubestorVolumeTypeFromContext(ctx, CubestorVolumeTypeSnapshot)
	v, err := s.createWithType(ctx, cowTemplateMemoryName(templateID), sizeBytes, cowKindVolume, volumeType)
	if err != nil {
		return nil, err
	}
	return s.captureMemory(ctx, v)
}

// CommitTemplateMemory clones sourceName into the canonical template memory
// name.
//
// The source may be a RUNNING sandbox's memory disk, so it must not be touched
// here: detaching it makes the guest fail its next memory access.
// cubestorcli clone copies the local overlay and the shared image together, so
// the clone is already a complete image; the publisher persists and uploads it.
//
// This does NOT publish. Runtime snapshots rely on that: their publisher merges
// the clone in the background. Template construction must call
// [HybridStore.PublishTemplateMemory] instead, because nothing else will ever
// publish it -- see the note there.
func (s *HybridStore) CommitTemplateMemory(ctx context.Context, sourceName, templateID string, sizeBytes uint64) (*cowVolume, error) {
	volumeType := cubestorVolumeTypeFromContext(ctx, CubestorVolumeTypeSnapshot)
	volume, err := s.cloneWithOptions(ctx, sourceName, cowTemplateMemoryName(templateID), cowKindSnapshot, true, false, volumeType)
	if err != nil {
		return nil, err
	}
	if sizeBytes > volume.SizeBytes {
		resizeErr := fmt.Errorf("%w: %s size %d is smaller than requested %d", ErrMemorySnapshotTooSmall, volume.VolumeName, volume.SizeBytes, sizeBytes)
		cleanupErr := s.DeleteByKind(context.Background(), volume.VolumeName, volume.Kind)
		return nil, errors.Join(resizeErr, cleanupErr)
	}
	dev, err := s.ResolveDevPath(ctx, volume.VolumeName, volume.Kind)
	if err != nil {
		cleanupErr := s.DeleteByKind(context.Background(), volume.VolumeName, volume.Kind)
		return nil, errors.Join(err, cleanupErr)
	}
	volume.FilePath = dev
	return s.captureMemory(ctx, volume)
}

// PublishTemplateMemory merges a template's memory image into the shared store.
//
// Template construction needs this and runtime snapshots do not. A template is
// the base every later sandbox clones from, possibly on another node: if its
// memory only ever existed in this node's local XFS overlay, then a peer has an
// empty shared image and cannot restore from it at all. Runtime snapshots have
// the cubestorPublisher doing this in the background, so calling it there would
// only duplicate work.
//
// Keep the app-template export offline through sync and mark-shared.
// Unlike background snapshot publication, this requires the write lock.
func (s *HybridStore) PublishTemplateMemory(ctx context.Context, name string) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	// App templates require an offline mark-shared. Managed memory otherwise
	// ignores best-effort deactivation until its idle timer expires.
	defer s.nameLocks.lock(name)()
	if s.memory != nil && s.memory.get(name) != nil {
		if err := s.deactivateLocked(ctx, name); err != nil {
			return err
		}
	}
	if err := s.publishVolumeLocked(ctx, name); err != nil {
		return err
	}
	return s.markShared(ctx, name)
}

// markShared declares a published local overlay a cache of the shared image by
// marking its mapped blocks as clean shared copies, so a later sync skips the
// baseline instead of re-copying it. Reads are unaffected.
func (s *HybridStore) markShared(ctx context.Context, name string) error {
	_, err := s.command(ctx, "mark-shared", "--name", name)
	if isCubestorObjectMissing(err) {
		return nil
	}
	return err
}

type cubestorAttachment struct {
	path     string
	identity *cubestorDeviceIdentity
	fresh    bool
}

func (s *HybridStore) findDevice(ctx context.Context, name string) (string, error) {
	att, err := s.findDeviceWithIdentity(ctx, name)
	return att.path, err
}

func (s *HybridStore) findDeviceWithIdentity(ctx context.Context, name string) (cubestorAttachment, error) {
	s.devMu.Lock()
	device := s.ownedDevice[name]
	unattached := s.unattached[name]
	expected, cached := s.bindings[name]
	cacheEpoch := s.bindingEpoch[name]
	s.devMu.Unlock()
	if unattached {
		return cubestorAttachment{}, nil
	}
	if cached && device != "" {
		actual, err := s.deviceIdentity(device)
		if err == nil && actual.matchesCached(expected) && s.identityMatchesStore(actual) {
			return cubestorAttachment{path: device, identity: &actual}, nil
		}
		s.forgetCachedBindingIfUnchanged(name, cacheEpoch)
	}
	// Share overlapping discovery calls only; do not retain negative results
	// across later attaches or an external worker restart. Detach the caller's
	// cancellation so one cancelled waiter cannot abort other coalesced callers
	// (s.command still enforces s.timeout). Capture devEpoch right before
	// invoking `cubestorcli devices` so an empty scan does not erase an
	// attachment recorded after scanEpoch was captured while the scan was in
	// flight.
	result := s.discovery.DoChan("devices", func() (any, error) {
		s.devMu.Lock()
		scanEpoch := s.devEpoch
		s.devMu.Unlock()
		devs, err := s.listDevices(context.WithoutCancel(ctx))
		return cubestorDiscoveryResult{devices: devs, epoch: scanEpoch}, err
	})
	select {
	case <-ctx.Done():
		return cubestorAttachment{}, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return cubestorAttachment{}, r.Err
		}
		discovered := r.Val.(cubestorDiscoveryResult)
		device = discovered.devices[name]
		if device != "" {
			identity, identityErr := s.deviceIdentity(device)
			if identityErr == nil {
				if identity.Name != name || !s.identityMatchesStore(identity) {
					s.forgetBindingIfUnchanged(name, discovered.epoch)
					return cubestorAttachment{}, fmt.Errorf("cubestor device %s for %s failed identity verification: export=%q instance=%q control=%q",
						device, name, identity.Name, identity.Instance, identity.Control)
				}
				s.rememberDeviceWithIdentity(name, device, identity, nil)
				return cubestorAttachment{path: device, identity: &identity}, nil
			}
			if errors.Is(identityErr, errCubestorBindingNotFound) {
				s.rememberDeviceWithIdentity(name, device, cubestorDeviceIdentity{}, identityErr)
				return cubestorAttachment{path: device}, nil
			}
			s.forgetBindingIfUnchanged(name, discovered.epoch)
			return cubestorAttachment{}, fmt.Errorf("cubestor device %s for %s failed identity verification: %w", device, name, identityErr)
		}
		s.forgetBindingIfUnchanged(name, discovered.epoch)
		return cubestorAttachment{}, nil
	}
}

// listDevices maps export name to device path from `cubestorcli devices`.
func (s *HybridStore) listDevices(ctx context.Context) (map[string]string, error) {
	out, err := s.command(ctx, "devices")
	if err != nil {
		return nil, err
	}
	devices := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		devPath, ok := parseCubestorDeviceToken(fields[0])
		if !ok {
			continue
		}
		reportedName := ""
		plugin := ""
		for i := 1; i+1 < len(fields); i++ {
			switch fields[i] {
			case "name":
				reportedName = fields[i+1]
			case "plugin":
				plugin = fields[i+1]
			}
		}
		if reportedName == "" {
			continue
		}
		if plugin != "cubestor" {
			continue
		}
		devices[reportedName] = devPath
	}
	return devices, nil
}

// ResolveSnapshotMemory prepares and attaches a snapshot's memory image.
//
// A shared lifecycle lock permits background publication during attachment and
// reads; already-attached exports return on a lock-free fast path without
// touching the shared JuiceFS image (neither `prepare` nor `os.Stat` on
// sharedDir, both of which block in JuiceFS FUSE while background `sync` is
// fsyncing that file). For cold exports, a separate lock prevents duplicate
// attachments of one export.
func (s *HybridStore) ResolveSnapshotMemory(ctx context.Context, name, kind string) (string, error) {
	if err := validateCubestorName(name); err != nil {
		return "", err
	}
	if err := validateCubestorKind(kind); err != nil {
		return "", err
	}
	unlock := s.nameLocks.rlock(name)
	defer unlock()
	if s.ownsDevice(name) {
		device, err := s.findDevice(ctx, name)
		if err != nil {
			return "", err
		}
		if device != "" {
			return device, nil
		}
	}
	restoreUnlock := s.restoreLocks.lock(name)
	defer restoreUnlock()
	return s.attachWithPolicyLocked(ctx, name, true)
}

// ResolveReadOnlyDevPath marks newly materialized caches after the daemon
// locks the export. Existing overlays may still contain unpublished writes.
func (s *HybridStore) ResolveReadOnlyDevPath(ctx context.Context, name, kind string) (string, error) {
	return s.resolveDevPath(ctx, name, kind, true)
}

func (s *HybridStore) ResolveDevPath(ctx context.Context, name, kind string) (string, error) {
	return s.resolveDevPath(ctx, name, kind, false)
}

func (s *HybridStore) resolveDevPath(ctx context.Context, name, kind string, readOnlyCache bool) (string, error) {
	if err := validateCubestorName(name); err != nil {
		return "", err
	}
	if err := validateCubestorKind(kind); err != nil {
		return "", err
	}
	// A known attachment is read-only here. Keep other readers (notably
	// clones of an immutable source) running while looking it up. An unknown
	// attachment still needs the exclusive lock for prepare and attach.
	if s.ownsDevice(name) {
		unlockRead := s.nameLocks.rlock(name)
		device, err := s.findDevice(ctx, name)
		unlockRead()
		if err != nil {
			return "", err
		}
		if device != "" {
			return device, nil
		}
	}

	unlock := s.nameLocks.lock(name)
	defer unlock()
	return s.attachWithPolicyLocked(ctx, name, readOnlyCache)
}

// attachLocked attaches name and returns its device path, reusing an existing
// attachment. The caller must hold s.nameLocks for name; that lock is what
// makes "look for an existing device, else attach" atomic, so two concurrent
// resolves of the same export cannot both attach it.
func (s *HybridStore) attachLocked(ctx context.Context, name string) (string, error) {
	return s.attachWithPolicyLocked(ctx, name, false)
}

func (s *HybridStore) attachWithPolicyLocked(ctx context.Context, name string, readOnlyCache bool) (string, error) {
	att, err := s.attachWithPolicyAndIdentityLocked(ctx, name, readOnlyCache)
	return att.path, err
}

// Only a new, verified attachment may be retired if recording its first ref fails.
func (s *HybridStore) attachWithPolicyAndIdentityLocked(ctx context.Context, name string, readOnlyCache bool) (cubestorAttachment, error) {
	if att, err := s.findDeviceWithIdentity(ctx, name); err != nil || att.path != "" {
		return att, err
	}
	var att cubestorAttachment
	args := []string{"attach"}
	// Only request flags for missing caches. Marking an existing, unsynced
	// snapshot can fail and roll back a same-node restore. A separate prepare
	// would let reclaim evict the cache before the daemon locks it.
	if readOnlyCache && s.localDir != "" {
		if _, err := os.Stat(filepath.Join(s.localDir, name)); errors.Is(err, os.ErrNotExist) {
			args = append(args, "--readonly", "--reclaimable")
		} else if err != nil {
			return att, fmt.Errorf("stat cubestor object %s: %w", name, err)
		}
	}
	args = append(args, "--name", name)
	// Rediscover on failure: an attachment may still exist.
	s.devMu.Lock()
	delete(s.unattached, name)
	s.devMu.Unlock()
	out, err := s.command(ctx, args...)
	if err != nil {
		return att, err
	}
	device := ""
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "device" {
			device = fields[1]
			break
		}
	}
	if device == "" {
		_, _ = s.findDevice(ctx, name)
		return att, fmt.Errorf("cubestorcli attach %s returned no device: %s", name, strings.TrimSpace(string(out)))
	}
	cleanDevice, ok := parseCubestorDevicePath(device)
	if !ok {
		return att, fmt.Errorf("cubestorcli attach %s returned invalid device %q", name, device)
	}
	identity, identityErr := s.deviceIdentity(cleanDevice)
	if identityErr == nil && (identity.Name != name || !s.identityMatchesStore(identity)) {
		return att, fmt.Errorf("cubestorcli attach %s returned mismatched device %s (export=%q instance=%q)", name, cleanDevice, identity.Name, identity.Instance)
	}
	if identityErr != nil && !errors.Is(identityErr, errCubestorBindingNotFound) {
		return att, fmt.Errorf("cubestorcli attach %s device %s failed identity verification: %w", name, cleanDevice, identityErr)
	}
	s.rememberDeviceWithIdentity(name, cleanDevice, identity, identityErr)
	att.path = cleanDevice
	if identityErr != nil {
		return att, nil
	}
	att.identity = &identity
	att.fresh = true
	return att, nil
}

// rememberDevice records our ownership of an attachment. devMu only guards the
// map; it is never held across a subprocess call.
func (s *HybridStore) rememberDevice(name, device string) {
	identity, identityErr := s.deviceIdentity(device)
	s.rememberDeviceWithIdentity(name, device, identity, identityErr)
}

func (s *HybridStore) bumpBindingEpochLocked(name string) {
	s.devEpoch++
	if s.bindingEpoch == nil {
		s.bindingEpoch = make(map[string]uint64)
	}
	s.bindingEpoch[name] = s.devEpoch
}

func (s *HybridStore) rememberDeviceWithIdentity(name, device string, identity cubestorDeviceIdentity, identityErr error) {
	s.devMu.Lock()
	if s.ownedDevice == nil {
		s.ownedDevice = make(map[string]string)
	}
	delete(s.unattached, name)
	s.ownedDevice[name] = device
	if identityErr == nil && identity.Name == name && s.identityMatchesStore(identity) {
		if s.bindings == nil {
			s.bindings = make(map[string]cubestorDeviceIdentity)
		}
		s.bindings[name] = identity
	} else {
		delete(s.bindings, name)
	}
	s.bumpBindingEpochLocked(name)
	s.devMu.Unlock()
}

func (s *HybridStore) forgetDevice(name string) {
	s.devMu.Lock()
	delete(s.unattached, name)
	delete(s.ownedDevice, name)
	delete(s.bindings, name)
	delete(s.bindingEpoch, name)
	s.devMu.Unlock()
}

// forgetCachedBindingIfUnchanged evicts only the cached unified binding for
// name when no mutation for name has occurred after maxEpoch, preserving
// ownedDevice so transient sysfs/binding read errors do not drop ownership.
func (s *HybridStore) forgetCachedBindingIfUnchanged(name string, maxEpoch uint64) {
	s.devMu.Lock()
	if _, hasBinding := s.bindings[name]; hasBinding && s.bindingEpoch[name] <= maxEpoch {
		delete(s.bindings, name)
	}
	s.devMu.Unlock()
}

// forgetBindingIfUnchanged evicts cached device state for name only if no
// mutation for name has occurred after maxEpoch.
func (s *HybridStore) forgetBindingIfUnchanged(name string, maxEpoch uint64) {
	s.devMu.Lock()
	_, hasOwned := s.ownedDevice[name]
	_, hasBinding := s.bindings[name]
	if (hasOwned || hasBinding) && s.bindingEpoch[name] <= maxEpoch {
		delete(s.ownedDevice, name)
		delete(s.bindings, name)
		delete(s.bindingEpoch, name)
	}
	s.devMu.Unlock()
}

func (s *HybridStore) ownsDevice(name string) bool {
	s.devMu.Lock()
	defer s.devMu.Unlock()
	_, owned := s.ownedDevice[name]
	return owned
}

func (s *HybridStore) DeactivateByKind(ctx context.Context, name, kind string) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	if err := validateCubestorKind(kind); err != nil {
		return err
	}
	// The per-name lock keeps a detach from racing an attach/deactivate of the
	// same export. Publishing runs outside it: it is a full local->shared copy
	// and holding the name lock would block every other operation on this
	// object for its duration.
	unlock := s.nameLocks.lock(name)
	// Managed memory is retired by the last user and the idle sweep.
	if s.memory != nil && s.memory.has(name) {
		unlock()
		return nil
	}
	err := s.deactivateLocked(ctx, name)
	unlock()
	if err != nil {
		return err
	}
	// Publishing to the shared image is NOT done here. It copies the whole local
	// overlay, so doing it inline made it 64% of snapshot latency (measured:
	// 1960ms of 3042ms). The cubestorPublisher merges in the background while
	// Master polls remote_status.
	return nil
}

// FlushDeviceLight writes back dirty pages from the kernel block device page
// cache into cubestord's local overlay cache via `cubestorcli flush --light`
// (sync_file_range), without issuing fsync/NBD_CMD_FLUSH and without detaching
// the device.
func (s *HybridStore) FlushDeviceLight(ctx context.Context, name, kind string) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	if err := validateCubestorKind(kind); err != nil {
		return err
	}
	unlock := s.nameLocks.rlock(name)
	defer unlock()
	device, err := s.findDevice(ctx, name)
	if err != nil {
		return err
	}
	if device == "" {
		return nil
	}
	_, err = s.command(ctx, "flush", "--light", "--device", device)
	return err
}

// publishVolume merges a captured object's local overlay into the shared image.
//
// It never detaches: a restore maps the same export right after capture, so the
// session has to survive the merge. Callers guarantee no writer is active.
func (s *HybridStore) publishVolume(ctx context.Context, name string) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	unlock := s.nameLocks.rlock(name)
	defer unlock()
	return s.publishVolumeLocked(ctx, name)
}

func (s *HybridStore) publishVolumeLocked(ctx context.Context, name string) error {
	_, err := s.command(ctx, "sync", "--name", name)
	if isCubestorAlreadyPublished(err) {
		return nil
	}
	if isCubestorObjectMissing(err) && snapshotGoneFromLocal(s.localDir, name) {
		if full, infoErr := s.isSharedVolumeFull(ctx, name); infoErr == nil && full {
			return nil
		}
		return err
	}
	if isCubestorObjectBusy(err) {
		return fmt.Errorf("%w: %s: %w", errCubestorPublishBusy, name, err)
	}
	return err
}

// isSharedVolumeFull reports whether name already exists as a complete (FULL)
// image in the shared layer.
func (s *HybridStore) isSharedVolumeFull(ctx context.Context, name string) (bool, error) {
	dir := s.sharedDir
	if s.configPath != "" {
		dir = ""
	}
	info, err := s.infoOverlay(ctx, dir, name)
	if err != nil {
		if errors.Is(err, ErrCowObjectMissing) {
			return false, nil
		}
		return false, err
	}
	return info.full, nil
}

// snapshotGoneFromLocal reports whether the local overlay file is absent.
func snapshotGoneFromLocal(localDir, name string) bool {
	if localDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(localDir, name))
	return errors.Is(err, os.ErrNotExist)
}

// isCubestorObjectBusy reports whether a cubestorcli error means "another export
// holds this object" (VOLUME_BUSY) rather than a real failure.
func isCubestorObjectBusy(err error) bool {
	return isCubestorErrorCode(err, cubestorErrVolumeBusy)
}

// isCubestorObjectMissing reports whether cubestorcli reported the volume or
// clone source as absent (VOLUME_NOT_FOUND / SOURCE_NOT_FOUND).
func isCubestorObjectMissing(err error) bool {
	return isCubestorErrorCode(err, cubestorErrVolumeNotFound) ||
		isCubestorErrorCode(err, cubestorErrSourceNotFound)
}

// prepareLocked materializes a missing clone source. A parent may never be
// attached, so request cache flags here for immutable sources.
func (s *HybridStore) prepareLocked(ctx context.Context, name string, immutableSource bool) error {
	args := []string{"prepare", "--name", name}
	if immutableSource {
		args = append(args, "--readonly", "--reclaimable")
	}
	_, err := s.command(ctx, args...)
	return err
}

func (s *HybridStore) deactivateLocked(ctx context.Context, name string) error {
	if s.memory != nil {
		s.memory.mu.Lock()
		d := s.memory.entries[name]
		inUse := len(s.memory.pending[name]) > 0 || (d != nil && len(d.refs) > 0)
		s.memory.mu.Unlock()
		if inUse {
			return fmt.Errorf("cubestor memory %s still in use", name)
		}
		if d != nil {
			return s.detachMemory(ctx, name, d)
		}
	}
	// Release any pinned read-only FD for a shared image volume before detaching
	// so the kernel block device can cleanly tear down (e.g. ublk DEL_DEV).
	s.unpinImage(name)
	// Let Cubestor locate and flush the export even when its binding is stale.
	// A fresh clone is known to be unattached until the first attach attempt.
	s.devMu.Lock()
	unattached := s.unattached[name]
	s.devMu.Unlock()
	if unattached {
		return nil
	}
	return s.detachExport(ctx, name)
}

func (s *HybridStore) detachExport(ctx context.Context, name string) error {
	if _, err := s.command(ctx, "detach", "--name", name); err != nil && !isCubestorErrorCode(err, cubestorErrDeviceNotAttached) {
		return err
	}
	s.forgetDevice(name)
	return nil
}

func (s *HybridStore) DeleteByKind(ctx context.Context, name, kind string) error {
	if err := validateCubestorName(name); err != nil {
		return err
	}
	if err := validateCubestorKind(kind); err != nil {
		return err
	}
	unlock := s.nameLocks.lock(name)
	defer unlock()
	return s.deleteLocked(ctx, name)
}

func (s *HybridStore) deleteLocked(ctx context.Context, name string) error {
	if err := s.deactivateLocked(ctx, name); err != nil {
		return err
	}
	return s.deleteObjectLocked(ctx, name)
}

// deleteObjectLocked removes the shared and local volume files for an object
// that is not attached to a block device.
func (s *HybridStore) deleteObjectLocked(ctx context.Context, name string) error {
	// When cubestor.conf is configured, `delete --name <name>` reads both
	// local-dir and shared-dir from the config file; pass explicit dirs only
	// when running without a config file. Cleanup paths may call delete twice,
	// so treat missing objects reported by cubestorcli as success without
	// pre-statting sharedDir on JuiceFS.
	deleteArgs := []string{"delete", "--name", name}
	if s.configPath == "" {
		deleteArgs = []string{"delete", "--dir", s.sharedDir, "--local-dir", s.localDir, "--name", name}
	}
	_, err := s.command(ctx, deleteArgs...)
	if err != nil {
		if isCubestorObjectMissing(err) {
			s.forgetDevice(name)
			return nil
		}
		return err
	}
	s.forgetDevice(name)
	return nil
}

// cleanupFailedCloneLocked removes partial destination files left behind when
// `cubestorcli clone` fails abnormally (such as timeout/SIGKILL or context
// cancellation). cubestorcli creates localDir/<destination> before copying to
// shared storage, so if localDir/<destination> is absent we skip deletion to
// avoid disturbing a pre-existing shared object created on another node.
func (s *HybridStore) cleanupFailedCloneLocked(destination string) error {
	if s.localDir == "" {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(s.localDir, destination)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return s.deleteObjectLocked(context.Background(), destination)
}

type cubestorInfo struct {
	virtualSize uint64
	full        bool
}

// infoOverlay queries `cubestorcli info` without coupling Cubelet to
// Cubestor's on-disk header layout. When dir is empty, cubestorcli inspects
// the volume using the directories configured in cubestor.conf.
func (s *HybridStore) infoOverlay(ctx context.Context, dir, name string) (cubestorInfo, error) {
	var info cubestorInfo
	if err := ctx.Err(); err != nil {
		return info, err
	}
	args := []string{"info"}
	if dir != "" {
		args = append(args, "--dir", dir)
	}
	args = append(args, "--name", name)
	out, err := s.command(ctx, args...)
	if err != nil {
		if isCubestorObjectMissing(err) {
			return info, &CowObjectMissingError{VolumeName: name, Cause: err}
		}
		return info, err
	}
	info, err = parseCubestorInfo(out)
	if err != nil {
		return info, fmt.Errorf("inspect cubestor object %s: %w", name, err)
	}
	return info, nil
}

// infoSizeBytes reads one object's virtual size with `cubestorcli info --size`
// and does not parse anything else. The command prints a single number from the
// header, so it costs one pread on the local overlay instead of the block-map
// and delta-bitmap scan a full `info` performs.
func (s *HybridStore) infoSizeBytes(ctx context.Context, name string) (uint64, error) {
	out, err := s.command(ctx, "info", "--name", name, "--size")
	if err != nil {
		if isCubestorObjectMissing(err) {
			return 0, &CowObjectMissingError{VolumeName: name, Cause: err}
		}
		return 0, err
	}
	size, err := parseCubestorSizeOutput(out, name)
	if err != nil {
		return 0, err
	}
	return size, nil
}

// parseCubestorSizeOutput reads the single number `info --size` prints. An empty
// or non-numeric payload means the CLI and Cubelet disagree about the output
// contract, which must fail loudly instead of yielding a silent zero size.
func parseCubestorSizeOutput(out []byte, name string) (uint64, error) {
	text := strings.TrimSpace(string(out))
	if text == "" {
		return 0, fmt.Errorf("cubestorcli info --size %s printed no size", name)
	}
	size, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cubestorcli info --size %s printed %q: %w", name, text, err)
	}
	if size == 0 {
		return 0, fmt.Errorf("cubestorcli info --size %s reported zero size", name)
	}
	return size, nil
}

// GetSizeBytes reports an object's virtual size. For an attached volume whose
// unified binding record (/run/cubestor/bindings/<major>:<minor>) still
// verifies against live sysfs_ino and gen, the size is read directly from
// /sys/dev/block/<major>:<minor>/size with no subprocess; otherwise it falls
// back to `cubestorcli info --size`.
func (s *HybridStore) GetSizeBytes(ctx context.Context, name string) (uint64, error) {
	if err := validateCubestorName(name); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.devMu.Lock()
	device := s.ownedDevice[name]
	expected, cached := s.bindings[name]
	cacheEpoch := s.bindingEpoch[name]
	s.devMu.Unlock()
	if cached && device != "" {
		if actual, err := s.deviceIdentity(device); err == nil &&
			actual.matchesCached(expected) &&
			s.identityMatchesStore(actual) && actual.SizeBytes > 0 {
			return actual.SizeBytes, nil
		}
		s.forgetCachedBindingIfUnchanged(name, cacheEpoch)
	}
	return s.infoSizeBytes(ctx, name)
}

func parseCubestorInfo(out []byte) (cubestorInfo, error) {
	var info cubestorInfo
	var hasSize bool
	var hasLayers bool
	currentLayer := ""
	layerPresent := true
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "layer":
			hasLayers = true
			currentLayer = fields[1]
			layerPresent = true
		case "state":
			layerPresent = fields[1] == "present"
		case "virtual_size":
			if hasLayers && !layerPresent {
				continue
			}
			size, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return info, fmt.Errorf("invalid virtual_size %q: %w", fields[1], err)
			}
			if size == 0 {
				return info, fmt.Errorf("%w: zero virtual_size", errCubestorInfoIncomplete)
			}
			info.virtualSize = size
			hasSize = true
		case "flags":
			if hasLayers && (!layerPresent || currentLayer != "shared") {
				continue
			}
			for _, f := range fields[1:] {
				if f == "full" {
					info.full = true
					break
				}
			}
		}
	}
	if !hasSize {
		return info, fmt.Errorf("%w: virtual_size missing from cubestorcli info output", errCubestorInfoIncomplete)
	}
	return info, nil
}

func (s *HybridStore) GetVolumeInfo(ctx context.Context, name string) (*cubecow.Volume, error) {
	size, err := s.GetSizeBytes(ctx, name)
	if err != nil {
		return nil, err
	}
	device, err := s.findDevice(ctx, name)
	if err != nil {
		return nil, err
	}
	return &cubecow.Volume{Name: name, SizeBytes: size, DevicePath: device}, nil
}

func (s *HybridStore) GetMetrics(ctx context.Context) (map[string]uint64, error) {
	_ = ctx
	metrics := map[string]uint64{
		"total_bytes":    0,
		"used_bytes":     0,
		"volume_count":   0,
		"snapshot_count": 0,
		"local_objects":  0,
	}
	if s.memory != nil {
		s.memory.mu.Lock()
		for _, d := range s.memory.entries {
			metrics["memory_devices"]++
			metrics["memory_refs"] += uint64(len(d.refs))
			if !d.idle.IsZero() {
				metrics["memory_devices_idle"]++
			}
			if d.pin != nil {
				metrics["memory_pins"]++
			}
		}
		s.memory.mu.Unlock()
	}
	s.imagePinMu.Lock()
	metrics["image_pins"] = uint64(len(s.imagePins))
	s.imagePinMu.Unlock()
	// Scan only the node-local XFS overlay directory; sharedDir holds objects
	// across the entire cluster on JuiceFS, where O(N) FUSE stats stall metrics.
	entries, err := os.ReadDir(s.localDir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			metrics["local_objects"]++
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			if info.Size() > 0 {
				metrics["used_bytes"] += uint64(info.Size())
			}
		}
	}
	metrics["volume_count"] = metrics["local_objects"]
	metrics["total_bytes"] = metrics["used_bytes"]
	return metrics, nil
}

// Close releases Cubelet's in-memory device tracking without detaching kernel
// block devices. Running sandboxes (containerd-shim-cube-rs) and cubestord
// outlive Cubelet restarts, so detaching attached NVMe/NBD devices here would
// pull memory mappings and rootfs disks out from under live VMs. A restarted
// Cubelet rediscovers surviving attachments on demand via findDevice.
func (s *HybridStore) Close(_ context.Context) error {
	if s == nil {
		return nil
	}
	if s.memory != nil {
		s.memory.stop()
	}
	s.closeImagePins()
	s.devMu.Lock()
	clear(s.ownedDevice)
	clear(s.unattached)
	clear(s.bindings)
	clear(s.bindingEpoch)
	s.devEpoch++
	s.devMu.Unlock()
	return nil
}
