// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func cubestorTestJSONError(code, command, msg string) []byte {
	payload, err := json.Marshal(struct {
		Version   int    `json:"version"`
		Code      string `json:"code"`
		Errno     int    `json:"errno"`
		ErrnoName string `json:"errno_name"`
		Command   string `json:"command,omitempty"`
		Message   string `json:"message"`
	}{
		Version:   cubestorCLIErrorVersion,
		Code:      code,
		Errno:     1,
		ErrnoName: "EPERM",
		Command:   command,
		Message:   msg,
	})
	if err != nil {
		panic(err)
	}
	return append(payload, '\n')
}

// cubestorTestArgs strips the global flags Cubelet always passes (config prefix,
// --quiet, and --error-format=json) plus the `overlay` namespace, so a fake
// runner can switch on the bare subcommand exactly like a caller reading the
// command Cubelet would have issued, and recorded calls keep comparing against
// the plain CLI contract.
func cubestorTestArgs(args []string) []string {
	for len(args) >= 2 && args[0] == "-c" {
		args = args[2:]
	}
	for len(args) > 0 && (args[0] == "--quiet" || args[0] == "--error-format=json") {
		args = args[1:]
	}
	if len(args) > 1 && (args[0] == "overlay" || args[0] == "nbd") {
		args = args[1:]
	}
	return args
}

// cubestorTestImageData returns fake on-disk content carrying info fields for the
// fake `cubestorcli overlay info` runner. Cubelet itself never decodes
// Cubestor's binary header format.
func cubestorTestImageData(size uint64) []byte {
	return []byte(fmt.Sprintf("virtual_size %d\nflags full\n", size))
}

// cubestorInfoResponse answers the two `info` shapes Cubelet uses: the full header
// dump, and `--size`, which must print the bare number exactly like the real
// CLI does.
func cubestorInfoResponse(args []string, size uint64) []byte {
	for _, arg := range args {
		if arg == "--size" {
			return []byte(fmt.Sprintf("%d\n", size))
		}
	}
	return cubestorTestImageData(size)
}

// cubestorTestImages writes one fake image named name into each directory.
func cubestorTestImages(t *testing.T, name string, size uint64, dirs ...string) {
	t.Helper()
	raw := cubestorTestImageData(size)
	for _, dir := range dirs {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// cubestorTestCLI renders the command a fake runner received for call assertions.
// The global flags Cubelet always injects are dropped so tests keep asserting the
// plain CLI contract instead of the wrapper's plumbing.
func cubestorTestCLI(args []string) string {
	return strings.Join(cubestorTestArgs(args), " ")
}

func (s *HybridStore) create(ctx context.Context, name string, sizeBytes uint64, kind string) (*cowVolume, error) {
	return s.createWithType(ctx, name, sizeBytes, kind, CubestorVolumeTypeTemporary)
}

func (s *HybridStore) clone(ctx context.Context, source, destination, kind string) (*cowVolume, error) {
	return s.cloneWithOptions(ctx, source, destination, kind, true, false, CubestorVolumeTypeTemporary)
}

func newFakeCubestorStore(t *testing.T) (*HybridStore, *[]string) {
	t.Helper()
	root := t.TempDir()
	localDir := filepath.Join(root, "local")
	sharedDir := filepath.Join(root, "shared")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	device := "/dev/nbd7"
	calls := []string{}
	attached := map[string]bool{}
	var runnerMu sync.Mutex
	store := &HybridStore{
		cubestorCLIPath: "cubestorcli",
		socketPath:      filepath.Join(root, "cubestor.sock"),
		localDir:        localDir,
		sharedDir:       sharedDir,
		timeout:         time.Second,
		readDevice: func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{}, errCubestorBindingNotFound
		},
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		runnerMu.Lock()
		defer runnerMu.Unlock()
		calls = append(calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if len(args) == 0 {
			return []byte("ok\n"), nil
		}
		switch args[0] {
		case "devices":
			var lines []string
			for name := range attached {
				lines = append(lines, "nbd7 size 8388608 plugin cubestor name "+name)
			}
			return []byte(strings.Join(lines, "\n")), nil
		case "prepare":
			// Attaching needs a consistent local overlay; prepare creates it.
			var name string
			for i := 1; i+1 < len(args); i++ {
				if args[i] == "--name" {
					name = args[i+1]
					break
				}
			}
			if name == "" {
				name = args[len(args)-1]
			}
			for _, dir := range []string{localDir, sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
					return nil, err
				}
			}
			return []byte("prepared " + filepath.Join(localDir, name) + " blocks 1\n"), nil
		case "attach":
			name := args[len(args)-1]
			for _, dir := range []string{localDir, sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
					return nil, err
				}
			}
			attached[name] = true
			return []byte("name " + name + "\ndevice " + device + "\nsize 8388608\n"), nil
		case "clone":
			// A real clone copies the source image to the destination name in
			// both layers and prints only what it copied. Reproduce that so the
			// follow-up `info --size` finds the destination.
			if len(args) < 3 {
				return nil, fmt.Errorf("clone needs SRC DST")
			}
			src, dst := args[len(args)-2], args[len(args)-1]
			for _, dir := range []string{localDir, sharedDir} {
				raw, err := os.ReadFile(filepath.Join(dir, src))
				if err != nil {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, dst), raw, 0o600); err != nil {
					return nil, err
				}
			}
			return []byte("cloned a -> b\n"), nil
		case "resize":
			var name string
			var size uint64
			for i := 1; i+1 < len(args); i++ {
				switch args[i] {
				case "--name":
					name = args[i+1]
				case "--size":
					parsed, err := strconv.ParseUint(args[i+1], 10, 64)
					if err != nil {
						return nil, err
					}
					size = parsed
				}
			}
			if name == "" || size == 0 {
				return nil, fmt.Errorf("resize needs --name and --size")
			}
			for _, dir := range []string{localDir, sharedDir} {
				p := filepath.Join(dir, name)
				if _, err := os.Stat(p); err == nil {
					if err := os.WriteFile(p, cubestorTestImageData(size), 0o600); err != nil {
						return nil, err
					}
				}
			}
			return []byte("resized\n"), nil
		case "info":
			var dir, name string
			sizeOnly := false
			for i := 1; i < len(args); i++ {
				switch args[i] {
				case "--dir":
					if i+1 < len(args) {
						dir = args[i+1]
						i++
					}
				case "--name":
					if i+1 < len(args) {
						name = args[i+1]
						i++
					}
				case "--size":
					sizeOnly = true
				}
			}
			dirs := []string{localDir, sharedDir}
			if dir != "" {
				dirs = []string{dir}
			}
			for _, d := range dirs {
				path := filepath.Join(d, name)
				raw, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				if sizeOnly {
					// `info --size` prints just the virtual size, so the fake
					// image's `virtual_size N` line is what it returns.
					for _, line := range strings.Split(string(raw), "\n") {
						if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "virtual_size" {
							return []byte(fields[1] + "\n"), nil
						}
					}
					return []byte("cubestorcli: not a cubestor image"), errors.New("exit status 1")
				}
				return append([]byte("file "+path+"\n"), raw...), nil
			}
			return cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: "+name+" not found"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}
	return store, &calls
}

func TestCubestorResolveDevPathReusesAttachedDevice(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)

	first, err := store.ResolveDevPath(context.Background(), "demo", cowKindVolume)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.ResolveDevPath(context.Background(), "demo", cowKindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("device changed: first=%q second=%q", first, second)
	}
	attaches := 0
	for _, call := range *calls {
		if strings.HasPrefix(call, "attach ") {
			attaches++
		}
	}
	if attaches != 1 {
		t.Fatalf("attach calls=%d, want 1; calls=%v", attaches, *calls)
	}
}

func TestCubestorResolveDevPathConcurrentConnectsOnce(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			device, err := store.ResolveDevPath(context.Background(), "concurrent", cowKindVolume)
			if err == nil && device != "/dev/nbd7" {
				err = fmt.Errorf("device=%q, want /dev/nbd7", device)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	attaches := 0
	for _, call := range *calls {
		if strings.HasPrefix(call, "attach ") {
			attaches++
		}
	}
	if attaches != 1 {
		t.Fatalf("attach calls=%d, want 1; calls=%v", attaches, *calls)
	}
}

func TestCubestorDefaultMediumVolumeNamesByGeneration(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	formats := 0
	stubInitDefaultMediumDevice(t, func(context.Context, string) error {
		formats++
		return nil
	})

	for _, tc := range []struct {
		gen  uint32
		name string
	}{
		{gen: 0, name: "sb-sandbox-data"},
		{gen: 23, name: "sb-sandbox-data-gen23"},
	} {
		volume, err := store.CreateDefaultMediumVolume(t.Context(), "sandbox", "data", tc.gen, 8192)
		if err != nil {
			t.Fatalf("create default-medium volume for generation %d: %v", tc.gen, err)
		}
		if volume.VolumeName != tc.name || volume.Gen != 0 {
			t.Fatalf("volume = %+v, want name %q and gen 0", volume, tc.name)
		}
		if !slices.Contains(*calls, "create --size 8192 --name "+tc.name+" --type temporary") {
			t.Fatalf("cubestor CLI did not create %q with --type temporary: %v", tc.name, *calls)
		}
	}

	_, err := store.CreateDefaultMediumVolume(t.Context(), "sandbox", "data", 23, 8192)
	if !errors.Is(err, ErrCowObjectAlreadyExists) {
		t.Fatalf("duplicate create error = %v, want ErrCowObjectAlreadyExists", err)
	}
	if formats != 2 {
		t.Fatalf("formatted %d devices, want one format per new volume", formats)
	}
}

func TestCubestorDefaultMediumReclaimLeavesGenerationVolume(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	stubInitDefaultMediumDevice(t, func(context.Context, string) error { return nil })

	source, err := store.CreateDefaultMediumVolume(t.Context(), "sandbox", "data", 0, 8192)
	if err != nil {
		t.Fatal(err)
	}
	target, err := store.CreateDefaultMediumVolume(t.Context(), "sandbox", "data", 23, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if source.VolumeName != "sb-sandbox-data" || target.VolumeName != "sb-sandbox-data-gen23" || target.Gen != 0 {
		t.Fatalf("source=%+v target=%+v", source, target)
	}
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.Remove(filepath.Join(dir, source.VolumeName)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateDefaultMediumVolume(t.Context(), "sandbox", "data", 23, 8192); !errors.Is(err, ErrCowObjectAlreadyExists) {
		t.Fatalf("target after source reclaim = %v, want ErrCowObjectAlreadyExists", err)
	}
	rebuilt, err := store.CreateDefaultMediumVolume(t.Context(), "sandbox", "data", 0, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.VolumeName != source.VolumeName {
		t.Fatalf("rebuilt source name = %s", rebuilt.VolumeName)
	}
}

func TestCubestorCreateMemoryVolumeUsesCubestor(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)

	volume, err := store.CreateMemoryVolume(context.Background(), "template-a", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if volume.VolumeName != "tpl-template-a-memory" || volume.SizeBytes != 8<<20 {
		t.Fatalf("unexpected volume: %+v", volume)
	}
	joined := strings.Join(*calls, "\n")
	for _, want := range []string{"create --size 8388608", "attach --name tpl-template-a-memory"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q: %v", want, *calls)
		}
	}
}

func TestCubestorCreateAlignsSizeToOverlayBlock(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)

	volume, err := store.CreateMemoryVolume(context.Background(), "unaligned", 4097)
	if err != nil {
		t.Fatal(err)
	}
	if volume.SizeBytes != 8192 {
		t.Fatalf("size=%d, want 8192", volume.SizeBytes)
	}
	if !strings.Contains((*calls)[0], "create --size 8192") {
		t.Fatalf("create was not aligned: calls=%v", *calls)
	}
}

func TestCubestorCreateRefusesOrphanLocalObject(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-orphan-memory"
	if err := os.WriteFile(filepath.Join(store.localDir, name), []byte("dirty"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := store.create(context.Background(), name, 4096, cowKindVolume)
	if !errors.Is(err, ErrCowObjectAlreadyExists) {
		t.Fatalf("create error=%v, want ErrCowObjectAlreadyExists", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("cubestor called despite local collision: %v", *calls)
	}
}

func TestCubestorCreateCleansObjectWhenConnectResultIsMalformed(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-bad-attach-memory"
	attached := false
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "create":
			if err := os.WriteFile(filepath.Join(store.sharedDir, name), []byte("shared"), 0o600); err != nil {
				return nil, err
			}
		case "attach":
			attached = true
			return []byte("name " + name + "\n"), nil
		case "devices":
			if attached {
				return []byte("nbd7 size 8192 plugin cubestor name " + name), nil
			}
		case "detach":
			attached = false
		}
		return []byte("ok\n"), nil
	}

	_, err := store.create(context.Background(), name, 4096, cowKindVolume)
	if err == nil || !strings.Contains(err.Error(), "returned no device") {
		t.Fatalf("create error=%v, want malformed attach error", err)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "detach --name "+name) ||
		!strings.Contains(joined, "delete --dir "+store.sharedDir+" --local-dir "+store.localDir+" --name "+name) {
		t.Fatalf("create did not clean malformed attachment:\n%s", joined)
	}
}

func TestCubestorCloneFlushesSourceAndReturnsSize(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source := "sb-source-rootfs-gen0"
	device := "/dev/nbd7"
	if _, err := store.ResolveDevPath(context.Background(), source, cowKindVolume); err != nil {
		t.Fatal(err)
	}
	// The fake attach rewrites the volume with its default image, so the clone
	// source is written after the device is attached to keep this size.
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, source), cubestorTestImageData(8<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	volume, err := store.clone(context.Background(), source, "tpl-dest-rootfs", cowKindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if volume.SizeBytes != 8<<20 {
		t.Fatalf("size=%d, want %d", volume.SizeBytes, 8<<20)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "flush --device "+device) ||
		!strings.Contains(joined, "clone --follow true --type temporary "+source+" tpl-dest-rootfs") {
		t.Fatalf("unexpected calls:\n%s", joined)
	}
}

// GetSizeBytes reads the volume size directly from the verified unified binding
// + sysfs when attached, and falls back to `cubestorcli info --size` when
// unattached, stale, or running against an older cubestord without bindings.
func TestCubestorGetSizeBytesUsesDeviceThenOverlayInfo(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	store.listenEndpoint = "127.0.0.1:10810"
	name := "tpl-size-memory"
	if err := os.WriteFile(filepath.Join(store.localDir, name), cubestorTestImageData(8192), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.sharedDir, name), cubestorTestImageData(16384), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unattached: reads header size via `cubestorcli info --size`.
	size, err := store.GetSizeBytes(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if size != 8192 {
		t.Fatalf("size=%d, want 8192 from cubestorcli info", size)
	}
	if got := strings.Join(*calls, "\n"); !strings.Contains(got, "info --name "+name) {
		t.Fatalf("expected info call, got: %v", *calls)
	}

	// Attached with verified unified binding: reads size without any CLI call.
	liveID := cubestorDeviceIdentity{
		Major:     259,
		Minor:     7,
		SysfsIno:  55501,
		Gen:       999001,
		Frontend:  "ublk",
		Name:      name,
		Instance:  "127.0.0.1:10810",
		SizeBytes: 8192,
	}
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		if dev != "/dev/ublkb7" {
			return cubestorDeviceIdentity{}, os.ErrNotExist
		}
		return liveID, nil
	}
	*calls = nil
	store.rememberDevice(name, "/dev/ublkb7")
	size, err = store.GetSizeBytes(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if size != 8192 {
		t.Fatalf("attached size=%d, want 8192 from verified binding", size)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected zero CLI calls on verified binding fast path, got: %v", *calls)
	}

	// Stale binding (e.g. reused slot with new gen): evicts cached binding
	// without dropping ownedDevice, and falls back to `info --size`.
	liveID.Gen++
	size, err = store.GetSizeBytes(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if size != 8192 {
		t.Fatalf("stale fallback size=%d, want 8192", size)
	}
	if got := strings.Join(*calls, "\n"); !strings.Contains(got, "info --name "+name+" --size") {
		t.Fatalf("expected info --size fallback on stale binding, got: %v", *calls)
	}
	if !store.ownsDevice(name) {
		t.Fatal("GetSizeBytes must preserve ownedDevice on binding read/verify failure")
	}
	store.devMu.Lock()
	_, stillCached := store.bindings[name]
	store.devMu.Unlock()
	if stillCached {
		t.Fatal("stale binding must be evicted from bindings cache")
	}

	// Attached without unified binding (older cubestord): gracefully falls back to `info --size`.
	*calls = nil
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{}, errCubestorBindingNotFound
	}
	store.rememberDevice(name, "/dev/ublkb7")
	size, err = store.GetSizeBytes(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if size != 8192 {
		t.Fatalf("compat fallback size=%d, want 8192", size)
	}
	if got := strings.Join(*calls, "\n"); !strings.Contains(got, "info --name "+name+" --size") {
		t.Fatalf("expected info --size fallback without binding file, got: %v", *calls)
	}
}

// An object published on another node has no local overlay here, so the shared
// image is the only place left to ask.
func TestCubestorGetSizeBytesFallsBackToShared(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	name := "tpl-remote-only-memory"
	if err := os.WriteFile(filepath.Join(store.sharedDir, name), cubestorTestImageData(4096), 0o600); err != nil {
		t.Fatal(err)
	}

	size, err := store.GetSizeBytes(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if size != 4096 {
		t.Fatalf("size=%d, want 4096", size)
	}
}

// Missing in both places is the only case that means "the object is gone".
func TestCubestorGetSizeBytesReportsMissingWhenBothSidesLackIt(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)

	_, err := store.GetSizeBytes(context.Background(), "tpl-absent-memory")
	if !errors.Is(err, ErrCowObjectMissing) {
		t.Fatalf("error=%v, want ErrCowObjectMissing", err)
	}
}

func TestCubestorCloneStopsWhenDeviceDiscoveryFails(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source := "sb-source-rootfs-gen0"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, source), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "devices" {
			return nil, errors.New("device enumeration failed")
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, "tpl-dest-rootfs", cowKindSnapshot)
	if err == nil || !strings.Contains(err.Error(), "device enumeration failed") {
		t.Fatalf("clone error=%v, want device discovery failure", err)
	}
	for _, call := range *calls {
		if strings.HasPrefix(call, "clone ") {
			t.Fatalf("clone continued after discovery failure: %v", *calls)
		}
	}
}

func TestCubestorCloneImmutableSourceSkipsDevices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		source    string
		wantQuery bool
	}{
		{source: "tpl-base-rootfs", wantQuery: false},
		{source: "tpl-base-memory", wantQuery: false},
		{source: "tpl-base-build-rootfs", wantQuery: true},
		{source: "sb-live-rootfs-gen0", wantQuery: true},
	} {
		store, calls := newFakeCubestorStore(t)
		for _, dir := range []string{store.localDir, store.sharedDir} {
			if err := os.WriteFile(filepath.Join(dir, tc.source), cubestorTestImageData(8192), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.clone(context.Background(), tc.source, "sb-child-rootfs-gen0", cowKindVolume); err != nil {
			t.Fatalf("clone %s: %v", tc.source, err)
		}
		joined := strings.Join(*calls, "\n")
		gotQuery := strings.Contains(joined, "devices")
		if gotQuery != tc.wantQuery {
			t.Fatalf("source=%s devices queried=%v, want %v (calls: %v)", tc.source, gotQuery, tc.wantQuery, *calls)
		}
	}
}

func TestCubestorCloneCleansDestinationWhenInfoFails(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source, destination := "tpl-source-rootfs", "tpl-dest-rootfs"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, source), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			return nil, nil
		case "clone":
			// Omit `size <bytes>` so clone falls back to `overlay info`, and
			// leave destination files behind so cleanup has to delete them.
			for _, dir := range []string{store.localDir, store.sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, destination), []byte("corrupt"), 0o600); err != nil {
					return nil, err
				}
			}
			return []byte("cloned a -> b\n"), nil
		case "info":
			return []byte("cubestorcli: not a cubestor image"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, destination, cowKindSnapshot)
	if err == nil || !strings.Contains(err.Error(), "not a cubestor image") {
		t.Fatalf("clone error=%v, want info failure", err)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "delete --dir "+store.sharedDir+" --local-dir "+store.localDir+" --name "+destination) {
		t.Fatalf("destination was not cleaned:\n%s", joined)
	}
}

func TestNewHybridStoreRequiresOptIn(t *testing.T) {
	if _, err := newCubestorStore(&Config{}); !errorsIs(err, ErrCubestorNotConfigured) {
		t.Fatalf("newCubestorStore error=%v, want ErrCubestorNotConfigured", err)
	}
}

// Enabling [cow.cubestor] without running cubestor/mount.sh leaves no
// cubestor.conf behind. That is the normal pre-mount window, not a
// misconfiguration: it must surface as ErrCubestorNotReady so Cubelet keeps
// booting and xfs/jfs/cubestor requests keep working.
func TestNewCubestorStoreMissingConfigIsNotReady(t *testing.T) {
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "not-mounted", "cubestor.conf")
	_, err = newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      missing,
				CubestorCLIPath: executable,
			},
		},
	})
	if !errorsIs(err, ErrCubestorNotReady) {
		t.Fatalf("newCubestorStore error=%v, want ErrCubestorNotReady", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %q does not name the missing path %q", err, missing)
	}
}

// A cubestor.conf that exists but cannot be read (permissions, directory in
// place of a file) is a real misconfiguration and must not be mistaken for the
// benign pre-mount state.
func TestNewCubestorStoreUnreadableConfigIsFatal(t *testing.T) {
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cubestor.conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      filepath.Join(root, "cubestor.conf"),
				CubestorCLIPath: executable,
			},
		},
	})
	if err == nil {
		t.Fatal("newCubestorStore must fail when cubestor.conf is unreadable")
	}
	if errorsIs(err, ErrCubestorNotReady) {
		t.Fatalf("unreadable config reported as not-ready: %v", err)
	}
}

func TestNewCubestorStoreDefaultsToLocalAndMountedShared(t *testing.T) {
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{DataPath: root}
	cfg.Cow.Cubestor.Enable = true
	cfg.Cow.Cubestor.CubestorCLIPath = executable
	cfg.Cow.JFS.MountPath = filepath.Join(root, "jfs")

	previous := checkJFSMount
	t.Cleanup(func() { checkJFSMount = previous })
	var checked string
	checkJFSMount = func(path string) error {
		checked = path
		return nil
	}

	store, err := newCubestorStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if store.localDir != filepath.Join(root, "cubestor", "local") {
		t.Fatalf("localDir=%q", store.localDir)
	}
	if store.sharedDir != filepath.Join(root, "cubestor", "share") {
		t.Fatalf("sharedDir=%q", store.sharedDir)
	}
	if checked != store.sharedDir {
		t.Fatalf("checked mount=%q, want %q", checked, store.sharedDir)
	}
}

func TestNewCubestorStoreChecksExplicitSharedDirMount(t *testing.T) {
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	localDir := filepath.Join(root, "local")
	sharedDir := filepath.Join(root, "share")
	confPath := filepath.Join(root, "cubestor.conf")
	confBody := fmt.Sprintf("[backend]\ntype = overlay\nlocal-dir = %s\nshared-dir = %s\n", localDir, sharedDir)
	if err := os.WriteFile(confPath, []byte(confBody), 0o644); err != nil {
		t.Fatal(err)
	}

	previous := checkJFSMount
	t.Cleanup(func() { checkJFSMount = previous })
	var checked string
	mountErr := errors.New("not a juicefs mount")
	checkJFSMount = func(path string) error {
		checked = path
		return mountErr
	}

	_, err = newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      confPath,
				CubestorCLIPath: executable,
			},
		},
	})
	if !errors.Is(err, mountErr) {
		t.Fatalf("newCubestorStore error = %v, want %v", err, mountErr)
	}
	if checked != sharedDir {
		t.Fatalf("checked mount = %q, want %q", checked, sharedDir)
	}
	if _, statErr := os.Stat(sharedDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unmounted sharedDir must not be created on local disk (stat err=%v)", statErr)
	}
}

func TestNewCubestorStoreSkipsJFSMountCheckForSharedPlugin(t *testing.T) {
	for _, pluginLine := range []string{
		"shared-plugin-so = /usr/local/lib/libshared.so",
		"shared-plugin-grpc = 127.0.0.1:50051",
	} {
		t.Run(pluginLine, func(t *testing.T) {
			root := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			localDir := filepath.Join(root, "local")
			confPath := filepath.Join(root, "cubestor.conf")
			confBody := fmt.Sprintf("[backend]\ntype = overlay\nlocal-dir = %s\n%s\n", localDir, pluginLine)
			if err := os.WriteFile(confPath, []byte(confBody), 0o644); err != nil {
				t.Fatal(err)
			}

			previous := checkJFSMount
			t.Cleanup(func() { checkJFSMount = previous })
			checkJFSMount = func(path string) error {
				t.Fatalf("checkJFSMount(%q) must not run when shared plugin is configured", path)
				return nil
			}

			store, err := newCubestorStore(&Config{
				DataPath: root,
				Cow: CowInlineConfig{
					Cubestor: CowCubestorUserConfig{
						Enable:          true,
						ConfigPath:      confPath,
						CubestorCLIPath: executable,
					},
				},
			})
			if err != nil {
				t.Fatalf("newCubestorStore: %v", err)
			}
			if _, statErr := os.Stat(store.sharedDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("shared-plugin mode must not create fallback sharedDir %q (stat err=%v)", store.sharedDir, statErr)
			}
		})
	}
}

// TestCubestorSyncUsesItsOwnTimeout pins the split between the metadata
// timeout and the publish timeout: `sync` merges into the shared image and must
// not be bounded by the short metadata bound that surfaces a wedged cubestord.
func TestCubestorSyncUsesItsOwnTimeout(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	store.syncTimeout = 7 * time.Minute

	if got := store.commandTimeout([]string{"sync", "--name", "x"}); got != 7*time.Minute {
		t.Fatalf("sync timeout=%v, want %v", got, 7*time.Minute)
	}
	// Every other verb keeps the metadata bound.
	for _, args := range [][]string{
		{"create", "--size", "4096"},
		{"attach", "--name", "x"},
		{"info", "--name", "x"},
		{},
	} {
		if got := store.commandTimeout(args); got != store.timeout {
			t.Fatalf("%v timeout=%v, want %v", args, got, store.timeout)
		}
	}
}

// TestCubestorTimeoutDefaults asserts the shipped defaults: a tight bound for
// metadata commands, a minutes-scale bound for publishes.
func TestCubestorTimeoutDefaults(t *testing.T) {
	if defaultCubestorTimeout != 30*time.Second {
		t.Fatalf("defaultCubestorTimeout=%v, want 30s", defaultCubestorTimeout)
	}
	if defaultCubestorSyncTimeout != 5*time.Minute {
		t.Fatalf("defaultCubestorSyncTimeout=%v, want 5m", defaultCubestorSyncTimeout)
	}
	if defaultCubestorSyncTimeout <= defaultCubestorTimeout {
		t.Fatal("sync timeout must exceed the metadata timeout")
	}
}

func TestStoreForBackendCubestor(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	previous := localStorage
	localStorage = &local{
		config:          &Config{StorageBackend: StorageBackendCow, Cow: CowInlineConfig{Cubestor: CowCubestorUserConfig{Enable: true}}},
		cubestorManager: store,
	}
	t.Cleanup(func() { localStorage = previous })

	got, err := StoreFor("cubestor")
	if err != nil {
		t.Fatal(err)
	}
	if got != store {
		t.Fatalf("StoreFor(cubestor)=%T, want injected HybridStore", got)
	}
}

// A device served by a different cubestord must never be adopted: the export
// name collides but the bytes belong to another daemon's volume.
func TestCubestorResolveConflictingInstanceAndForeignPlugin(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	store.listenEndpoint = "127.0.0.1:10810"
	foreignDev := "/dev/ublkb7"
	localDev := "/dev/ublkb8"
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		switch dev {
		case foreignDev:
			return cubestorDeviceIdentity{
				Major: 259, Minor: 7, SysfsIno: 1007, Gen: 1,
				Frontend: "ublk", Name: "demo", Instance: "127.0.0.1:19999", SizeBytes: 8388608,
			}, nil
		case localDev:
			return cubestorDeviceIdentity{
				Major: 259, Minor: 8, SysfsIno: 1008, Gen: 2,
				Frontend: "ublk", Name: "demo", Instance: "127.0.0.1:10810", SizeBytes: 8388608,
			}, nil
		default:
			return cubestorDeviceIdentity{}, errCubestorBindingNotFound
		}
	}
	plugin := "cubestor"
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "devices" {
			return []byte("ublkb7 size 8388608 plugin " + plugin + " name demo\n"), nil
		}
		if args[0] == "attach" {
			for _, dir := range []string{store.localDir, store.sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, "demo"), cubestorTestImageData(8192), 0o600); err != nil {
					return nil, err
				}
			}
			return []byte("name demo\ndevice " + localDev + "\nsize 8388608\n"), nil
		}
		return nil, nil
	}
	if _, err := store.ResolveDevPath(context.Background(), "demo", cowKindVolume); err == nil || !strings.Contains(err.Error(), "failed identity verification") {
		t.Fatalf("expected instance mismatch, got %v", err)
	}
	if strings.Contains(strings.Join(*calls, "\n"), "attach --name demo") {
		t.Fatalf("unexpected attach on instance mismatch: %v", *calls)
	}

	plugin = "file"
	got, err := store.ResolveDevPath(context.Background(), "demo", cowKindVolume)
	if err != nil {
		t.Fatal(err)
	}
	if got != localDev {
		t.Fatalf("device=%q, want %q", got, localDev)
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "attach --name demo") {
		t.Fatalf("foreign plugin device was reused: calls=%v", *calls)
	}
}

func TestCubestorPublishesCloneNotLiveSource(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source := "tpl-tpl-x-build-rootfs"
	destination := "tpl-tpl-x-rootfs"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		for _, name := range []string{source, destination} {
			if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The source is a live export: publish must clone it and never detach it,
	// because the temporary build sandbox may still be running against it.
	// Only the freshly created clone is synced.
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			return []byte("nbd0 size 8192 plugin cubestor name " + source), nil
		case "info":
			return cubestorInfoResponse(args, 8192), nil
		}
		return []byte("ok\n"), nil
	}

	if _, err := store.CommitTemplateRootfs(context.Background(), source, "tpl-x"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if strings.Contains(joined, "detach") {
		t.Fatalf("publish detached a live source export:\n%s", joined)
	}
	cloneAt := strings.Index(joined, "clone ")
	if cloneAt < 0 {
		t.Fatalf("commit did not clone the build rootfs:\n%s", joined)
	}
	syncAt := strings.Index(joined, "sync --name "+destination)
	if syncAt < 0 || syncAt < cloneAt {
		t.Fatalf("publish must sync the clone after cloning:\n%s", joined)
	}
}

// The capture flow guarantees no writer is active during publish, so publish
// only merges without detaching or unfreezing; detaching would disrupt a
// restore path mapping the same export.
// A template's local overlay is marked as a cache only when sync succeeds.
func TestCubestorPublishTemplateMemorySkipsMarkSharedWhenSyncFails(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-tpl-unpublished-memory"
	if err := os.WriteFile(filepath.Join(store.localDir, name), cubestorTestImageData(8192), 0o600); err != nil {
		t.Fatal(err)
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		if cubestorTestArgs(args)[0] == "sync" {
			return []byte("sync failed"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	if err := store.PublishTemplateMemory(context.Background(), name); err == nil {
		t.Fatal("failed sync must return an error")
	}
	if joined := strings.Join(*calls, "\n"); strings.Contains(joined, "mark-shared") {
		t.Fatalf("must not mark-shared after failed sync:\n%s", joined)
	}
}

func TestCubestorPublishTemplateMemoryMarksShared(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-tpl-published-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		return []byte("ok\n"), nil
	}

	if err := store.PublishTemplateMemory(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	syncAt := strings.Index(joined, "sync --name "+name)
	markAt := strings.Index(joined, "mark-shared --name "+name)
	if syncAt < 0 || markAt < 0 || markAt < syncAt {
		t.Fatalf("mark must follow the sync:\n%s", joined)
	}
	if strings.Contains(joined, "attach") || strings.Contains(joined, "detach") {
		t.Fatalf("publishing must not touch devices:\n%s", joined)
	}
}

// A vanished object is not a failure: the template was deleted under us and
// there is nothing left to mark.
func TestCubestorPublishTemplateMemoryToleratesMissingObjectOnMark(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	name := "tpl-tpl-gone-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "mark-shared" {
			return cubestorTestJSONError(cubestorErrVolumeNotFound, "mark-shared", "open "+filepath.Join(store.localDir, name)+": No such file or directory"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	if err := store.PublishTemplateMemory(context.Background(), name); err != nil {
		t.Fatalf("a deleted object must not fail the publish: %v", err)
	}
}

func TestCubestorPublishTemplateMemoryDoesNotTouchDevice(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-tpl-published-memory"
	cubestorTestImages(t, name, 8192, store.localDir, store.sharedDir)
	store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		trimmed := cubestorTestArgs(args)
		switch trimmed[0] {
		case "devices":
			return []byte("nbd4 size 8192 plugin cubestor name " + name), nil
		}
		return []byte("ok\n"), nil
	}

	if err := store.PublishTemplateMemory(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "sync --name "+name) {
		t.Fatalf("template publish must merge the local overlay:\n%s", joined)
	}
	for _, forbidden := range []string{"detach", "attach", "devices"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("publish must not %q:\n%s", forbidden, joined)
		}
	}
}

func TestCubestorCommitTemplateMemoryLeavesLiveSourceAttached(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source := "sb-demo-memory"
	destination := "tpl-tpl-x-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		for _, name := range []string{source, destination} {
			if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			return []byte("nbd2 size 8192 plugin cubestor name " + source), nil
		case "attach":
			return []byte("name " + destination + "\ndevice /dev/nbd3\nsize 8192\n"), nil
		case "info":
			return cubestorInfoResponse(args, 8192), nil
		}
		return []byte("ok\n"), nil
	}

	if _, err := store.CommitTemplateMemory(context.Background(), source, "tpl-x", 8192); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	for _, forbidden := range []string{"detach", "sync "} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("memory commit must not %q the running source:\n%s", forbidden, joined)
		}
	}
}

// A template's memory image must reach the shared store before the template is
// announced READY. Without this the data lived only in this node's local XFS
// overlay (shared block_count was 0), so a peer cloning the template read an
// empty image and a restart on a node without that overlay booted zeroed memory.
func TestCubestorPublishTemplateMemoryMergesIntoShared(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-tpl-x-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			return nil, nil // the template path detaches before publishing
		case "info":
			return []byte("flags clean\ngeneration 1\n"), nil
		}
		return []byte("ok\n"), nil
	}

	if err := store.PublishTemplateMemory(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "sync --name "+name) {
		t.Fatalf("template memory was not published to the shared store:\n%s", joined)
	}
	for _, forbidden := range []string{"detach", "attach"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("publishing template memory must not %q:\n%s", forbidden, joined)
		}
	}
}

// Deactivation must NOT publish inline: the merge is a whole-overlay copy that
// made snapshot latency 64% worse (1960ms of 3042ms) and it has to take an
// exclusive lock, so it belongs to the background publisher. This test pins
// that deactivate only detaches: detach carries the flush itself.
func TestCubestorDeactivateDoesNotPublishInline(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-tpl-x-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.ownedDevice = map[string]string{name: "/dev/nbd2"}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "devices" {
			return []byte("nbd2 size 8192 plugin cubestor name " + name), nil
		}
		return []byte("ok\n"), nil
	}

	if err := store.DeactivateByKind(context.Background(), name, cowKindVolume); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if strings.Contains(joined, "sync ") {
		t.Fatalf("deactivate must not sync inline; the publisher owns that:\n%s", joined)
	}
	if !strings.Contains(joined, "detach --name "+name) {
		t.Fatalf("deactivate must detach:\n%s", joined)
	}
	if strings.Contains(joined, "flush --device /dev/nbd2") {
		t.Fatalf("deactivate must not issue a redundant flush before detach:\n%s", joined)
	}
}

// Capture finalization detaches the snapshot memory device immediately so
// captured/paused snapshots do not leak kernel NBD/NVMe slots and cubestord
// FDs while keeping the local overlay warm for background `sync` and future
// restores.
func TestCubestorDeactivateByKindDetachesSnapshotDevice(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	name := "tpl-snap-x-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0600); err != nil {
			t.Fatal(err)
		}
	}
	attached := true
	store.rememberDevice(name, "/dev/nbd2")
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			if attached {
				return []byte("nbd2 size 8192 plugin cubestor name " + name), nil
			}
			return nil, nil
		case "detach":
			if !attached {
				return cubestorTestJSONError(cubestorErrDeviceNotAttached, "detach", "no attached device for export '"+name+"'"), errors.New("exit status 1")
			}
			attached = false
			return []byte("ok\n"), nil
		case "attach":
			attached = true
			return []byte("device /dev/nbd2\n"), nil
		}
		return []byte("ok\n"), nil
	}
	if err := store.DeactivateByKind(context.Background(), name, cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "detach --name "+name) {
		t.Fatalf("capture finalization must detach device:\n%s", joined)
	}
	for _, forbidden := range []string{"seal", "sync", "flush"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("capture finalization must not run %q:\n%s", forbidden, joined)
		}
	}
	if store.ownsDevice(name) {
		t.Fatal("finalization must forget the detached device")
	}
	// Repeating DeactivateByKind on an already-detached export is a no-op.
	*calls = nil
	if err := store.DeactivateByKind(context.Background(), name, cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0] != "detach --name "+name {
		t.Fatalf("unexpected repeated deactivation calls: %v", *calls)
	}
	// Background publish still syncs the detached local overlay cleanly.
	*calls = nil
	if err := store.publishVolume(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(*calls, "\n")
	if !strings.Contains(joined, "sync --name "+name) {
		t.Fatalf("publish must sync the object: %s", joined)
	}
	if strings.Contains(joined, "seal") || strings.Contains(joined, "flush") {
		t.Fatalf("publish must not seal or flush: %s", joined)
	}
	// A subsequent restore re-attaches on demand.
	*calls = nil
	if dev, err := store.ResolveSnapshotMemory(context.Background(), name, cowKindSnapshot); err != nil || dev != "/dev/nbd2" {
		t.Fatalf("restore did not re-attach device: %s %v", dev, err)
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "attach --name "+name) {
		t.Fatalf("restore after detach must re-attach:\n%s", strings.Join(*calls, "\n"))
	}
}

func TestCubestorDetachErrorPreservesOwnershipAndBlocksDelete(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-snap-detach-err-memory"
	cubestorTestImages(t, name, 8192, store.localDir, store.sharedDir)
	store.rememberDevice(name, "/dev/nbd5")
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		switch cubestorTestArgs(args)[0] {
		case "devices":
			return []byte("nbd5 size 8192 plugin cubestor name " + name + "\n"), nil
		case "detach":
			return []byte("detach /dev/nbd5: I/O error"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}
	err := store.DeactivateByKind(context.Background(), name, cowKindSnapshot)
	if err == nil || !strings.Contains(err.Error(), "detach --name "+name) {
		t.Fatalf("expected detach error, got %v", err)
	}

	// An unstructured or non-DEVICE_NOT_ATTACHED detach error must not permit deletion.
	if !store.ownsDevice(name) {
		t.Fatal("failed detach dropped ownership")
	}
	*calls = nil
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		return cubestorTestJSONError("DAEMON_UNAVAILABLE", "detach", "connect to cubestord failed"), errors.New("exit status 1")
	}
	if err := store.DeleteByKind(context.Background(), name, cowKindSnapshot); err == nil || !store.ownsDevice(name) || len(*calls) != 1 || (*calls)[0] != "detach --name "+name {
		t.Fatalf("unexpected delete after failed detach: err=%v calls=%v", err, *calls)
	}
}

func TestCubestorDeactivateDetachesUnownedDeviceWithMissingBackingFiles(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-snap-deleted-remote-memory"
	// Neither localDir/<name> nor sharedDir/<name> exists (e.g. deleted by
	// another node while Cubelet restarted and lost ownedDevice state).
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		if cubestorTestArgs(args)[0] == "devices" {
			return []byte("nbd7 size 8192 plugin cubestor name " + name), nil
		}
		return []byte("ok\n"), nil
	}

	if err := store.DeactivateByKind(context.Background(), name, cowKindSnapshot); err != nil {
		t.Fatalf("DeactivateByKind on unowned deleted backing failed: %v", err)
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "detach --name "+name) {
		t.Fatalf("expected detach for unowned orphaned device, calls=%v", *calls)
	}
}

// publishVolume is what the background publisher runs: merge local into shared.
// It must NOT detach: the same object name is what a restore attaches right
// before the shim mmaps it, so detaching whatever findDevice returns destroyed a
// live restore (GuestMemoryRegion(MappingPastEof) on the freshly opened device).
// It must NOT re-attach either: an attached export after the snapshot RPC
// returns races delete/GC and surfaces as "cubestorcli delete ... is in use".
func TestCubestorPublishVolumeNeverDetachesOrReattaches(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-snap-x-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			return nil, nil // nothing attached: the snapshot path already detached
		case "info":
			return []byte("flags clean\ngeneration 1\n"), nil
		}
		return []byte("ok\n"), nil
	}

	if err := store.publishVolume(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "sync --name "+name) {
		t.Fatalf("publish must sync:\n%s", joined)
	}
	for _, forbidden := range []string{"detach", "attach", "seal", "flush"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("publish must not %q:\n%s", forbidden, joined)
		}
	}
}

// Attached objects publish without inspecting or touching devices.
func TestCubestorPublishVolumeAllowsAttachedSnapshot(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-snap-busy-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "devices" {
			return []byte("nbd5 size 8192 plugin cubestor name " + name), nil
		}
		return []byte("ok\n"), nil
	}

	err := store.publishVolume(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	for _, forbidden := range []string{"detach", "devices"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("publish must not %q:\n%s", forbidden, joined)
		}
	}
}

// cubestorcli sync dies with "<path> is in use" when another export holds the
// lock. That has to be recognised as busy rather than as a broken package.
func TestCubestorPublishVolumeTreatsLockContentionAsBusy(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	name := "tpl-snap-contended-memory"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		switch args[0] {
		case "sync":
			return cubestorTestJSONError(cubestorErrVolumeBusy, "sync", store.localDir+"/"+name+" is in use"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	err := store.publishVolume(context.Background(), name)
	if !errors.Is(err, errCubestorPublishBusy) {
		t.Fatalf("publish error=%v, want busy", err)
	}
	if !isCubestorErrorCode(err, cubestorErrVolumeBusy) {
		t.Fatalf("publish error lost underlying VOLUME_BUSY: %v", err)
	}
}

func TestCubestorPublishVolumeFencesSameNameThroughSync(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	name := "tpl-snap-fenced-memory"
	syncStarted := make(chan struct{})
	releaseSync := make(chan struct{})
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		switch args[0] {
		case "sync":
			close(syncStarted)
			<-releaseSync
		}
		return []byte("ok\n"), nil
	}

	published := make(chan error, 1)
	go func() { published <- store.publishVolume(context.Background(), name) }()
	select {
	case <-syncStarted:
	case <-time.After(time.Second):
		t.Fatal("publisher did not reach sync")
	}

	lockAcquired := make(chan struct{})
	go func() {
		unlock := store.nameLocks.lock(name)
		close(lockAcquired)
		unlock()
	}()
	select {
	case <-lockAcquired:
		t.Fatal("same-name operation entered while publish sync was running")
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseSync)
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	select {
	case <-lockAcquired:
	case <-time.After(time.Second):
		t.Fatal("same-name operation remained fenced after publish completed")
	}
}

func TestCubestorDeactivateSkipsPublishForSandboxVolumes(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "sb-demo-rootfs-gen0"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store.ownedDevice = map[string]string{name: "/dev/nbd3"}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "devices" {
			return []byte("nbd3 size 8192 plugin cubestor name " + name), nil
		}
		return []byte("ok\n"), nil
	}

	if err := store.DeactivateByKind(context.Background(), name, cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	for _, call := range *calls {
		if strings.HasPrefix(call, "sync ") {
			t.Fatalf("sandbox volume must not be synced on deactivate: %v", *calls)
		}
	}
}

func TestCubestorConcurrentCreateIsNotSerialized(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	// Each cubestorcli create blocks until released, so the test can prove that
	// unrelated names make progress at the same time. With the previous
	// store-wide mutex the second create could not even start, which is what
	// made template start (create rootfs + memory per sandbox) scale linearly
	// worse with concurrency.
	const concurrent = 4
	started := make(chan string, concurrent)
	release := make(chan struct{})
	var once sync.Once

	store.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		switch args[0] {
		case "create":
			name := args[len(args)-1]
			started <- name
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			for _, dir := range []string{store.localDir, store.sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
					return nil, err
				}
			}
		case "prepare":
			for _, dir := range []string{store.localDir, store.sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, args[len(args)-1]), cubestorTestImageData(8192), 0o600); err != nil {
					return nil, err
				}
			}
		case "attach":
			name := args[len(args)-1]
			return []byte("name " + name + "\ndevice /dev/nbd7\nsize 8192\n"), nil
		case "devices":
			return nil, nil
		}
		return []byte("ok\n"), nil
	}

	var wg sync.WaitGroup
	for i := 0; i < concurrent; i++ {
		name := fmt.Sprintf("tpl-concurrent-%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.create(context.Background(), name, 8192, cowKindVolume); err != nil {
				t.Errorf("create %s: %v", name, err)
			}
		}()
	}

	for i := 0; i < concurrent; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			once.Do(func() { close(release) })
			wg.Wait()
			t.Fatalf("only %d/%d creates started concurrently; creates are serialized", i, concurrent)
		}
	}
	once.Do(func() { close(release) })
	wg.Wait()
}

func TestCubestorConcurrentSameNameCreateOnlyOneWins(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	name := "tpl-same-name"
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "create":
			for _, dir := range []string{store.localDir, store.sharedDir} {
				if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
					return nil, err
				}
			}
		case "prepare":
			// create already produced both sides, so nothing to materialize.
		case "attach":
			return []byte("name " + name + "\ndevice /dev/nbd7\nsize 8192\n"), nil
		case "devices":
			return nil, nil
		}
		return []byte("ok\n"), nil
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	created, existed := 0, 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.create(context.Background(), name, 8192, cowKindVolume)
			mu.Lock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, ErrCowObjectAlreadyExists):
				existed++
			default:
				t.Errorf("unexpected create error: %v", err)
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if created != 1 || existed != 3 {
		t.Fatalf("created=%d existed=%d, want exactly one winner", created, existed)
	}
}

// Publishing must only ever touch the snapshot's own volumes. The volumes a
// running VM depends on -- its sb-<id>-rootfs-genN and the template's
// tpl-<id>-memory -- must never be detached by the publisher, or the VM loses
// its backing device while it is still running.
func TestCubestorPublishTargetsOnlySnapshotOwnedVolumes(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	if err := WriteSnapshotCatalogFor(cow.BackendCubestor, &SnapshotCatalogEntry{
		SnapshotID:   "snap-owned",
		SnapshotPath: filepath.Join(store.sharedDir, "snap-owned"),
		RootfsVol:    "tpl-snap-owned-rootfs",
		RootfsKind:   cowKindSnapshot,
		MemoryVol:    "tpl-snap-owned-memory",
		MemoryKind:   cowKindSnapshot,
	}); err != nil {
		t.Fatal(err)
	}

	names, err := cubestorPackageObjectNames(context.Background(), "snap-owned")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tpl-snap-owned-rootfs", "tpl-snap-owned-memory"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("package volumes=%v, want %v", names, want)
	}
	for _, name := range names {
		if strings.HasPrefix(name, "sb-") {
			t.Fatalf("publisher must never receive a live sandbox volume: %s", name)
		}
	}
}

func TestCubestorClosePreservesAttachedDevices(t *testing.T) {
	t.Parallel()
	var nilStore *HybridStore
	if err := nilStore.Close(context.Background()); err != nil {
		t.Fatalf("nil Close error=%v", err)
	}

	store, calls := newFakeCubestorStore(t)
	store.ownedDevice = map[string]string{
		"tpl-a-memory":    "/dev/nvme0n1",
		"sb-1-rootfs-gen": "/dev/nvme1n1",
	}
	store.bindings = map[string]cubestorDeviceIdentity{
		"tpl-a-memory": {Major: 259, Minor: 0, SysfsIno: 100, Gen: 1, Frontend: "nvme", Name: "tpl-a-memory", Instance: "127.0.0.1:4420"},
	}
	store.unattached = map[string]bool{"sb-2-rootfs-gen": true}

	if err := store.Close(context.Background()); err != nil {
		t.Fatalf("Close error=%v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("Close must not detach or invoke cubestorcli while live sandboxes may still use devices:\n%s", strings.Join(*calls, "\n"))
	}
	if len(store.ownedDevice) != 0 || len(store.unattached) != 0 || len(store.bindings) != 0 {
		t.Fatalf("in-memory tracking not cleared after Close: owned=%v unattached=%v bindings=%v", store.ownedDevice, store.unattached, store.bindings)
	}
}

func TestLocalClosePreservesCubestorDevicesAndClearsManager(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	store.ownedDevice = map[string]string{"sb-live-rootfs-gen0": "/dev/nvme1n1"}
	l := &local{cubestorManager: store}

	if err := l.Close(); err != nil {
		t.Fatalf("local.Close error=%v", err)
	}
	if l.cubestorManager != nil {
		t.Fatal("cubestor manager was not cleared")
	}
	if len(*calls) != 0 {
		t.Fatalf("local.Close must not detach cubestor devices on Cubelet shutdown:\n%s", strings.Join(*calls, "\n"))
	}
}

func TestCubestorRestartRediscoversSurvivingDevices(t *testing.T) {
	t.Parallel()
	storeBefore, callsBefore := newFakeCubestorStore(t)
	storeBefore.ownedDevice = map[string]string{
		"tpl-a-memory":        "/dev/nvme0n1",
		"sb-live-rootfs-gen0": "/dev/nvme1n1",
	}
	if err := storeBefore.Close(context.Background()); err != nil {
		t.Fatalf("Close error=%v", err)
	}
	if len(*callsBefore) != 0 {
		t.Fatalf("Close unexpectedly invoked cubestorcli:\n%s", strings.Join(*callsBefore, "\n"))
	}

	// Simulate a restarted Cubelet with empty in-memory maps while the kernel
	// NVMe devices from before the restart are still attached.
	storeAfter, callsAfter := newFakeCubestorStore(t)
	storeAfter.socketPath = "127.0.0.1:4420"
	attached := map[string]string{
		"tpl-a-memory":        "/dev/nvme0n1",
		"sb-live-rootfs-gen0": "/dev/nvme1n1",
	}
	storeAfter.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*callsAfter = append(*callsAfter, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			var lines []string
			for name, dev := range attached {
				lines = append(lines, fmt.Sprintf("%s size 1073741824 plugin cubestor name %s", filepath.Base(dev), name))
			}
			return []byte(strings.Join(lines, "\n") + "\n"), nil
		case "detach":
			delete(attached, args[2])
			return []byte("ok\n"), nil
		case "delete":
			return []byte("ok\n"), nil
		default:
			t.Fatalf("unexpected cubestorcli command after restart: %v", args)
			return nil, nil
		}
	}

	gotMemDev, err := storeAfter.ResolveSnapshotMemory(context.Background(), "tpl-a-memory", cowKindSnapshot)
	if err != nil {
		t.Fatalf("ResolveSnapshotMemory after restart failed: %v", err)
	}
	if gotMemDev != "/dev/nvme0n1" {
		t.Fatalf("ResolveSnapshotMemory=%q, want /dev/nvme0n1", gotMemDev)
	}
	if err := storeAfter.DeleteByKind(context.Background(), "sb-live-rootfs-gen0", cowKindSnapshot); err != nil {
		t.Fatalf("DeleteByKind after restart failed: %v", err)
	}

	joined := strings.Join(*callsAfter, "\n")
	if strings.Contains(joined, "attach ") {
		t.Fatalf("restarted store must reuse existing attachment instead of re-attaching:\n%s", joined)
	}
	if !strings.Contains(joined, "detach --name sb-live-rootfs-gen0") {
		t.Fatalf("restarted store did not rediscover and detach surviving sandbox rootfs:\n%s", joined)
	}
	if _, stillAttached := attached["tpl-a-memory"]; !stillAttached {
		t.Fatal("template memory device should remain attached after deleting one sandbox")
	}
}

func TestCubestorMetricsContainCommonKeys(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	if err := os.WriteFile(filepath.Join(store.localDir, "local"), []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.sharedDir, "shared"), []byte("12345678"), 0o600); err != nil {
		t.Fatal(err)
	}

	metrics, err := store.GetMetrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range cowMetricKeys {
		if _, ok := metrics[key]; !ok {
			t.Fatalf("missing metric %q: %v", key, metrics)
		}
	}
	if metrics["used_bytes"] != 4 || metrics["volume_count"] != 1 || metrics["local_objects"] != 1 {
		t.Fatalf("unexpected metrics: %v", metrics)
	}
}

func TestInspectHybridMissingObject(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	// Nothing is written into local-dir or shared-dir, so the header read fails
	// with ENOENT -- the same signal the old `size` probe produced.
	previous := localStorage
	localStorage = &local{
		config:          &Config{StorageBackend: StorageBackendCow, Cow: CowInlineConfig{Cubestor: CowCubestorUserConfig{Enable: true}}},
		cubestorManager: store,
	}
	t.Cleanup(func() { localStorage = previous })

	statuses, err := InspectObjectsFor(context.Background(), cow.BackendCubestor, []CowObjectRef{{
		Name: "missing", Kind: cowKindVolume,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Exists {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
}

// Hybrid device paths are transient: /dev/nbdN gets reused, so a recorded path
// can later belong to a different object. refreshCowPaths must therefore drop
// them and let the live request resolve only what it needs, rather than
// re-attaching every recorded volume (which would exhaust the device pool).
func TestRefreshCowPathsClearsHybridDevicePaths(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	l := &local{
		config: &Config{
			StorageBackend: StorageBackendCow,
			Cow:            CowInlineConfig{Cubestor: CowCubestorUserConfig{Enable: true}},
		},
		cubestorManager: store,
	}
	info := &StorageInfo{
		Backend: cow.BackendCubestor,
		Volumes: map[string]*BackendFileInfo{
			"root": {
				VolumeName: "sb-restart-rootfs-gen0",
				Kind:       cowKindSnapshot,
				FilePath:   "/dev/nbd7",
			},
		},
	}

	if err := l.refreshCowPaths(info); err != nil {
		t.Fatal(err)
	}
	if got := info.Volumes["root"].FilePath; got != "" {
		t.Fatalf("stale device path=%q, want it cleared", got)
	}
	if len(*calls) != 0 {
		t.Fatalf("refresh must not touch the device pool: %v", *calls)
	}
}

func errorsIs(err, target error) bool {
	return errors.Is(err, target)
}

func TestCubestorCloneReturnsSizeAndSkipsFreshDeviceDiscovery(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	ctx := context.Background()
	if _, err := store.ResolveDevPath(ctx, "source", cowKindVolume); err != nil {
		t.Fatal(err)
	}
	volume, err := store.clone(ctx, "source", "destination", cowKindSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if volume.SizeBytes == 0 {
		t.Fatal("clone returned no size")
	}
	before := len(*calls)
	if err := store.DeactivateByKind(ctx, "destination", cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != before {
		t.Fatalf("fresh unattached object invoked CLI: %v", (*calls)[before:])
	}
	if _, err := store.ResolveDevPath(ctx, "destination", cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	for _, call := range (*calls)[before:] {
		if call == "devices" {
			t.Fatal("fresh attach enumerated devices")
		}
	}
	store.devMu.Lock()
	fresh := store.unattached["destination"]
	store.devMu.Unlock()
	if fresh {
		t.Fatal("attached object retained unattached state")
	}
}

// A failed merge must surface as a publish error so Master keeps the package in
// progress, and a retry has to run the sync again.
func TestCubestorPublishFailureIsReportedAndRetried(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	name := "tpl-snap-pending-memory"
	for _, dir := range []string{s.localDir, s.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := s.run
	fail := true
	s.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		if len(args) >= 1 && args[0] == "sync" && fail {
			return nil, errors.New("injected publish failure")
		}
		return base(ctx, path, args...)
	}
	if err := s.publishVolume(context.Background(), name); err == nil {
		t.Fatal("expected publish failure")
	}
	fail = false
	if err := s.publishVolume(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || !strings.HasPrefix((*calls)[0], "sync ") {
		t.Fatalf("publish must retry the merge: %v", *calls)
	}
}

// cubestorcli refuses to republish a volume that is already synced/full with
// VOLUME_ALREADY_SYNCED. That is the desired end state, so a background retry
// must not report failure.
func TestCubestorPublishTreatsAlreadyFullAsSuccess(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	name := "tpl-snap-done-memory"
	cubestorTestImages(t, name, 8192, s.localDir, s.sharedDir)
	s.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		trimmed := cubestorTestArgs(args)
		if len(trimmed) >= 1 && trimmed[0] == "sync" {
			return cubestorTestJSONError(cubestorErrVolumeAlreadySynced, "sync", "/x/"+name+" is already synced"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}
	if err := s.publishVolume(context.Background(), name); err != nil {
		t.Fatalf("already-published baseline must not fail: %v", err)
	}
	if err := s.syncToShared(context.Background(), name); err != nil {
		t.Fatalf("syncToShared must treat VOLUME_ALREADY_SYNCED as success: %v", err)
	}
}

// When the local overlay is absent and `sync` fails, publishVolume may succeed
// only if the shared layer already holds a FULL image. An uninitialized/empty
// or missing shared image must surface the sync failure so callers never mark
// an unpublished package or template READY.
func TestCubestorPublishMissingLocalVerifiesSharedFull(t *testing.T) {
	t.Parallel()
	syncErr := errors.New("exit status 1")

	cases := []struct {
		name      string
		syncOut   []byte
		infoOut   string
		infoErr   error
		wantError bool
	}{
		{
			name:    "shared image is full",
			syncOut: cubestorTestJSONError(cubestorErrVolumeNotFound, "sync", "open local: No such file or directory"),
			infoOut: `layer local
state absent
layer shared
state present
file /shared/tpl-snap-gone-memory
virtual_size 8192
flags clean full
`,
			wantError: false,
		},
		{
			name:    "shared image exists but is not full",
			syncOut: cubestorTestJSONError(cubestorErrVolumeNotFound, "sync", "open local: No such file or directory"),
			infoOut: `layer local
state absent
layer shared
state present
file /shared/tpl-snap-gone-memory
virtual_size 8192
flags clean
`,
			wantError: true,
		},
		{
			name:      "shared image missing",
			syncOut:   cubestorTestJSONError(cubestorErrVolumeNotFound, "sync", "open local: No such file or directory"),
			infoOut:   string(cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: tpl-snap-gone-memory not found")),
			infoErr:   errors.New("exit status 1"),
			wantError: true,
		},
		{
			name:      "shared image info command fails",
			syncOut:   cubestorTestJSONError(cubestorErrVolumeNotFound, "sync", "open local: No such file or directory"),
			infoOut:   string(cubestorTestJSONError("IO_ERROR", "info", "i/o error")),
			infoErr:   errors.New("exit status 1"),
			wantError: true,
		},
		{
			name:    "metadata mismatch does not recover even when shared is full",
			syncOut: cubestorTestJSONError("METADATA_MISMATCH", "sync", "metadata mismatch"),
			infoOut: `layer local
state absent
layer shared
state present
file /shared/tpl-snap-gone-memory
virtual_size 8192
flags clean full
`,
			wantError: true,
		},
		{
			name:    "unknown code does not recover even when shared is full",
			syncOut: cubestorTestJSONError("FUTURE_CODE", "sync", "unknown error"),
			infoOut: `layer local
state absent
layer shared
state present
file /shared/tpl-snap-gone-memory
virtual_size 8192
flags clean full
`,
			wantError: true,
		},
		{
			name:    "unsupported version does not recover even when shared is full",
			syncOut: []byte(`{"version":2,"code":"VOLUME_NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"sync","message":"missing"}` + "\n"),
			infoOut: `layer local
state absent
layer shared
state present
file /shared/tpl-snap-gone-memory
virtual_size 8192
flags clean full
`,
			wantError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, calls := newFakeCubestorStore(t)
			name := "tpl-snap-gone-memory"
			// Intentionally do NOT create localDir/name so snapshotGoneFromLocal is true.
			s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				*calls = append(*calls, cubestorTestCLI(args))
				trimmed := cubestorTestArgs(args)
				switch trimmed[0] {
				case "sync":
					return tc.syncOut, syncErr
				case "info":
					return []byte(tc.infoOut), tc.infoErr
				}
				return []byte("ok\n"), nil
			}

			err := s.publishVolume(context.Background(), name)
			if tc.wantError {
				if err == nil {
					t.Fatalf("publishVolume succeeded when shared image was not FULL (calls=%v)", *calls)
				}
			} else if err != nil {
				t.Fatalf("publishVolume failed despite FULL shared image: %v (calls=%v)", err, *calls)
			}

			// PublishTemplateMemory must mirror the same verdict and skip mark-shared on error.
			*calls = nil
			err = s.PublishTemplateMemory(context.Background(), name)
			if tc.wantError {
				if err == nil {
					t.Fatalf("PublishTemplateMemory succeeded when shared image was not FULL (calls=%v)", *calls)
				}
				if strings.Contains(strings.Join(*calls, "\n"), "mark-shared") {
					t.Fatalf("PublishTemplateMemory must not mark-shared on failure: %v", *calls)
				}
			} else if err != nil {
				t.Fatalf("PublishTemplateMemory failed despite FULL shared image: %v (calls=%v)", err, *calls)
			}
		})
	}
}

func TestCubestorCloneFollowFlags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name         string
		source       string
		wantContains string
		wantNoFollow bool
		invoke       func(s *HybridStore) error
	}{
		{
			name:         "snapshot rootfs omits follow because live sandbox keeps writing",
			source:       "sb-live-rootfs-gen0",
			wantContains: "clone --readonly --type snapshot sb-live-rootfs-gen0 tpl-snap-live-rootfs",
			wantNoFollow: true,
			invoke: func(s *HybridStore) error {
				_, err := s.CommitSnapshotRootfs(ctx, "sb-live-rootfs-gen0", "snap-live", false)
				return err
			},
		},
		{
			name:         "pause rootfs passes follow true",
			source:       "sb-paused-rootfs-gen0",
			wantContains: "clone --follow true --readonly --type checkpoint sb-paused-rootfs-gen0 tpl-snap-paused-rootfs",
			invoke: func(s *HybridStore) error {
				_, err := s.CommitSnapshotRootfs(ctx, "sb-paused-rootfs-gen0", "snap-paused", true)
				return err
			},
		},
		{
			name:         "default snapshot memory passes follow true with snapshot type",
			source:       "tpl-base-memory",
			wantContains: "clone --follow true --type snapshot tpl-base-memory tpl-snap-mem-memory",
			invoke: func(s *HybridStore) error {
				_, err := s.CommitTemplateMemory(ctx, "tpl-base-memory", "snap-mem", 8192)
				return err
			},
		},
		{
			name:         "pause memory propagates checkpoint type from context",
			source:       "tpl-base-memory",
			wantContains: "clone --follow true --type checkpoint tpl-base-memory tpl-pause-mem-memory",
			invoke: func(s *HybridStore) error {
				pauseCtx := WithCubestorVolumeType(ctx, CubestorVolumeTypeCheckpoint)
				_, err := s.CommitTemplateMemory(pauseCtx, "tpl-base-memory", "pause-mem", 8192)
				return err
			},
		},
		{
			name:         "template memory propagates template type from context",
			source:       "tpl-base-memory",
			wantContains: "clone --follow true --type template tpl-base-memory tpl-tpl-mem-memory",
			invoke: func(s *HybridStore) error {
				tplCtx := WithCubestorVolumeType(ctx, CubestorVolumeTypeTemplate)
				_, err := s.CommitTemplateMemory(tplCtx, "tpl-base-memory", "tpl-mem", 8192)
				return err
			},
		},
		{
			name:         "restore and create rootfs pass follow true",
			source:       "tpl-snap-src-rootfs",
			wantContains: "clone --follow true --type temporary tpl-snap-src-rootfs sb-sb1-rootfs-gen0",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateSandboxRootfsFromTemplate(ctx, "sb1", "snap-src", 0, 8192)
				return err
			},
		},
		{
			name:         "template build rootfs omits follow because legacy capture resumes build VM",
			source:       "tpl-tpl1-build-rootfs",
			wantContains: "clone --readonly --type template tpl-tpl1-build-rootfs tpl-tpl1-rootfs",
			wantNoFollow: true,
			invoke: func(s *HybridStore) error {
				cubestorTestImages(t, "tpl-tpl1-rootfs", 8192, s.sharedDir)
				_, err := s.CommitTemplateRootfs(ctx, "tpl-tpl1-build-rootfs", "tpl1")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, calls := newFakeCubestorStore(t)
			cubestorTestImages(t, tc.source, 8192, store.localDir, store.sharedDir)
			if err := tc.invoke(store); err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(*calls, "\n")
			if !strings.Contains(joined, tc.wantContains) {
				t.Fatalf("missing expected clone command %q in:\n%s", tc.wantContains, joined)
			}
			if tc.wantNoFollow && strings.Contains(joined, "--follow") {
				t.Fatalf("unexpected --follow flag in:\n%s", joined)
			}
		})
	}
}

func assertCubestorSingleAttach(t *testing.T, calls []string, want string) {
	t.Helper()
	var operations []string
	for _, call := range calls {
		switch strings.Fields(call)[0] {
		case "prepare", "attach", "set-local-flags", "seal":
			operations = append(operations, call)
		}
	}
	if !slices.Equal(operations, []string{want}) {
		t.Fatalf("expected only %q, got %v", want, operations)
	}
}

func TestCubestorLocalPolicyFlags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("clone missing immutable rootfs source prepares readonly and reclaimable", func(t *testing.T) {
		t.Parallel()
		store, calls := newFakeCubestorStore(t)
		cubestorTestImages(t, "tpl-src-rootfs", 8192, store.sharedDir)

		if _, err := store.CreateSandboxRootfsFromTemplate(ctx, "sb1", "src", 0, 8192); err != nil {
			t.Fatalf("CreateSandboxRootfsFromTemplate failed: %v", err)
		}
		joined := strings.Join(*calls, "\n")
		wantPrepare := "prepare --name tpl-src-rootfs --readonly --reclaimable"
		wantClone := "clone --follow true --type temporary tpl-src-rootfs sb-sb1-rootfs-gen0"
		prepIdx := strings.Index(joined, wantPrepare)
		cloneIdx := strings.Index(joined, wantClone)
		if prepIdx < 0 || cloneIdx < 0 || prepIdx > cloneIdx {
			t.Fatalf("expected %q before %q in:\n%s", wantPrepare, wantClone, joined)
		}
	})

	t.Run("clone missing immutable memory source prepares readonly and reclaimable while dest stays writable", func(t *testing.T) {
		t.Parallel()
		store, calls := newFakeCubestorStore(t)
		cubestorTestImages(t, "tpl-base-memory", 8192, store.sharedDir)

		if _, err := store.CommitTemplateMemory(ctx, "tpl-base-memory", "snap1", 8192); err != nil {
			t.Fatalf("CommitTemplateMemory failed: %v", err)
		}
		joined := strings.Join(*calls, "\n")
		wantPrepare := "prepare --name tpl-base-memory --readonly --reclaimable"
		wantClone := "clone --follow true --type snapshot tpl-base-memory tpl-snap1-memory"
		prepIdx := strings.Index(joined, wantPrepare)
		cloneIdx := strings.Index(joined, wantClone)
		if prepIdx < 0 || cloneIdx < 0 || prepIdx > cloneIdx {
			t.Fatalf("expected %q before %q in:\n%s", wantPrepare, wantClone, joined)
		}
	})

	t.Run("clone existing local immutable source leaves local flags untouched", func(t *testing.T) {
		t.Parallel()
		store, calls := newFakeCubestorStore(t)
		cubestorTestImages(t, "tpl-src-rootfs", 8192, store.localDir, store.sharedDir)

		if _, err := store.CreateSandboxRootfsFromTemplate(ctx, "sb2", "src", 0, 8192); err != nil {
			t.Fatalf("CreateSandboxRootfsFromTemplate failed: %v", err)
		}
		joined := strings.Join(*calls, "\n")
		if strings.Contains(joined, "prepare ") || strings.Contains(joined, "set-local-flags") {
			t.Fatalf("existing local source must not be re-prepared or mutated:\n%s", joined)
		}
	})

	t.Run("read-only attach failure never retries without flags", func(t *testing.T) {
		t.Parallel()
		store, calls := newFakeCubestorStore(t)
		base := store.run
		store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
			if bare := cubestorTestArgs(args); bare[0] == "attach" {
				*calls = append(*calls, cubestorTestCLI(args))
				return nil, errors.New("marking failed")
			}
			return base(ctx, path, args...)
		}
		if _, err := store.ResolveReadOnlyDevPath(ctx, "tpl-src-memory", cowKindSnapshot); err == nil {
			t.Fatal("expected attach error")
		}
		assertCubestorSingleAttach(t, *calls, "attach --readonly --reclaimable --name tpl-src-memory")
	})

	t.Run("writable ResolveDevPath never sets readonly or reclaimable", func(t *testing.T) {
		t.Parallel()
		store, calls := newFakeCubestorStore(t)
		cubestorTestImages(t, "sb-rw-rootfs-gen0", 8192, store.sharedDir)

		if _, err := store.ResolveDevPath(ctx, "sb-rw-rootfs-gen0", cowKindSnapshot); err != nil {
			t.Fatalf("ResolveDevPath failed: %v", err)
		}
		joined := strings.Join(*calls, "\n")
		if strings.Contains(joined, "--readonly") || strings.Contains(joined, "--reclaimable") || strings.Contains(joined, "prepare ") {
			t.Fatalf("writable ResolveDevPath must not prepare with policy flags:\n%s", joined)
		}
	})

	t.Run("template memory create and publish rely on sync without set-local-flags", func(t *testing.T) {
		t.Parallel()
		store, calls := newFakeCubestorStore(t)
		tplCtx := WithCubestorVolumeType(ctx, CubestorVolumeTypeTemplate)

		vol, err := store.CreateMemoryVolume(tplCtx, "tpl-mem-sync", 8192)
		if err != nil {
			t.Fatalf("CreateMemoryVolume failed: %v", err)
		}
		if err := store.DeactivateByKind(ctx, vol.VolumeName, vol.Kind); err != nil {
			t.Fatalf("DeactivateByKind failed: %v", err)
		}
		if err := store.PublishTemplateMemory(ctx, vol.VolumeName); err != nil {
			t.Fatalf("PublishTemplateMemory failed: %v", err)
		}
		joined := strings.Join(*calls, "\n")
		if strings.Contains(joined, "set-local-flags") || strings.Contains(joined, "--readonly") || strings.Contains(joined, "--reclaimable") {
			t.Fatalf("template memory create/publish must not pass explicit policy flags:\n%s", joined)
		}
		if !strings.Contains(joined, "sync --name tpl-tpl-mem-sync-memory") {
			t.Fatalf("expected sync call in:\n%s", joined)
		}
	})
}

func TestCubestorCreateVolumeTypeFlags(t *testing.T) {
	stubInitDefaultMediumDevice(t, func(context.Context, string) error { return nil })
	ctx := context.Background()

	cases := []struct {
		name         string
		wantContains string
		invoke       func(s *HybridStore) error
	}{
		{
			name:         "default medium uses temporary type",
			wantContains: "create --size 8192 --name sb-sb1-data --type temporary",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateDefaultMediumVolume(ctx, "sb1", "data", 0, 8192)
				return err
			},
		},
		{
			name:         "template build rootfs uses temporary type",
			wantContains: "create --size 8192 --name tpl-tpl1-build-rootfs --type temporary",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateTemplateBuildRootfs(ctx, "tpl1", 8192)
				return err
			},
		},
		{
			name:         "template memory uses template type from context",
			wantContains: "create --size 8192 --name tpl-tpl1-memory --type template",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateMemoryVolume(WithCubestorVolumeType(ctx, CubestorVolumeTypeTemplate), "tpl1", 8192)
				return err
			},
		},
		{
			name:         "pause memory uses checkpoint type from context",
			wantContains: "create --size 8192 --name tpl-pause1-memory --type checkpoint",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateMemoryVolume(WithCubestorVolumeType(ctx, CubestorVolumeTypeCheckpoint), "pause1", 8192)
				return err
			},
		},
		{
			name:         "user snapshot memory uses snapshot type from context",
			wantContains: "create --size 8192 --name tpl-snap1-memory --type snapshot",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateMemoryVolume(WithCubestorVolumeType(ctx, CubestorVolumeTypeSnapshot), "snap1", 8192)
				return err
			},
		},
		{
			name:         "explicit temporary type in context overrides fallback",
			wantContains: "create --size 8192 --name tpl-zero1-memory --type temporary",
			invoke: func(s *HybridStore) error {
				_, err := s.CreateMemoryVolume(WithCubestorVolumeType(ctx, CubestorVolumeTypeTemporary), "zero1", 8192)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, calls := newFakeCubestorStore(t)
			if err := tc.invoke(store); err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(*calls, "\n")
			if !strings.Contains(joined, tc.wantContains) {
				t.Fatalf("missing expected create command %q in:\n%s", tc.wantContains, joined)
			}
		})
	}
}

func TestCubestorGetSizeBytesRejectsMalformedStatOutput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name string
		out  string
	}{
		{name: "missing virtual_size", out: "file /tmp/x\nflags full\n"},
		{name: "zero virtual_size", out: "virtual_size 0\n"},
		{name: "non-numeric virtual_size", out: "virtual_size NaN\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, _ := newFakeCubestorStore(t)
			store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte(tc.out), nil
			}
			if _, err := store.GetSizeBytes(ctx, "tpl-bad-stat"); err == nil {
				t.Fatalf("GetSizeBytes(%q) succeeded, want error", tc.out)
			}
		})
	}
}

func TestCubestorNVMeLifecycleUsesGenericCommandsAndConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	localDir := filepath.Join(root, "local")
	sharedDir := filepath.Join(root, "shared")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(root, "cubestor.conf")
	confBody := fmt.Sprintf("[frontend]\ntype = nvme\nlisten = 127.0.0.1:4420\nio-queues = 4\n\n[backend]\ntype = overlay\nlocal-dir = %s\nshared-dir = %s\n", localDir, sharedDir)
	if err := os.WriteFile(confPath, []byte(confBody), 0o644); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	previous := checkJFSMount
	t.Cleanup(func() { checkJFSMount = previous })
	checkJFSMount = func(string) error { return nil }
	store, err := newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      confPath,
				CubestorCLIPath: executable,
				// Legacy socket_path must be overridden by cubestor.conf's NVMe listen endpoint.
				SocketPath: "/run/stale-nbd.sock",
			},
		},
	})
	if err != nil {
		t.Fatalf("newCubestorStore: %v", err)
	}
	if store.socketPath != "127.0.0.1:4420" {
		t.Fatalf("endpoint = %q, want 127.0.0.1:4420", store.socketPath)
	}
	if store.localDir != localDir || store.sharedDir != sharedDir {
		t.Fatalf("dirs = (%q, %q), want (%q, %q)", store.localDir, store.sharedDir, localDir, sharedDir)
	}

	var calls []string
	var rawCalls []string
	attached := false
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		if !attached || dev != "/dev/nvme1n1" {
			return cubestorDeviceIdentity{}, errCubestorBindingNotFound
		}
		return cubestorDeviceIdentity{
			Major:     259,
			Minor:     1,
			SysfsIno:  5001,
			Gen:       701,
			Frontend:  "nvme",
			Name:      "sb-nvme-vol",
			Instance:  "127.0.0.1:4420",
			SizeBytes: 8 << 20,
		}, nil
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, cubestorTestCLI(args))
		rawCalls = append(rawCalls, strings.Join(args, " "))
		cmd := cubestorTestArgs(args)
		switch cmd[0] {
		case "create":
			cubestorTestImages(t, "sb-nvme-vol", 8<<20, localDir, sharedDir)
			return []byte("created\n"), nil
		case "info":
			return cubestorInfoResponse(cmd, 8<<20), nil
		case "attach":
			attached = true
			return []byte("name sb-nvme-vol\ndevice /dev/nvme1n1\nsize 8388608\nblocksize 512\npid -\nreadonly no\n"), nil
		case "devices":
			if attached {
				return []byte("nvme1n1 size 8388608 plugin cubestor name sb-nvme-vol\n"), nil
			}
			return nil, nil
		case "detach":
			attached = false
			return []byte("detached /dev/nvme1n1\n"), nil
		case "delete":
			_ = os.Remove(filepath.Join(localDir, "sb-nvme-vol"))
			_ = os.Remove(filepath.Join(sharedDir, "sb-nvme-vol"))
			return []byte("deleted\n"), nil
		}
		return []byte("ok\n"), nil
	}

	ctx := context.Background()
	vol, err := store.create(ctx, "sb-nvme-vol", 8<<20, cowKindVolume)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if vol.FilePath != "/dev/nvme1n1" {
		t.Fatalf("device = %q, want /dev/nvme1n1", vol.FilePath)
	}
	size, err := store.GetSizeBytes(ctx, "sb-nvme-vol")
	if err != nil || size != 8<<20 {
		t.Fatalf("GetSizeBytes = (%d, %v), want (%d, nil)", size, err, 8<<20)
	}
	// Re-discover via `cubestorcli devices` reporting `nvme1n1`.
	store.forgetDevice("sb-nvme-vol")
	dev, err := store.ResolveDevPath(ctx, "sb-nvme-vol", cowKindVolume)
	if err != nil || dev != "/dev/nvme1n1" {
		t.Fatalf("ResolveDevPath(nvme) = (%q, %v), want (/dev/nvme1n1, nil)", dev, err)
	}
	if err := store.DeleteByKind(ctx, "sb-nvme-vol", cowKindVolume); err != nil {
		t.Fatalf("DeleteByKind: %v", err)
	}

	joined := strings.Join(calls, "\n")
	for _, forbidden := range []string{" nbd ", " overlay ", "--dir "} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("config-driven calls must use generic top-level commands, found %q in:\n%s", forbidden, joined)
		}
	}
	for _, want := range []string{
		"create --size 8388608 --name sb-nvme-vol",
		"attach --name sb-nvme-vol",
		"devices",
		"detach --name sb-nvme-vol",
		"delete --name sb-nvme-vol",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected command %q in:\n%s", want, joined)
		}
	}
	// Every call must be pinned to the shared cubestor.conf, silenced, and
	// request structured JSON errors.
	for _, raw := range rawCalls {
		if !strings.HasPrefix(raw, "-c "+confPath+" --quiet --error-format=json ") {
			t.Fatalf("call is not config-driven, quiet, and json-formatted: %q", raw)
		}
	}
}

func TestCubestorInfoNotFoundMapsToErrCowObjectMissing(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: tpl-missing not found"), errors.New("exit status 1")
	}
	_, err := store.GetSizeBytes(context.Background(), "tpl-missing")
	if !errors.Is(err, ErrCowObjectMissing) {
		t.Fatalf("err = %v, want ErrCowObjectMissing", err)
	}
}

func TestCubestorCreateMapsSharedAlreadyExists(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "create" {
			return cubestorTestJSONError(cubestorErrVolumeAlreadyExists, "create", "/shared/tpl-remote already exists"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}
	_, err := store.create(context.Background(), "tpl-remote", 8192, cowKindVolume)
	if !errors.Is(err, ErrCowObjectAlreadyExists) {
		t.Fatalf("create error = %v, want ErrCowObjectAlreadyExists", err)
	}
}

func TestCubestorPublisherPrunesExpiredAndForgottenStates(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	pub := &cubestorPublisher{
		store: store,
		states: map[string]*cubestorPublishState{
			"expired": {
				done:     make(chan struct{}),
				finished: time.Now().Add(-cubestorPublishStateTTL - time.Second),
			},
			"recent": {
				done:     make(chan struct{}),
				finished: time.Now(),
			},
			"active": {
				done: make(chan struct{}),
			},
		},
	}
	close(pub.states["expired"].done)
	close(pub.states["recent"].done)

	// Starting a new publish evicts expired finished entries while keeping
	// recent and active entries.
	pub.start("fresh")
	pub.mu.Lock()
	st := pub.states["fresh"]
	_, hasExpired := pub.states["expired"]
	_, hasRecent := pub.states["recent"]
	_, hasActive := pub.states["active"]
	pub.mu.Unlock()
	if st == nil {
		t.Fatal("fresh publish state was not registered")
	}
	<-st.done
	if hasExpired {
		t.Fatal("expired finished publish state was not evicted")
	}
	if !hasRecent || !hasActive {
		t.Fatalf("unexpected state retention: recent=%v active=%v", hasRecent, hasActive)
	}

	// forget removes finished entries immediately, while leaving active ones.
	pub.forget("recent")
	pub.forget("active")
	pub.mu.Lock()
	_, hasRecent = pub.states["recent"]
	_, hasActive = pub.states["active"]
	pub.mu.Unlock()
	if hasRecent {
		t.Fatal("forget did not remove finished publish state")
	}
	if !hasActive {
		t.Fatal("forget removed an in-flight publish state")
	}
}

func TestCubestorFlushDeviceLightFlushesWithoutDetaching(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	mem := "tpl-snap-flush-light-memory"
	cubestorTestImages(t, mem, 8192, store.localDir, store.sharedDir)

	dev, err := store.ResolveDevPath(context.Background(), mem, cowKindSnapshot)
	if err != nil {
		t.Fatalf("ResolveDevPath: %v", err)
	}
	*calls = nil
	if err := store.FlushDeviceLight(context.Background(), mem, cowKindSnapshot); err != nil {
		t.Fatalf("FlushDeviceLight: %v", err)
	}
	if joined := strings.Join(*calls, "\n"); !strings.Contains(joined, "flush --light --device "+dev) {
		t.Fatalf("calls = %v, want flush --light --device %s", *calls, dev)
	}
	if !store.ownsDevice(mem) {
		t.Fatalf("FlushDeviceLight must keep %s attached", mem)
	}
	// Unattached object is a no-op without calling cubestorcli flush.
	unattached := "tpl-snap-unattached-memory"
	store.devMu.Lock()
	if store.unattached == nil {
		store.unattached = make(map[string]bool)
	}
	store.unattached[unattached] = true
	store.devMu.Unlock()
	*calls = nil
	if err := store.FlushDeviceLight(context.Background(), unattached, cowKindSnapshot); err != nil {
		t.Fatalf("FlushDeviceLight(unattached): %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("unexpected calls for unattached object: %v", *calls)
	}
}

func TestCubestorCreateWithVerifyCRC(t *testing.T) {
	t.Run("disabled_by_default", func(t *testing.T) {
		store, calls := newFakeCubestorStore(t)
		if _, err := store.create(context.Background(), "vol-no-crc", 1024*1024, cowKindSnapshot); err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(*calls) == 0 || !strings.HasPrefix((*calls)[0], "create ") {
			t.Fatalf("expected create call, got %v", *calls)
		}
		if strings.Contains((*calls)[0], "--verify") {
			t.Fatalf("unexpected --verify when verifyCRC is false: %s", (*calls)[0])
		}
	})

	t.Run("enabled_passes_verify_flag", func(t *testing.T) {
		store, calls := newFakeCubestorStore(t)
		store.verifyCRC = true
		if _, err := store.create(context.Background(), "vol-with-crc", 1024*1024, cowKindSnapshot); err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(*calls) == 0 || !strings.HasPrefix((*calls)[0], "create ") {
			t.Fatalf("expected create call, got %v", *calls)
		}
		if !strings.Contains((*calls)[0], "--verify") {
			t.Fatalf("expected --verify when verifyCRC is true, got: %s", (*calls)[0])
		}
	})
}

// Cancelling the first caller coalesced into findDevice's singleflight must not
// abort concurrent waiters sharing the same `devices` discovery call.
func TestCubestorFindDeviceSingleflightIsolatesCallerCancel(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	started := make(chan struct{})
	release := make(chan struct{})
	store.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		trimmed := cubestorTestArgs(args)
		if len(trimmed) > 0 && trimmed[0] == "devices" {
			close(started)
			select {
			case <-release:
				return []byte("nbd9 size 8192 plugin cubestor name vol-shared\n"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []byte("ok\n"), nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := store.findDevice(ctx1, "vol-shared")
		err1Ch <- err
	}()

	<-started

	type res struct {
		dev string
		err error
	}
	res2Ch := make(chan res, 1)
	go func() {
		dev, err := store.findDevice(context.Background(), "vol-shared")
		res2Ch <- res{dev: dev, err: err}
	}()

	// Give the second caller a moment to join the in-flight singleflight.
	time.Sleep(20 * time.Millisecond)
	cancel1()

	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller error = %v, want context.Canceled", err)
	}
	close(release)

	got := <-res2Ch
	if got.err != nil {
		t.Fatalf("second caller failed after first caller cancelled: %v", got.err)
	}
	if got.dev != "/dev/nbd9" {
		t.Fatalf("second caller device = %q, want /dev/nbd9", got.dev)
	}
}

func TestCubestorRollbackDeriveNewGenResizesBeforeAttach(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	src := "tpl-src-rootfs"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, src), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vol, err := store.RollbackDeriveNewGen(context.Background(), "sb1", src, 0, 16384)
	if err != nil {
		t.Fatalf("RollbackDeriveNewGen failed: %v", err)
	}
	if vol.SizeBytes != 16384 {
		t.Fatalf("vol.SizeBytes = %d, want 16384", vol.SizeBytes)
	}
	if !vol.Resized {
		t.Fatalf("vol.Resized = false, want true")
	}
	if vol.FilePath != "/dev/nbd7" {
		t.Fatalf("vol.FilePath = %q, want /dev/nbd7", vol.FilePath)
	}

	var resizeIdx, attachIdx = -1, -1
	for i, c := range *calls {
		if strings.Contains(c, "resize --name sb-sb1-rootfs-gen0 --size 16384") {
			resizeIdx = i
		}
		if strings.Contains(c, "attach --name sb-sb1-rootfs-gen0") {
			attachIdx = i
		}
	}
	if resizeIdx < 0 || attachIdx < 0 || resizeIdx >= attachIdx {
		t.Fatalf("expected resize before attach, got resizeIdx=%d attachIdx=%d calls=%v", resizeIdx, attachIdx, *calls)
	}
}

func TestCubestorRollbackDeriveNewGenCleansUpOnResizeError(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	src := "tpl-src-rootfs"
	for _, dir := range []string{store.localDir, store.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, src), cubestorTestImageData(8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origRun := store.run
	store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		trimmed := cubestorTestArgs(args)
		if len(trimmed) > 0 && trimmed[0] == "resize" {
			*calls = append(*calls, cubestorTestCLI(args))
			return []byte("resize failed\n"), errors.New("exit status 1")
		}
		return origRun(ctx, bin, args...)
	}

	_, err := store.RollbackDeriveNewGen(context.Background(), "sb2", src, 0, 16384)
	if err == nil || !strings.Contains(err.Error(), "resize cubestor volume") {
		t.Fatalf("expected resize error, got %v", err)
	}
	deleted := false
	for _, c := range *calls {
		if strings.Contains(c, "delete") && strings.Contains(c, "sb-sb2-rootfs-gen0") {
			deleted = true
			break
		}
	}
	if !deleted {
		t.Fatalf("expected cleanup delete after resize error, calls=%v", *calls)
	}
}

func TestCubestorRollbackDeriveNewGenPreparesMissingLocalBeforeResize(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	src := "tpl-src-rootfs"
	dest := "sb-sb3-rootfs-gen0"
	cubestorTestImages(t, src, 8192, store.localDir, store.sharedDir)

	origRun := store.run
	store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		trimmed := cubestorTestArgs(args)
		switch trimmed[0] {
		case "clone":
			*calls = append(*calls, cubestorTestCLI(args))
			// Simulate level-2 reclaim removing the local source right before
			// `cubestorcli clone` opens it, causing a shared-only clone that
			// writes sharedDir/<dest> without localDir/<dest>.
			cubestorTestImages(t, dest, 8192, store.sharedDir)
			return nil, nil
		case "resize":
			if _, err := os.Stat(filepath.Join(store.localDir, dest)); err != nil {
				*calls = append(*calls, cubestorTestCLI(args))
				return cubestorTestJSONError(cubestorErrVolumeNotFound, "resize", "open local "+dest+": No such file or directory"), errors.New("exit status 1")
			}
		}
		return origRun(ctx, bin, args...)
	}

	vol, err := store.RollbackDeriveNewGen(context.Background(), "sb3", src, 0, 16384)
	if err != nil {
		t.Fatalf("RollbackDeriveNewGen failed: %v", err)
	}
	if vol.SizeBytes != 16384 || !vol.Resized || vol.FilePath != "/dev/nbd7" {
		t.Fatalf("unexpected volume: %+v", vol)
	}

	var cloneIdx, prepareIdx, resizeIdx = -1, -1, -1
	for i, c := range *calls {
		switch {
		case strings.HasPrefix(c, "clone "):
			cloneIdx = i
		case c == "prepare --name "+dest:
			prepareIdx = i
		case strings.Contains(c, "--readonly") || strings.Contains(c, "--reclaimable"):
			t.Fatalf("writable resize prepare must not pass policy flags: %q", c)
		case c == "resize --name "+dest+" --size 16384":
			resizeIdx = i
		}
	}
	if cloneIdx < 0 || prepareIdx < 0 || resizeIdx < 0 || !(cloneIdx < prepareIdx && prepareIdx < resizeIdx) {
		t.Fatalf("expected clone < unmarked prepare < resize, got clone=%d prepare=%d resize=%d calls=%v",
			cloneIdx, prepareIdx, resizeIdx, *calls)
	}
}

func TestCubestorCloneReMaterializesWhenLocalSourceReclaimedBeforeReadLock(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	src := "tpl-race-rootfs"
	cubestorTestImages(t, src, 8192, store.localDir, store.sharedDir)

	// Hold the source lock so CreateSandboxRootfsFromTemplate completes its
	// optimistic os.Stat (choosing sharedSource=true) and blocks waiting for
	// rlock(src). Then remove localDir/<src> to simulate level-2 reclaim.
	unlock := store.nameLocks.lock(src)
	done := make(chan error, 1)
	go func() {
		_, err := store.CreateSandboxRootfsFromTemplate(context.Background(), "sb-race", "race", 0, 8192)
		done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		store.nameLocks.mu.Lock()
		entry := store.nameLocks.locks[src]
		waiting := entry != nil && entry.refs >= 2
		store.nameLocks.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("timed out waiting for cloneWithOptions to queue on source read lock")
		}
		time.Sleep(time.Millisecond)
	}

	if err := os.Remove(filepath.Join(store.localDir, src)); err != nil {
		unlock()
		t.Fatalf("remove local source: %v", err)
	}
	unlock()

	if err := <-done; err != nil {
		t.Fatalf("CreateSandboxRootfsFromTemplate failed after source reclaim: %v", err)
	}
	joined := strings.Join(*calls, "\n")
	wantPrepare := "prepare --name " + src + " --readonly --reclaimable"
	wantClone := "clone --follow true --type temporary " + src + " sb-sb-race-rootfs-gen0"
	prepIdx := strings.Index(joined, wantPrepare)
	cloneIdx := strings.Index(joined, wantClone)
	if prepIdx < 0 || cloneIdx < 0 || prepIdx > cloneIdx {
		t.Fatalf("expected %q before %q in:\n%s", wantPrepare, wantClone, joined)
	}
}

func TestCubestorImmutableSourcePrepareLocks(t *testing.T) {
	t.Parallel()

	t.Run("cold source prepares once and clones run in parallel", func(t *testing.T) {
		t.Parallel()
		const workers = 10
		store, calls := newFakeCubestorStore(t)
		store.timeout = 5 * time.Second
		src := "tpl-cold-parallel-rootfs"
		cubestorTestImages(t, src, 8192, store.sharedDir)

		origRun := store.run
		prepareStarted := make(chan struct{})
		releasePrepare := make(chan struct{})
		cloneEntered := make(chan struct{}, workers)
		releaseClones := make(chan struct{})
		var prepareCount atomic.Int32

		store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			switch cubestorTestArgs(args)[0] {
			case "prepare":
				if prepareCount.Add(1) == 1 {
					close(prepareStarted)
					<-releasePrepare
				}
			case "clone":
				cloneEntered <- struct{}{}
				<-releaseClones
			}
			return origRun(ctx, bin, args...)
		}

		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			dest := fmt.Sprintf("sb-cold-%d-rootfs-gen0", i)
			go func() {
				_, err := store.cloneWithOptions(context.Background(), src, dest, cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
				errs <- err
			}()
		}

		select {
		case <-prepareStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first prepare to start")
		}

		// Wait until all remaining workers queue on prepareLocks(src).
		deadline := time.Now().Add(3 * time.Second)
		for {
			store.prepareLocks.mu.Lock()
			entry := store.prepareLocks.locks[src]
			queued := entry != nil && entry.refs == workers
			store.prepareLocks.mu.Unlock()
			if queued {
				break
			}
			if time.Now().After(deadline) {
				close(releasePrepare)
				close(releaseClones)
				t.Fatalf("timed out waiting for %d workers to queue on prepareLocks", workers)
			}
			time.Sleep(time.Millisecond)
		}
		close(releasePrepare)

		// All workers must enter clone concurrently once prepare finishes.
		for i := 0; i < workers; i++ {
			select {
			case <-cloneEntered:
			case <-time.After(3 * time.Second):
				close(releaseClones)
				t.Fatalf("only %d/%d workers entered clone concurrently", i, workers)
			}
		}
		close(releaseClones)

		for i := 0; i < workers; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("clone worker failed: %v", err)
			}
		}
		if got := prepareCount.Load(); got != 1 {
			t.Fatalf("prepare count = %d, want 1", got)
		}
		joined := strings.Join(*calls, "\n")
		if got := strings.Count(joined, "prepare --name "+src+" --readonly --reclaimable"); got != 1 {
			t.Fatalf("expected exactly 1 readonly+reclaimable prepare, got %d:\n%s", got, joined)
		}
	})

	t.Run("hot source skips prepare and overlaps clones", func(t *testing.T) {
		t.Parallel()
		const workers = 4
		store, calls := newFakeCubestorStore(t)
		store.timeout = 5 * time.Second
		src := "tpl-hot-parallel-rootfs"
		cubestorTestImages(t, src, 8192, store.localDir, store.sharedDir)

		origRun := store.run
		cloneEntered := make(chan struct{}, workers)
		releaseClones := make(chan struct{})
		store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "clone" {
				cloneEntered <- struct{}{}
				<-releaseClones
			}
			return origRun(ctx, bin, args...)
		}

		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			dest := fmt.Sprintf("sb-hot-%d-rootfs-gen0", i)
			go func() {
				_, err := store.cloneWithOptions(context.Background(), src, dest, cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
				errs <- err
			}()
		}

		for i := 0; i < workers; i++ {
			select {
			case <-cloneEntered:
			case <-time.After(3 * time.Second):
				close(releaseClones)
				t.Fatalf("only %d/%d hot clones entered concurrently", i, workers)
			}
		}
		close(releaseClones)

		for i := 0; i < workers; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("hot clone failed: %v", err)
			}
		}
		if joined := strings.Join(*calls, "\n"); strings.Contains(joined, "prepare ") {
			t.Fatalf("hot source must not run prepare:\n%s", joined)
		}
	})

	t.Run("missing shared source returns error and releases all locks", func(t *testing.T) {
		t.Parallel()
		store, _ := newFakeCubestorStore(t)
		src := "tpl-deleted-rootfs"
		origRun := store.run
		store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "prepare" {
				return cubestorTestJSONError(cubestorErrVolumeNotFound, "prepare", "open shared "+src+": No such file or directory"), errors.New("exit status 1")
			}
			return origRun(ctx, bin, args...)
		}

		_, err := store.cloneWithOptions(context.Background(), src, "sb-del-rootfs-gen0", cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
		if err == nil || !isCubestorObjectMissing(err) {
			t.Fatalf("cloneWithOptions err = %v, want VOLUME_NOT_FOUND", err)
		}
		store.prepareLocks.mu.Lock()
		prepLen := len(store.prepareLocks.locks)
		store.prepareLocks.mu.Unlock()
		store.nameLocks.mu.Lock()
		nameLen := len(store.nameLocks.locks)
		store.nameLocks.mu.Unlock()
		if prepLen != 0 || nameLen != 0 {
			t.Fatalf("expected all locks released, got prepareLocks=%d nameLocks=%d", prepLen, nameLen)
		}
	})

	t.Run("failed first prepare allows waiter to retry with its own context", func(t *testing.T) {
		t.Parallel()
		store, _ := newFakeCubestorStore(t)
		store.timeout = 5 * time.Second
		src := "tpl-retry-rootfs"
		cubestorTestImages(t, src, 8192, store.sharedDir)

		origRun := store.run
		firstPrepareStarted := make(chan struct{})
		var prepareCount atomic.Int32
		store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "prepare" {
				if prepareCount.Add(1) == 1 {
					close(firstPrepareStarted)
					<-ctx.Done()
					return nil, ctx.Err()
				}
			}
			return origRun(ctx, bin, args...)
		}

		firstCtx, cancelFirst := context.WithCancel(context.Background())
		firstDone := make(chan error, 1)
		go func() {
			_, err := store.cloneWithOptions(firstCtx, src, "sb-first-rootfs-gen0", cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
			firstDone <- err
		}()

		select {
		case <-firstPrepareStarted:
		case <-time.After(3 * time.Second):
			cancelFirst()
			t.Fatal("timed out waiting for first prepare")
		}

		waiterDone := make(chan error, 2)
		for i := 0; i < 2; i++ {
			dest := fmt.Sprintf("sb-waiter-%d-rootfs-gen0", i)
			go func() {
				_, err := store.cloneWithOptions(context.Background(), src, dest, cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
				waiterDone <- err
			}()
		}

		deadline := time.Now().Add(3 * time.Second)
		for {
			store.prepareLocks.mu.Lock()
			entry := store.prepareLocks.locks[src]
			queued := entry != nil && entry.refs == 3
			store.prepareLocks.mu.Unlock()
			if queued {
				break
			}
			if time.Now().After(deadline) {
				cancelFirst()
				t.Fatal("timed out waiting for waiters to queue on prepareLocks")
			}
			time.Sleep(time.Millisecond)
		}

		cancelFirst()
		if err := <-firstDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller err = %v, want context.Canceled", err)
		}
		for i := 0; i < 2; i++ {
			if err := <-waiterDone; err != nil {
				t.Fatalf("waiter %d failed: %v", i, err)
			}
		}
		if got := prepareCount.Load(); got != 2 {
			t.Fatalf("prepare count = %d, want 2 (1 canceled + 1 retry)", got)
		}
	})

	t.Run("same destination stays serialized", func(t *testing.T) {
		t.Parallel()
		store, _ := newFakeCubestorStore(t)
		store.timeout = 5 * time.Second
		src := "tpl-mutex-rootfs"
		dest := "sb-same-dest-rootfs-gen0"
		cubestorTestImages(t, src, 8192, store.localDir, store.sharedDir)

		origRun := store.run
		firstCloneEntered := make(chan struct{})
		releaseFirstClone := make(chan struct{})
		var activeClones atomic.Int32
		var overlap atomic.Bool
		var cloneSeq atomic.Int32

		store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "clone" {
				if activeClones.Add(1) > 1 {
					overlap.Store(true)
				}
				defer activeClones.Add(-1)
				if cloneSeq.Add(1) == 1 {
					close(firstCloneEntered)
					<-releaseFirstClone
				}
			}
			return origRun(ctx, bin, args...)
		}

		done := make(chan error, 2)
		go func() {
			_, err := store.cloneWithOptions(context.Background(), src, dest, cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
			done <- err
		}()
		select {
		case <-firstCloneEntered:
		case <-time.After(3 * time.Second):
			close(releaseFirstClone)
			t.Fatal("timed out waiting for first clone")
		}
		go func() {
			_, err := store.cloneWithOptions(context.Background(), src, dest, cowKindSnapshot, true, false, CubestorVolumeTypeTemporary)
			done <- err
		}()

		deadline := time.Now().Add(3 * time.Second)
		for {
			store.nameLocks.mu.Lock()
			entry := store.nameLocks.locks[dest]
			queued := entry != nil && entry.refs >= 2
			store.nameLocks.mu.Unlock()
			if queued {
				break
			}
			if time.Now().After(deadline) {
				close(releaseFirstClone)
				t.Fatal("timed out waiting for second clone to queue on destination lock")
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseFirstClone)

		for i := 0; i < 2; i++ {
			if err := <-done; err != nil {
				t.Fatalf("clone %d failed: %v", i, err)
			}
		}
		if overlap.Load() {
			t.Fatal("same-destination clones overlapped")
		}
	})
}

func TestCubestorCloneFailureCleansUpPartialDestination(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		localBody []byte
	}{
		{name: "zero-byte local placeholder", localBody: nil},
		{name: "non-empty local copy", localBody: []byte("partial-local")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, calls := newFakeCubestorStore(t)
			source, destination := "tpl-source-rootfs", "tpl-dest-rootfs"
			cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)

			ctx, cancel := context.WithCancel(context.Background())
			var deleteCtxErr error
			store.run = func(runCtx context.Context, _ string, args ...string) ([]byte, error) {
				*calls = append(*calls, cubestorTestCLI(args))
				args = cubestorTestArgs(args)
				switch args[0] {
				case "clone":
					if err := os.WriteFile(filepath.Join(store.localDir, destination), tc.localBody, 0o600); err != nil {
						return nil, err
					}
					if err := os.WriteFile(filepath.Join(store.sharedDir, destination), []byte("partial"), 0o600); err != nil {
						return nil, err
					}
					cancel()
					return nil, context.DeadlineExceeded
				case "delete":
					deleteCtxErr = runCtx.Err()
					_ = os.Remove(filepath.Join(store.localDir, destination))
					_ = os.Remove(filepath.Join(store.sharedDir, destination))
					return []byte("deleted\n"), nil
				}
				return []byte("ok\n"), nil
			}

			_, err := store.clone(ctx, source, destination, cowKindSnapshot)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("clone error = %v, want context.DeadlineExceeded", err)
			}
			if deleteCtxErr != nil {
				t.Fatalf("cleanup delete ran with canceled ctx: %v", deleteCtxErr)
			}
			joined := strings.Join(*calls, "\n")
			if !strings.Contains(joined, "delete --dir "+store.sharedDir+" --local-dir "+store.localDir+" --name "+destination) {
				t.Fatalf("partial clone destination was not cleaned:\n%s", joined)
			}
			if strings.Contains(joined, "devices") || strings.Contains(joined, "detach") {
				t.Fatalf("failed clone cleanup should not enumerate or detach devices:\n%s", joined)
			}
			for _, dir := range []string{store.localDir, store.sharedDir} {
				if _, statErr := os.Stat(filepath.Join(dir, destination)); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("%s/%s still exists after clone failure cleanup: %v", dir, destination, statErr)
				}
			}
		})
	}
}

func TestCubestorCloneFailureJoinsCleanupError(t *testing.T) {
	t.Parallel()
	store, _ := newFakeCubestorStore(t)
	source, destination := "tpl-source-rootfs", "tpl-dest-rootfs"
	cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)

	deleteErr := errors.New("delete permission denied")
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		switch args[0] {
		case "clone":
			if err := os.WriteFile(filepath.Join(store.localDir, destination), []byte("partial"), 0o600); err != nil {
				return nil, err
			}
			return nil, context.DeadlineExceeded
		case "delete":
			return []byte("cubestorcli: delete failed\n"), deleteErr
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, destination, cowKindSnapshot)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("clone error = %v, want context.DeadlineExceeded", err)
	}
	if !errors.Is(err, deleteErr) {
		t.Fatalf("clone error = %v, want joined delete error %v", err, deleteErr)
	}
}

func TestCubestorCloneFailureSkipsDeleteWhenLocalNotCreated(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source, destination := "tpl-source-rootfs", "tpl-remote-rootfs"
	cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)
	// Pre-existing shared volume created on another node (absent locally).
	cubestorTestImages(t, destination, 8192, store.sharedDir)

	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "clone" {
			return []byte("cubestorcli: source read failed\n"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, destination, cowKindSnapshot)
	if err == nil {
		t.Fatal("clone succeeded, want error")
	}
	joined := strings.Join(*calls, "\n")
	if strings.Contains(joined, "delete ") {
		t.Fatalf("unexpected delete when local destination was never created:\n%s", joined)
	}
	if _, statErr := os.Stat(filepath.Join(store.sharedDir, destination)); statErr != nil {
		t.Fatalf("remote shared destination was disturbed: %v", statErr)
	}
}

func TestCubestorClonePreCheckDeletesExistingLocalDestination(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		localBody []byte
	}{
		{name: "zero-byte stale placeholder", localBody: nil},
		{name: "non-empty stale local file", localBody: []byte("stale-local")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, calls := newFakeCubestorStore(t)
			source, destination := "tpl-source-rootfs", "tpl-retry-rootfs"
			cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)

			if err := os.WriteFile(filepath.Join(store.localDir, destination), tc.localBody, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(store.sharedDir, destination), []byte("partial"), 0o600); err != nil {
				t.Fatal(err)
			}

			origRun := store.run
			store.run = func(runCtx context.Context, bin string, args ...string) ([]byte, error) {
				trimmed := cubestorTestArgs(args)
				switch trimmed[0] {
				case "delete":
					*calls = append(*calls, cubestorTestCLI(args))
					_ = os.Remove(filepath.Join(store.localDir, destination))
					_ = os.Remove(filepath.Join(store.sharedDir, destination))
					return []byte("deleted\n"), nil
				case "clone":
					for _, dir := range []string{store.localDir, store.sharedDir} {
						if _, err := os.Stat(filepath.Join(dir, destination)); err == nil {
							*calls = append(*calls, cubestorTestCLI(args))
							return cubestorTestJSONError(cubestorErrVolumeAlreadyExists, "clone", filepath.Join(dir, destination)+" already exists"), errors.New("exit status 1")
						}
					}
				}
				return origRun(runCtx, bin, args...)
			}

			vol, err := store.clone(context.Background(), source, destination, cowKindSnapshot)
			if err != nil {
				t.Fatalf("clone after stale local destination failed: %v", err)
			}
			if vol.SizeBytes != 8192 {
				t.Fatalf("vol.SizeBytes = %d, want 8192", vol.SizeBytes)
			}
			deleteIdx, cloneIdx := -1, -1
			for i, c := range *calls {
				if strings.HasPrefix(c, "delete ") && deleteIdx == -1 {
					deleteIdx = i
				}
				if strings.HasPrefix(c, "clone ") && cloneIdx == -1 {
					cloneIdx = i
				}
			}
			if deleteIdx == -1 || cloneIdx == -1 || deleteIdx > cloneIdx {
				t.Fatalf("expected pre-clone delete before clone, got calls:\n%s", strings.Join(*calls, "\n"))
			}
			joined := strings.Join(*calls, "\n")
			if strings.Contains(joined, "devices") || strings.Contains(joined, "detach") {
				t.Fatalf("pre-clone delete should not enumerate or detach devices:\n%s", joined)
			}
		})
	}
}

func TestCubestorClonePreCheckStopsWhenDeleteFails(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source, destination := "tpl-source-rootfs", "tpl-busy-rootfs"
	cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)
	cubestorTestImages(t, destination, 8192, store.localDir, store.sharedDir)

	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "delete" {
			return []byte(filepath.Join(store.localDir, destination) + " is in use\n"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, destination, cowKindSnapshot)
	if err == nil || !strings.Contains(err.Error(), "is in use") {
		t.Fatalf("clone error = %v, want delete in-use error", err)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "clone ") {
			t.Fatalf("clone ran despite failed pre-clone delete:\n%s", strings.Join(*calls, "\n"))
		}
	}
}

func TestCubestorCloneAlreadyExistsFromSharedDoesNotDelete(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source, destination := "tpl-source-rootfs", "tpl-remote-rootfs"
	cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)
	cubestorTestImages(t, destination, 8192, store.sharedDir)

	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "clone" {
			return cubestorTestJSONError(cubestorErrVolumeAlreadyExists, "clone", filepath.Join(store.sharedDir, destination)+" already exists"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, destination, cowKindSnapshot)
	if !errors.Is(err, ErrCowObjectAlreadyExists) {
		t.Fatalf("clone error = %v, want ErrCowObjectAlreadyExists", err)
	}
	if strings.Contains(strings.Join(*calls, "\n"), "delete ") {
		t.Fatalf("unexpected delete on shared already exists:\n%s", strings.Join(*calls, "\n"))
	}
}

func TestCubestorCloneFailureDoesNotDeleteSourceWhenSameName(t *testing.T) {
	t.Parallel()
	store, calls := newFakeCubestorStore(t)
	source := "tpl-same-rootfs"
	cubestorTestImages(t, source, 8192, store.localDir, store.sharedDir)

	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		args = cubestorTestArgs(args)
		if args[0] == "clone" {
			return []byte("cubestorcli: clone source and destination must be different names\n"), errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}

	_, err := store.clone(context.Background(), source, source, cowKindSnapshot)
	if err == nil {
		t.Fatal("clone succeeded, want error")
	}
	if strings.Contains(strings.Join(*calls, "\n"), "delete ") {
		t.Fatalf("source must not be deleted when source == destination:\n%s", strings.Join(*calls, "\n"))
	}
}

func TestCubestorStructuredJSONErrorMatching(t *testing.T) {
	t.Parallel()

	t.Run("empty diagnostics preserve the cause and print it once", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		cause := errors.New("exit status 5")
		for _, out := range [][]byte{nil, cubestorTestJSONError("IO_ERROR", "info", "")} {
			store.run = func(context.Context, string, ...string) ([]byte, error) {
				return out, cause
			}
			_, err := store.command(context.Background(), "info", "--name", "vol")
			if !errors.Is(err, cause) || strings.Count(err.Error(), cause.Error()) != 1 {
				t.Fatalf("unexpected error for output %q: %v", out, err)
			}
		}
	})

	t.Run("ignores unknown JSON fields and matches v1 codes", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"version":1,"code":"VOLUME_NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"info","message":"info: missing not found","extra_field":"ignored"}` + "\n"), errors.New("exit status 2")
		}
		_, err := store.command(context.Background(), "info", "--name", "missing")
		if !isCubestorObjectMissing(err) {
			t.Fatalf("expected VOLUME_NOT_FOUND to match isCubestorObjectMissing, got %v", err)
		}
	})

	t.Run("rejects multi-line stderr and mismatched command", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		store.rememberDevice("vol-detach", "/dev/ublkb0")
		store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"version":1,"code":"DEVICE_NOT_ATTACHED","errno":2,"errno_name":"ENOENT","command":"info","message":"no attached device"}` + "\n"), errors.New("exit status 2")
		}
		if err := store.deactivateLocked(context.Background(), "vol-detach"); err == nil {
			t.Fatal("detach must reject DEVICE_NOT_ATTACHED carrying mismatched command=info")
		}
		if !store.ownsDevice("vol-detach") {
			t.Fatal("device ownership must be preserved on mismatched command error")
		}

		store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("warning line\n" +
				`{"version":1,"code":"DEVICE_NOT_ATTACHED","errno":2,"errno_name":"ENOENT","command":"detach","message":"no attached device"}` + "\n"), errors.New("exit status 2")
		}
		if err := store.deactivateLocked(context.Background(), "vol-detach"); err == nil {
			t.Fatal("detach must reject multi-line stderr")
		}
	})

	t.Run("does not treat canceled context or signaled process as structured error", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		store.rememberDevice("vol-cancel", "/dev/ublkb1")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return cubestorTestJSONError(cubestorErrDeviceNotAttached, "detach", "no attached device"), context.Canceled
		}
		if err := store.deactivateLocked(ctx, "vol-cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !store.ownsDevice("vol-cancel") {
			t.Fatal("device ownership must be preserved when context is canceled")
		}

		sigStore, _ := newFakeCubestorStore(t)
		sigStore.rememberDevice("vol-sig", "/dev/ublkb2")
		sigStore.run = func(runCtx context.Context, _ string, _ ...string) ([]byte, error) {
			return runCubestorCommand(runCtx, "sh", "-c", `printf '{"version":1,"code":"DEVICE_NOT_ATTACHED","command":"detach","message":"no attached device"}\n' >&2; kill -9 $$`)
		}
		if err := sigStore.deactivateLocked(context.Background(), "vol-sig"); err == nil {
			t.Fatal("signaled detach must not be treated as DEVICE_NOT_ATTACHED")
		}
		if !sigStore.ownsDevice("vol-sig") {
			t.Fatal("device ownership must be preserved when detach is killed by signal")
		}
	})

	t.Run("rejects unsupported version and unknown code without errno fallback", func(t *testing.T) {
		cases := []struct {
			name string
			out  string
		}{
			{
				name: "unsupported version 2",
				out:  `{"version":2,"code":"VOLUME_NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"info","message":"missing"}`,
			},
			{
				name: "unknown code with ENOENT errno",
				out:  `{"version":1,"code":"FUTURE_CODE","errno":2,"errno_name":"ENOENT","command":"info","message":"not found"}`,
			},
			{
				name: "generic NOT_FOUND does not match VOLUME_NOT_FOUND",
				out:  `{"version":1,"code":"NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"info","message":"config not found"}`,
			},
			{
				name: "plain text stderr does not match structured codes",
				out:  "cubestorcli: info: missing not found; already exists; is in use; is mapped",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store, _ := newFakeCubestorStore(t)
				store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
					return []byte(tc.out + "\n"), errors.New("exit status 2")
				}
				_, err := store.command(context.Background(), "info", "--name", "missing")
				if isCubestorObjectMissing(err) {
					t.Fatalf("unexpected isCubestorObjectMissing=true for %v", err)
				}
				if isCubestorObjectBusy(err) || errors.Is(err, ErrCubestorBusy) {
					t.Fatalf("unexpected busy match for %v", err)
				}
				if isCubestorAlreadyPublished(err) || isCubestorErrorCode(err, cubestorErrVolumeAlreadyExists) {
					t.Fatalf("unexpected code match for %v", err)
				}
			})
		}
	})

	t.Run("ErrCubestorBusy matches VOLUME_BUSY, VOLUME_MAPPED, and BUSY only", func(t *testing.T) {
		for _, code := range []string{cubestorErrVolumeBusy, cubestorErrVolumeMapped, cubestorErrBusy} {
			store, _ := newFakeCubestorStore(t)
			store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return cubestorTestJSONError(code, "delete", "resource busy"), errors.New("exit status 16")
			}
			_, err := store.command(context.Background(), "delete", "--name", "vol1")
			if !errors.Is(err, ErrCubestorBusy) {
				t.Fatalf("code %s: expected errors.Is(err, ErrCubestorBusy)=true, got %v", code, err)
			}
		}

		store, _ := newFakeCubestorStore(t)
		store.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return cubestorTestJSONError("IO_ERROR", "delete", "volume is mapped to a device"), errors.New("exit status 5")
		}
		_, err := store.command(context.Background(), "delete", "--name", "vol1")
		if errors.Is(err, ErrCubestorBusy) {
			t.Fatalf("IO_ERROR must not match ErrCubestorBusy even if message mentions mapped: %v", err)
		}
	})

	t.Run("runCubestorCommand separates stdout and stderr", func(t *testing.T) {
		out, err := runCubestorCommand(context.Background(), "sh", "-c", `printf 'ok-stdout\n'; printf 'warn-stderr\n' >&2`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != "ok-stdout" {
			t.Fatalf("success output = %q, want %q", got, "ok-stdout")
		}

		errOut, err := runCubestorCommand(context.Background(), "sh", "-c", `printf 'partial-stdout\n'; printf '{"version":1,"code":"VOLUME_NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"info","message":"missing"}\n' >&2; exit 2`)
		if err == nil {
			t.Fatal("expected error from failing command")
		}
		cliErr, ok := parseCubestorCLIError(errOut, "info")
		if !ok || cliErr.Code != cubestorErrVolumeNotFound {
			t.Fatalf("parsed error = (%+v, %v), want code %s from %q", cliErr, ok, cubestorErrVolumeNotFound, string(errOut))
		}

		// Failing command with JSON only on stdout and empty stderr must not be parsed.
		stdoutOnlyStore, _ := newFakeCubestorStore(t)
		stdoutOnlyStore.rememberDevice("vol-stdout", "/dev/ublkb3")
		stdoutOnlyStore.run = func(runCtx context.Context, _ string, _ ...string) ([]byte, error) {
			return runCubestorCommand(runCtx, "sh", "-c", `printf '{"version":1,"code":"DEVICE_NOT_ATTACHED","command":"detach","message":"no attached device"}\n'; exit 5`)
		}
		if err := stdoutOnlyStore.deactivateLocked(context.Background(), "vol-stdout"); err == nil {
			t.Fatal("stdout-only JSON with empty stderr must not be accepted as DEVICE_NOT_ATTACHED")
		}
		if !stdoutOnlyStore.ownsDevice("vol-stdout") {
			t.Fatal("device ownership must be preserved on stdout-only failure")
		}
	})
}
