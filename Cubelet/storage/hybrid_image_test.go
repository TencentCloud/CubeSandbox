// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagespb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func TestEnsureSharedImageVolumeImportsAlignsAndPassesVerify(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	store.verifyCRC = true
	// Leave a stale unattached local overlay behind to verify it is cleaned
	// before `cubestorcli import` runs.
	staleLocal := filepath.Join(store.localDir, "img-rfs-1")
	if err := os.WriteFile(staleLocal, []byte("stale"), 0o600); err != nil {
		t.Fatalf("seed stale local overlay: %v", err)
	}

	var importedFileSize int64
	origRun := store.run
	store.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 && bare[0] == "import" {
			*calls = append(*calls, cubestorTestCLI(args))
			if _, err := os.Stat(staleLocal); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale local overlay must be removed before import: err=%v", err)
			}
			var filePath, volName string
			for i := 1; i+1 < len(bare); i++ {
				switch bare[i] {
				case "--file":
					filePath = bare[i+1]
				case "--name":
					volName = bare[i+1]
				}
			}
			st, err := os.Stat(filePath)
			if err != nil {
				return []byte(err.Error()), err
			}
			importedFileSize = st.Size()
			cubestorTestImages(t, volName, uint64(st.Size()), store.sharedDir, store.localDir)
			return nil, nil
		}
		return origRun(ctx, name, args...)
	}

	var fetchedPath string
	err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-1", func(_ context.Context, dstPath string) error {
		fetchedPath = dstPath
		// Intentionally unaligned to verify alignment to 2 MiB for virtio-pmem.
		return os.WriteFile(dstPath, make([]byte, 5000), 0o600)
	})
	if err != nil {
		t.Fatalf("EnsureSharedImageVolume failed: %v", err)
	}
	if importedFileSize != cubestorPmemAlignBytes {
		t.Fatalf("aligned size = %d, want %d", importedFileSize, cubestorPmemAlignBytes)
	}
	if wantPath := filepath.Join(store.localDir, ".import-img-rfs-1.ext4"); fetchedPath != wantPath {
		t.Fatalf("staging path = %q, want deterministic %q", fetchedPath, wantPath)
	}
	if _, err := os.Stat(fetchedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp staging file %q was not removed: err=%v", fetchedPath, err)
	}
	wantNodeFlag := "--node-id " + cubestorImportNodeID()
	var sawImportWithVerifyTypeAndNodeID bool
	for _, c := range *calls {
		if strings.HasPrefix(c, "import ") &&
			strings.Contains(c, "--verify") &&
			strings.Contains(c, "--type image") &&
			strings.Contains(c, wantNodeFlag) {
			sawImportWithVerifyTypeAndNodeID = true
		}
	}
	if !sawImportWithVerifyTypeAndNodeID {
		t.Fatalf("expected import call with --verify, --type image, and %q, got: %v", wantNodeFlag, *calls)
	}
}

func TestEnsureSharedImageVolumeReusesExistingFullShared(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	cubestorTestImages(t, "img-rfs-2", 8192, store.sharedDir)

	fetchCalled := false
	err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-2", func(_ context.Context, _ string) error {
		fetchCalled = true
		return nil
	})
	if err != nil {
		t.Fatalf("EnsureSharedImageVolume failed: %v", err)
	}
	if fetchCalled {
		t.Fatal("fetcher must not be called when shared volume is already FULL")
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "import ") {
			t.Fatalf("unexpected import call when shared volume exists: %v", *calls)
		}
	}
}

func TestEnsureSharedImageVolumeReusesAtomicallyPublishedConcurrentImport(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	origRun := store.run
	infoCalls := 0
	store.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 && bare[0] == "info" {
			infoCalls++
		}
		if len(bare) > 0 && bare[0] == "import" {
			// Peer atomically published the FULL shared image before our rename.
			cubestorTestImages(t, "img-rfs-race", 8192, store.sharedDir)
			return cubestorTestJSONError(cubestorErrVolumeAlreadyExists, "import", "cubestorcli: already exists"), errors.New("exit status 17")
		}
		return origRun(ctx, name, args...)
	}

	err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-race", func(_ context.Context, dstPath string) error {
		return os.WriteFile(dstPath, make([]byte, 8192), 0o600)
	})
	if err != nil {
		t.Fatalf("EnsureSharedImageVolume should reuse atomically published peer image: %v", err)
	}
	if infoCalls != 2 {
		t.Fatalf("expected 2 info calls (preflight + single post-conflict check), got %d", infoCalls)
	}
}

func TestAcquireDeactivateAndDeleteSharedImageVolume(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	cubestorTestImages(t, "img-rfs-3", cubestorPmemAlignBytes, store.sharedDir)
	origRun := store.run
	store.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := origRun(ctx, name, args...)
		bare := cubestorTestArgs(args)
		if err == nil && len(bare) > 0 && bare[0] == "attach" {
			// newFakeCubestorStore's attach helper seeds 8192-byte headers;
			// restore the 2 MiB-aligned volume size for this test.
			cubestorTestImages(t, "img-rfs-3", cubestorPmemAlignBytes, store.sharedDir, store.localDir)
		}
		return out, err
	}

	// Empty sandbox owner is always rejected, even when the managed pool is disabled.
	if _, _, _, err := store.AcquireSharedImageVolume(context.Background(), "img-rfs-3", ""); err == nil || !strings.Contains(err.Error(), "missing image ref owner") {
		t.Fatalf("expected missing image ref owner error, got %v", err)
	}

	dev, size, refID, err := store.AcquireSharedImageVolume(context.Background(), "img-rfs-3", "sb-unmanaged")
	if err != nil {
		t.Fatalf("AcquireSharedImageVolume failed: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes || refID != "" {
		t.Fatalf("got dev=%q size=%d refID=%q, want /dev/nbd7 %d empty", dev, size, refID, cubestorPmemAlignBytes)
	}

	// Deactivate detaches locally without issuing `delete`.
	if err := store.DeactivateSharedImageVolume(context.Background(), "img-rfs-3"); err != nil {
		t.Fatalf("DeactivateSharedImageVolume failed: %v", err)
	}
	var sawDetach, sawDeleteAfterDeactivate bool
	for _, c := range *calls {
		if c == "detach --name img-rfs-3" {
			sawDetach = true
		}
		if strings.HasPrefix(c, "delete ") {
			sawDeleteAfterDeactivate = true
		}
	}
	if !sawDetach || sawDeleteAfterDeactivate {
		t.Fatalf("DeactivateSharedImageVolume should detach without deleting, got: %v", *calls)
	}

	// Delete removes the shared object and is idempotent.
	if err := store.DeleteSharedImageVolume(context.Background(), "img-rfs-3"); err != nil {
		t.Fatalf("DeleteSharedImageVolume failed: %v", err)
	}
	var sawDelete bool
	for _, c := range *calls {
		if strings.HasPrefix(c, "delete ") && strings.Contains(c, "img-rfs-3") {
			sawDelete = true
		}
	}
	if !sawDelete {
		t.Fatalf("expected delete call for img-rfs-3, got: %v", *calls)
	}
	if err := store.DeleteSharedImageVolume(context.Background(), "img-rfs-3"); err != nil {
		t.Fatalf("second DeleteSharedImageVolume failed: %v", err)
	}
}

func TestEnsureSharedImageVolumeFailsFastOnHardErrorsAndCleansDownload(t *testing.T) {
	t.Run("hard info error fails fast without waiting", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		infoCalls := 0
		store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if bare := cubestorTestArgs(args); len(bare) > 0 && bare[0] == "info" {
				infoCalls++
				return cubestorTestJSONError("PERMISSION_DENIED", "info", "permission denied"), errors.New("exit status 1")
			}
			return nil, nil
		}
		err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-err", func(context.Context, string) error {
			t.Fatal("fetcher must not be called on hard info error")
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("expected permission denied error, got %v", err)
		}
		if infoCalls != 1 {
			t.Fatalf("expected single info call (fail-fast), got %d", infoCalls)
		}
	})

	t.Run("hard import error fails fast without waiting", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		origRun := store.run
		infoCalls := 0
		store.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			bare := cubestorTestArgs(args)
			if len(bare) > 0 && bare[0] == "info" {
				infoCalls++
			}
			if len(bare) > 0 && bare[0] == "import" {
				return cubestorTestJSONError("NO_SPACE", "import", "no space left on device"), errors.New("exit status 1")
			}
			return origRun(ctx, name, args...)
		}
		err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-nospace", func(_ context.Context, dstPath string) error {
			return os.WriteFile(dstPath, make([]byte, 8192), 0o600)
		})
		if err == nil || !strings.Contains(err.Error(), "no space left") {
			t.Fatalf("expected no space error, got %v", err)
		}
		if infoCalls != 1 {
			t.Fatalf("expected single pre-import info call (no wait), got %d", infoCalls)
		}
	})

	t.Run("corrupt, malformed, or non-FULL shared info fails fast without polling", func(t *testing.T) {
		cases := []struct {
			name string
			out  string
			err  error
		}{
			{
				name: "corrupt header",
				out:  string(cubestorTestJSONError("VOLUME_CORRUPT", "info", "cubestor image byte order does not match this host")),
				err:  errors.New("exit status 5"),
			},
			{
				name: "malformed virtual_size",
				out:  "virtual_size not-a-number\n",
				err:  nil,
			},
			{
				name: "existing non-FULL shared volume",
				out:  "layer shared\nstate present\nvirtual_size 8192\nglobal_flags 0\nflags 0\n",
				err:  nil,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store, _ := newFakeCubestorStore(t)
				infoCalls := 0
				store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
					if bare := cubestorTestArgs(args); len(bare) > 0 && bare[0] == "info" {
						infoCalls++
						return []byte(tc.out), tc.err
					}
					return nil, nil
				}
				err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-bad", func(context.Context, string) error {
					t.Fatal("fetcher must not be called when preflight info fails or volume is not FULL")
					return nil
				})
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if infoCalls != 1 {
					t.Fatalf("expected single info call (no polling), got %d", infoCalls)
				}
			})
		}
	})

	t.Run("failed fetch cleans up partial .download file", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		var dlPath string
		err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-dl", func(_ context.Context, dstPath string) error {
			dlPath = dstPath + ".download"
			_ = os.WriteFile(dlPath, []byte("partial"), 0o600)
			return errors.New("network reset")
		})
		if err == nil {
			t.Fatal("expected fetch error")
		}
		if _, statErr := os.Stat(dlPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected partial .download %q to be removed, statErr=%v", dlPath, statErr)
		}
	})
}

func TestAcquireSharedImageVolumeRejectsUnalignedSize(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	cubestorTestImages(t, "img-rfs-unaligned", 8192, store.sharedDir)

	if _, _, _, err := store.AcquireSharedImageVolume(context.Background(), "img-rfs-unaligned", "sb-unaligned"); err == nil || !strings.Contains(err.Error(), "2 MiB aligned") {
		t.Fatalf("expected 2 MiB alignment error, got %v", err)
	}
	var sawDetach bool
	for _, c := range *calls {
		if strings.HasPrefix(c, "detach ") {
			sawDetach = true
		}
	}
	if !sawDetach {
		t.Fatalf("expected best-effort detach after alignment failure, got calls=%v", *calls)
	}
}

func TestAcquireSharedImageVolumeLocalPolicyFlags(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			store, calls := newFakeCubestorStore(t)
			const name = "img-rfs-ro"
			cubestorTestImages(t, name, cubestorPmemAlignBytes, store.sharedDir)
			want := "attach --readonly --reclaimable --name " + name
			if existing {
				cubestorTestImages(t, name, cubestorPmemAlignBytes, store.localDir)
				want = "attach --name " + name
			}
			origRun := store.run
			store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
				out, err := origRun(ctx, path, args...)
				if err == nil && cubestorTestArgs(args)[0] == "attach" {
					cubestorTestImages(t, name, cubestorPmemAlignBytes, store.sharedDir, store.localDir)
				}
				return out, err
			}
			dev, size, _, err := store.AcquireSharedImageVolume(context.Background(), name, "sb-policy")
			if err != nil || dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
				t.Fatalf("acquire returned dev=%q size=%d err=%v", dev, size, err)
			}
			assertCubestorSingleAttach(t, *calls, want)
		})
	}
}

func TestImportCommandUsesSyncTimeout(t *testing.T) {
	s := &HybridStore{timeout: 10, syncTimeout: 99}
	if got := s.commandTimeout([]string{"import", "--name", "img-1"}); got != 99 {
		t.Fatalf("import timeout = %v, want %v", got, fmt.Sprint(99))
	}
}

func TestSanitizeCubestorNodeID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"node-a.cluster_1", "node-a.cluster_1"},
		{"10.0.0.1", "10.0.0.1"},
		{"  node:1/a b  ", "node-1-a-b"},
		{"", "unknown"},
		{".", "unknown"},
		{"..", "unknown"},
		{strings.Repeat("x", 250), strings.Repeat("x", cubestorMaxNodeIDLen)},
	}
	for _, tc := range cases {
		if got := sanitizeCubestorNodeID(tc.in); got != tc.want {
			t.Fatalf("sanitizeCubestorNodeID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func newTestImagePinFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "backing-dev")
	if err := os.WriteFile(p, []byte("ext4-image-data"), 0o600); err != nil {
		t.Fatalf("create backing file: %v", err)
	}
	return p
}

func checkImageFDCount(t *testing.T, path string, want int) {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && target == path {
			got++
		}
	}
	if got != want {
		t.Fatalf("%s has %d open FDs, want %d", path, got, want)
	}
}

func isFileClosed(f *os.File) bool {
	if f == nil {
		return true
	}
	_, err := f.Stat()
	return err != nil
}

type managedImageTestFixture struct {
	store   *HybridStore
	calls   *[]string
	backing string
	dir     string
}

func newTestImageIdentity(store *HybridStore, name string, minor uint32, sysfsIno, gen, size uint64) cubestorDeviceIdentity {
	return cubestorDeviceIdentity{
		Major:     259,
		Minor:     minor,
		SysfsIno:  sysfsIno,
		Gen:       gen,
		Frontend:  "ublk",
		Name:      name,
		Instance:  store.socketPath,
		SizeBytes: size,
	}
}

func (s *HybridStore) releaseImage(name, refID string) {
	s.releaseDevice(s.image, name, refID)
}

func (s *HybridStore) evictImage(ctx context.Context, name string, candidate *memoryDevice) error {
	return s.evictDevice(ctx, s.image, name, candidate)
}

func (s *HybridStore) sweepImage(ctx context.Context, now time.Time) {
	s.sweepDevices(ctx, s.image, now)
}

func (s *HybridStore) loadImageDevices(dir string, ttl time.Duration, owners map[string][]string) error {
	m, err := s.loadDevices(dir, ttl, "image", owners)
	if err != nil {
		return err
	}
	s.image = m
	return nil
}

func newManagedImageTestFixture(t *testing.T, name string, minor uint32, sysfsIno, size uint64) *managedImageTestFixture {
	t.Helper()
	store, calls := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	cubestorTestImages(t, name, size, store.sharedDir)
	backing := newTestImagePinFile(t)
	dir := t.TempDir()

	fx := &managedImageTestFixture{
		store:   store,
		calls:   calls,
		backing: backing,
		dir:     dir,
	}
	id := newTestImageIdentity(store, name, minor, sysfsIno, 1, size)
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return id, nil
	}
	store.rememberDevice(name, backing)
	if err := store.loadImageDevices(dir, time.Minute, nil); err != nil {
		t.Fatalf("loadImageDevices failed: %v", err)
	}
	return fx
}

func makeRecoveryImageCubeBox(id string, state cubeboxpb.ContainerState, volNames ...string) *cubeboxstore.CubeBox {
	now := time.Now().UnixNano()
	var st cubeboxstore.Status
	switch state {
	case cubeboxpb.ContainerState_CONTAINER_PAUSED:
		st.PausedAt = now
	case cubeboxpb.ContainerState_CONTAINER_EXITED:
		st.FinishedAt = now
	default:
		st.StartedAt = now
	}
	cb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{ID: id},
		Status:   cubeboxstore.StoreStatus(st),
	}
	for i, vol := range volNames {
		cb.AddContainer(&cubeboxstore.Container{
			Metadata: cubeboxstore.Metadata{
				ID: fmt.Sprintf("%s-c%d", id, i),
				Config: &cubeboxpb.ContainerConfig{
					Image: &imagespb.ImageSpec{
						StorageMedia: imagespb.ImageStorageMediaType_ext4.String(),
						Annotations: map[string]string{
							constants.MasterAnnotationRootfsImageVolume: vol,
						},
					},
				},
			},
			IsPod:  i == 0,
			Status: cubeboxstore.StoreStatus(st),
		})
	}
	return cb
}

func TestAcquireSharedImageVolumeRefCountIdleFIFOAndTTLDetach(t *testing.T) {
	const name = "img-rfs-managed-ttl"
	fx := newManagedImageTestFixture(t, name, 1, 101, cubestorPmemAlignBytes)
	store, calls := fx.store, fx.calls
	ctx := context.Background()

	devA, sizeA, refA, err := store.AcquireSharedImageVolume(ctx, name, "sb-a")
	if err != nil {
		t.Fatalf("first AcquireSharedImageVolume failed: %v", err)
	}
	if devA != fx.backing || sizeA != cubestorPmemAlignBytes || refA == "" {
		t.Fatalf("got dev=%q size=%d ref=%q", devA, sizeA, refA)
	}
	d := store.image.get(name)
	if d == nil || d.pin == nil || isFileClosed(d.pin) {
		t.Fatalf("expected live managed image device with pin, got %+v", d)
	}
	pin1 := d.pin
	if !d.idle.IsZero() {
		t.Fatal("referenced image device must not be in idle FIFO queue")
	}
	if _, err := os.Stat(filepath.Join(fx.dir, name)); err != nil {
		t.Fatalf("expected tmpfs attachment record to exist: %v", err)
	}

	// While refcount > 0, sweeping far in the future must NOT evict or close pin.
	store.sweepImage(ctx, time.Now().Add(time.Hour))
	if store.image.get(name) == nil || isFileClosed(pin1) {
		t.Fatal("active referenced image device must not expire")
	}

	// Second sandbox reuses the exact same attached device and pin FD.
	callsBefore := len(*calls)
	devB, sizeB, refB, err := store.AcquireSharedImageVolume(ctx, name, "sb-b")
	if err != nil {
		t.Fatalf("second AcquireSharedImageVolume failed: %v", err)
	}
	if devB != devA || sizeB != sizeA || refB == "" || refB == refA {
		t.Fatalf("got dev=%q size=%d refB=%q (refA=%q)", devB, sizeB, refB, refA)
	}
	if len(*calls) != callsBefore {
		t.Fatalf("warm acquire should issue no cubestorcli calls, got %v", (*calls)[callsBefore:])
	}
	if store.image.get(name).pin != pin1 {
		t.Fatalf("expected reused pin FD")
	}

	metrics, err := store.GetMetrics(ctx)
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_devices"] != 1 || metrics["image_refs"] != 2 || metrics["image_devices_idle"] != 0 || metrics["image_pins"] != 1 {
		t.Fatalf("unexpected active metrics: %+v", metrics)
	}

	// Releasing only sb-a keeps refcount=1; still out of FIFO queue.
	store.releaseImage(name, refA)
	store.releaseImage(name, refA) // idempotent duplicate release
	if !store.image.get(name).idle.IsZero() {
		t.Fatal("image device with remaining ref must not enter idle FIFO")
	}
	store.sweepImage(ctx, time.Now().Add(time.Hour))
	if store.image.get(name) == nil || isFileClosed(pin1) {
		t.Fatal("image device with remaining ref must not expire")
	}

	// Releasing sb-b drops refcount to 0 and enters the idle FIFO queue.
	store.releaseSandboxImage("sb-b")
	idleEntry := store.image.get(name)
	if idleEntry == nil || idleEntry.idle.IsZero() {
		t.Fatalf("expected image device to enter idle FIFO after last release, got %+v", idleEntry)
	}
	metrics, err = store.GetMetrics(ctx)
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_devices"] != 1 || metrics["image_refs"] != 0 || metrics["image_devices_idle"] != 1 || metrics["image_pins"] != 1 {
		t.Fatalf("unexpected idle metrics: %+v", metrics)
	}

	// Before 60s TTL, sweep keeps both pin and attachment alive.
	store.sweepImage(ctx, idleEntry.idle.Add(59*time.Second))
	if store.image.get(name) == nil || isFileClosed(pin1) {
		t.Fatal("idle image device must not expire before 60s TTL")
	}

	// Re-acquiring before TTL removes from FIFO and reuses pin1 without re-attaching.
	callsBefore = len(*calls)
	_, _, refC, err := store.AcquireSharedImageVolume(ctx, name, "sb-c")
	if err != nil {
		t.Fatalf("re-acquire before TTL failed: %v", err)
	}
	if len(*calls) != callsBefore || store.image.get(name).pin != pin1 {
		t.Fatalf("re-acquire before TTL should reuse device and pin, calls=%v", (*calls)[callsBefore:])
	}
	if !store.image.get(name).idle.IsZero() {
		t.Fatal("re-acquired image device must leave idle FIFO queue")
	}
	// Stale eviction candidate from before re-acquire is ignored.
	if err := store.evictImage(ctx, name, idleEntry); err != nil {
		t.Fatalf("evictImage stale candidate failed: %v", err)
	}
	if store.image.get(name) == nil || isFileClosed(pin1) {
		t.Fatal("stale candidate must not evict re-acquired image device")
	}

	// Release sb-c and expire after 60s TTL -> closes pin, detaches block device, removes tmpfs record.
	store.releaseImage(name, refC)
	idleAt := store.image.get(name).idle
	store.sweepImage(ctx, idleAt.Add(time.Minute))

	if store.image.get(name) != nil {
		t.Fatal("expected expired image device to be evicted")
	}
	if !isFileClosed(pin1) {
		t.Fatal("expected expired image pin FD to be closed")
	}
	if _, err := os.Stat(filepath.Join(fx.dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tmpfs attachment record removed after TTL eviction, err=%v", err)
	}
	var sawDetach bool
	for _, c := range *calls {
		if c == "detach --name "+name {
			sawDetach = true
		}
	}
	if !sawDetach {
		t.Fatalf("expected detach after idle TTL expiry, got calls=%v", *calls)
	}
	metrics, err = store.GetMetrics(ctx)
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_devices"] != 0 || metrics["image_refs"] != 0 || metrics["image_devices_idle"] != 0 || metrics["image_pins"] != 0 {
		t.Fatalf("expected zero image metrics after eviction, got %+v", metrics)
	}
}

func TestAcquireSharedImageVolumeFIFOEvictionOrder(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	ctx := context.Background()

	const (
		vol1 = "img-rfs-fifo-1"
		vol2 = "img-rfs-fifo-2"
	)
	cubestorTestImages(t, vol1, cubestorPmemAlignBytes, store.sharedDir)
	cubestorTestImages(t, vol2, cubestorPmemAlignBytes, store.sharedDir)
	dev1 := newTestImagePinFile(t)
	dev2 := newTestImagePinFile(t)
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		if dev == dev1 {
			return newTestImageIdentity(store, vol1, 1, 11, 1, cubestorPmemAlignBytes), nil
		}
		return newTestImageIdentity(store, vol2, 2, 12, 1, cubestorPmemAlignBytes), nil
	}
	store.rememberDevice(vol1, dev1)
	store.rememberDevice(vol2, dev2)
	if err := store.loadImageDevices(t.TempDir(), time.Minute, nil); err != nil {
		t.Fatalf("loadImageDevices failed: %v", err)
	}
	_ = calls

	_, _, ref1, err := store.AcquireSharedImageVolume(ctx, vol1, "sb-1")
	if err != nil {
		t.Fatalf("acquire vol1 failed: %v", err)
	}
	_, _, ref2, err := store.AcquireSharedImageVolume(ctx, vol2, "sb-2")
	if err != nil {
		t.Fatalf("acquire vol2 failed: %v", err)
	}

	store.releaseImage(vol1, ref1)
	time.Sleep(5 * time.Millisecond)
	store.releaseImage(vol2, ref2)

	t1 := store.image.get(vol1).idle
	t2 := store.image.get(vol2).idle
	if !t2.After(t1) {
		t.Fatalf("expected FIFO timestamps t2 (%v) > t1 (%v)", t2, t1)
	}

	// Sweep at t1 + 60s evicts vol1 only; vol2 stays alive until t2 + 60s.
	store.sweepImage(ctx, t1.Add(time.Minute))
	if store.image.get(vol1) != nil {
		t.Fatal("expected vol1 to be evicted first")
	}
	if store.image.get(vol2) == nil {
		t.Fatal("expected vol2 to remain alive before its own TTL")
	}

	store.sweepImage(ctx, t2.Add(time.Minute))
	if store.image.get(vol2) != nil {
		t.Fatal("expected vol2 to be evicted after its TTL")
	}
}

func TestAcquireSharedImageVolumeConcurrentFirstAcquireOpensSingleFD(t *testing.T) {
	const name = "img-rfs-concurrent-first"
	fx := newManagedImageTestFixture(t, name, 2, 202, cubestorPmemAlignBytes)
	store := fx.store

	const workers = 12
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		sbID := fmt.Sprintf("sb-%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			dev, size, refID, err := store.AcquireSharedImageVolume(context.Background(), name, sbID)
			if err != nil {
				errCh <- err
				return
			}
			if dev != fx.backing || size != cubestorPmemAlignBytes || refID == "" {
				errCh <- fmt.Errorf("unexpected dev=%q size=%d refID=%q", dev, size, refID)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	checkImageFDCount(t, fx.backing, 1)
	d := store.image.get(name)
	if d == nil || len(d.refs) != workers || isFileClosed(d.pin) {
		t.Fatalf("expected %d refs and 1 live pin, got %+v", workers, d)
	}
	for i := 0; i < workers; i++ {
		store.releaseSandboxImage(fmt.Sprintf("sb-%d", i))
	}
	if store.image.get(name).idle.IsZero() {
		t.Fatal("expected volume to enter idle FIFO after all concurrent sandboxes released")
	}
}

func TestSharedImageVolumeDeactivateAndDeleteRespectRefsAndUnpinBeforeDetach(t *testing.T) {
	const name = "img-rfs-gc-detach"
	fx := newManagedImageTestFixture(t, name, 4, 404, cubestorPmemAlignBytes)
	store := fx.store
	ctx := context.Background()

	var (
		failDetach  atomic.Bool
		checkedFile *os.File
		unpinnedOK  bool
	)
	origRun := store.run
	store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 && bare[0] == "detach" {
			unpinnedOK = checkedFile != nil && isFileClosed(checkedFile)
			if failDetach.Load() {
				return cubestorTestJSONError(cubestorErrVolumeBusy, "detach", "device busy"), errors.New("exit status 1")
			}
		}
		return origRun(ctx, bin, args...)
	}

	_, _, refID, err := store.AcquireSharedImageVolume(ctx, name, "sb-active")
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	pin1 := store.image.get(name).pin

	// While referenced by a live sandbox, both Deactivate and Delete must fail with ErrCubestorBusy.
	if err := store.DeactivateSharedImageVolume(ctx, name); !errors.Is(err, ErrCubestorBusy) {
		t.Fatalf("DeactivateSharedImageVolume while in-use = %v, want ErrCubestorBusy", err)
	}
	if err := store.DeleteSharedImageVolume(ctx, name); !errors.Is(err, ErrCubestorBusy) {
		t.Fatalf("DeleteSharedImageVolume while in-use = %v, want ErrCubestorBusy", err)
	}
	if isFileClosed(pin1) || store.image.get(name) == nil {
		t.Fatal("failed in-use deactivate/delete must leave active pin intact")
	}

	// Release ref -> idle in FIFO. Simulate failed detach: pin1 must be closed
	// before detach runs, and entry stays retryable in idle queue.
	store.releaseImage(name, refID)
	failDetach.Store(true)
	checkedFile = pin1
	if err := store.DeactivateSharedImageVolume(ctx, name); !errors.Is(err, ErrCubestorBusy) {
		t.Fatalf("expected busy error on failed detach, got %v", err)
	}
	if !unpinnedOK {
		t.Fatal("expected pin1 to be closed before detach ran")
	}
	if d := store.image.get(name); d == nil || d.idle.IsZero() || d.pin != nil {
		t.Fatalf("expected retryable idle entry with cleared pin after failed detach, got %+v", d)
	}

	// Next acquire recovers a fresh pin2; releasing and deleting closes pin2
	// before detaching and removes the tmpfs record.
	_, _, ref2, err := store.AcquireSharedImageVolume(ctx, name, "sb-next")
	if err != nil {
		t.Fatalf("re-acquire failed: %v", err)
	}
	pin2 := store.image.get(name).pin
	if pin2 == nil || pin2 == pin1 || isFileClosed(pin2) {
		t.Fatalf("expected fresh live pin2, got %v", pin2)
	}
	store.releaseImage(name, ref2)

	failDetach.Store(false)
	unpinnedOK = false
	checkedFile = pin2
	if err := store.DeleteSharedImageVolume(ctx, name); err != nil {
		t.Fatalf("DeleteSharedImageVolume failed: %v", err)
	}
	if !unpinnedOK {
		t.Fatal("expected pin2 to be closed before delete detach ran")
	}
	if store.image.get(name) != nil {
		t.Fatal("expected image entry removed after DeleteSharedImageVolume")
	}
	if _, err := os.Stat(filepath.Join(fx.dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tmpfs record removed after DeleteSharedImageVolume, err=%v", err)
	}
}

func TestAcquireSharedImageVolumeDegradesOnOpenFailureAndRecovers(t *testing.T) {
	const name = "img-rfs-open-err"
	fx := newManagedImageTestFixture(t, name, 3, 303, cubestorPmemAlignBytes)
	store := fx.store
	ctx := context.Background()

	// Device discovery is mocked, but the optional pin really fails to open.
	if err := os.Remove(fx.backing); err != nil {
		t.Fatal(err)
	}

	_, _, ref1, err := store.AcquireSharedImageVolume(ctx, name, "sb-1")
	if err != nil {
		t.Fatalf("AcquireSharedImageVolume should degrade gracefully on open failure: %v", err)
	}
	if d := store.image.get(name); d == nil || d.pin != nil || len(d.refs) != 1 {
		t.Fatalf("expected tracked device with nil pin and 1 ref, got %+v", d)
	}

	if err := os.WriteFile(fx.backing, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, ref2, err := store.AcquireSharedImageVolume(ctx, name, "sb-2")
	if err != nil {
		t.Fatalf("recovery acquire failed: %v", err)
	}
	if d := store.image.get(name); d == nil || d.pin == nil || isFileClosed(d.pin) || len(d.refs) != 2 {
		t.Fatalf("expected live recovered pin and 2 refs, got %+v", d)
	}
	store.releaseImage(name, ref1)
	store.releaseImage(name, ref2)
}

func TestAcquireSharedImageVolumeLegacyMissingBindingDefersRef(t *testing.T) {
	const name = "img-rfs-legacy"
	fx := newManagedImageTestFixture(t, name, 5, 505, cubestorPmemAlignBytes)
	store := fx.store
	ctx := context.Background()

	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{}, errCubestorBindingNotFound
	}
	origRun := store.run
	store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		out, err := origRun(ctx, bin, args...)
		if err == nil && cubestorTestArgs(args)[0] == "attach" {
			cubestorTestImages(t, name, cubestorPmemAlignBytes, store.sharedDir, store.localDir)
		}
		return out, err
	}

	dev, size, refID, err := store.AcquireSharedImageVolume(ctx, name, "sb-legacy")
	if err != nil {
		t.Fatalf("legacy acquire failed: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes || refID == "" {
		t.Fatalf("unexpected dev=%q size=%d refID=%q", dev, size, refID)
	}
	if store.image.get(name) != nil || !store.image.has(name) {
		t.Fatal("expected deferred pending ref recorded")
	}
	if err := store.DeactivateSharedImageVolume(ctx, name); !errors.Is(err, ErrCubestorBusy) {
		t.Fatalf("DeactivateSharedImageVolume with pending ref = %v, want ErrCubestorBusy", err)
	}
	store.releaseSandboxImage("sb-legacy")
	if store.image.has(name) {
		t.Fatal("expected deferred pending ref cleared after releaseSandboxImage")
	}
}

func TestAcquireSharedImageVolumeRejectsUnalignedAndEmptySandbox(t *testing.T) {
	const name = "img-rfs-unaligned-managed"
	fx := newManagedImageTestFixture(t, name, 6, 606, 8192)
	store := fx.store
	ctx := context.Background()

	if _, _, _, err := store.AcquireSharedImageVolume(ctx, name, ""); err == nil || !strings.Contains(err.Error(), "missing image ref owner") {
		t.Fatalf("expected missing owner error, got %v", err)
	}

	if _, _, _, err := store.AcquireSharedImageVolume(ctx, name, "sb-unaligned"); err == nil || !strings.Contains(err.Error(), "2 MiB aligned") {
		t.Fatalf("expected 2 MiB alignment error, got %v", err)
	}
	if store.image.has(name) {
		t.Fatal("unaligned volume must not be tracked in image pool")
	}
	if _, err := os.Stat(filepath.Join(fx.dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unaligned volume must not leave tmpfs record, err=%v", err)
	}
}

func TestSharedImageVolumeRestartRecoveryAndIdleEviction(t *testing.T) {
	const (
		volLive    = "img-rfs-live"
		volIdle    = "img-rfs-idle"
		volPaused  = "img-rfs-paused"
		volAdopted = "img-rfs-adopted"
	)
	store, calls := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	ctx := context.Background()

	devMap := map[string]string{
		volLive:    newTestImagePinFile(t),
		volIdle:    newTestImagePinFile(t),
		volPaused:  newTestImagePinFile(t),
		volAdopted: "/dev/null",
	}
	idByDev := map[string]cubestorDeviceIdentity{
		devMap[volLive]:    newTestImageIdentity(store, volLive, 1, 701, 1, cubestorPmemAlignBytes),
		devMap[volIdle]:    newTestImageIdentity(store, volIdle, 2, 702, 1, cubestorPmemAlignBytes),
		devMap[volPaused]:  newTestImageIdentity(store, volPaused, 3, 703, 1, cubestorPmemAlignBytes),
		devMap[volAdopted]: newTestImageIdentity(store, volAdopted, 4, 704, 1, cubestorPmemAlignBytes),
	}
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		id, ok := idByDev[dev]
		if !ok {
			return cubestorDeviceIdentity{}, errCubestorDeviceNotAttached
		}
		return id, nil
	}
	origRun := store.run
	store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 && bare[0] == "devices" {
			return []byte(fmt.Sprintf("%s name %s plugin cubestor\n", devMap[volAdopted], volAdopted)), nil
		}
		return origRun(ctx, bin, args...)
	}

	dir := t.TempDir()
	prevDir := cubestorImageDir
	cubestorImageDir = dir
	t.Cleanup(func() { cubestorImageDir = prevDir })

	// Seed tmpfs records for volLive, volIdle, and volPaused; leave volAdopted
	// unrecorded to exercise listDevices adoption on upgrade/restart.
	tmpPool := &memoryDevices{dir: dir}
	for _, vol := range []string{volLive, volIdle, volPaused} {
		dev := devMap[vol]
		if err := tmpPool.save(vol, memoryAttachment{Path: dev, Binding: idByDev[dev]}); err != nil {
			t.Fatalf("seed tmpfs record %s: %v", vol, err)
		}
	}

	liveBox := makeRecoveryImageCubeBox("sb-running", cubeboxpb.ContainerState_CONTAINER_RUNNING, volLive)
	pausedBox := makeRecoveryImageCubeBox("sb-paused", cubeboxpb.ContainerState_CONTAINER_PAUSED, volPaused)
	deadExitedBox := makeRecoveryImageCubeBox("sb-exited", cubeboxpb.ContainerState_CONTAINER_EXITED, volIdle)
	adoptedBox := makeRecoveryImageCubeBox("sb-adopted", cubeboxpb.ContainerState_CONTAINER_RUNNING, volAdopted)

	l := &local{
		config:          &Config{},
		cubestorManager: store,
		cubeboxAPI:      testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{liveBox, pausedBox, deadExitedBox, adoptedBox}},
	}
	if err := l.startCubestorImageFor(store); err != nil {
		t.Fatalf("startCubestorImageFor failed: %v", err)
	}
	if store.image.ttl != time.Minute {
		t.Fatalf("default image TTL = %v, want 1m", store.image.ttl)
	}

	// Live and adopted volumes must have active refs, live pins, and NOT be in idle FIFO.
	for _, vol := range []string{volLive, volAdopted} {
		d := store.image.get(vol)
		if d == nil || len(d.refs) != 1 || d.pin == nil || isFileClosed(d.pin) || !d.idle.IsZero() {
			t.Fatalf("expected active recovered volume %s, got %+v", vol, d)
		}
	}
	// Paused and dead exited sandboxes must NOT hold refs -> entries start in idle FIFO.
	for _, vol := range []string{volIdle, volPaused} {
		d := store.image.get(vol)
		if d == nil || len(d.refs) != 0 || d.idle.IsZero() {
			t.Fatalf("expected idle recovered volume %s, got %+v", vol, d)
		}
	}

	// Sweep after TTL detaches volIdle and volPaused, while keeping volLive and volAdopted.
	store.sweepImage(ctx, time.Now().Add(2*time.Minute))
	if store.image.get(volIdle) != nil || store.image.get(volPaused) != nil {
		t.Fatal("expected idle recovered volumes to be detached after TTL")
	}
	if store.image.get(volLive) == nil || store.image.get(volAdopted) == nil {
		t.Fatal("active recovered volumes must survive idle sweep")
	}

	// Releasing sb-running transitions volLive into FIFO and detaches it after TTL.
	store.releaseSandboxImage("sb-running")
	liveIdle := store.image.get(volLive).idle
	if liveIdle.IsZero() {
		t.Fatal("expected volLive to enter idle FIFO after sb-running released")
	}
	store.sweepImage(ctx, liveIdle.Add(time.Minute))
	if store.image.get(volLive) != nil {
		t.Fatal("expected volLive to be evicted after TTL once released")
	}
	var detachedVols int
	for _, c := range *calls {
		if strings.HasPrefix(c, "detach --name ") {
			detachedVols++
		}
	}
	if detachedVols != 3 {
		t.Fatalf("detached count = %d, want 3 (volIdle, volPaused, volLive); calls=%v", detachedVols, *calls)
	}
}

func TestHybridStoreCloseStopsImageSweepAndClosesPinsWithoutDetach(t *testing.T) {
	const name = "img-rfs-close"
	fx := newManagedImageTestFixture(t, name, 7, 707, cubestorPmemAlignBytes)
	store, calls := fx.store, fx.calls
	ctx := context.Background()

	store.runDeviceSweep(store.image)
	_, _, _, err := store.AcquireSharedImageVolume(ctx, name, "sb-close")
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	pin := store.image.get(name).pin
	if pin == nil || isFileClosed(pin) {
		t.Fatal("expected live pin before Close")
	}

	if err := store.Close(ctx); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if !isFileClosed(pin) {
		t.Fatal("expected pin FD to be closed after Close")
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "detach ") {
			t.Fatalf("Close must not detach kernel block devices, got calls=%v", *calls)
		}
	}
	if err := store.Close(ctx); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}

func TestImageDetachSkipsWhenPinnedFileReplaced(t *testing.T) {
	const name = "img-rfs-samefile-drift"
	fx := newManagedImageTestFixture(t, name, 9, 909, cubestorPmemAlignBytes)
	store, calls := fx.store, fx.calls
	ctx := context.Background()

	_, _, refID, err := store.AcquireSharedImageVolume(ctx, name, "sb-drift")
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	pin := store.image.get(name).pin
	if pin == nil || isFileClosed(pin) {
		t.Fatal("expected live pin FD")
	}
	store.releaseImage(name, refID)
	idleAt := store.image.get(name).idle

	// Replace the backing file with a new inode at the same path while pin still
	// points to the unlinked inode. detachManagedDevice must observe
	// !os.SameFile(pinned, current) and refuse to detach.
	if err := os.Remove(fx.backing); err != nil {
		t.Fatalf("remove backing file: %v", err)
	}
	if err := os.WriteFile(fx.backing, []byte("replaced-inode"), 0o600); err != nil {
		t.Fatalf("recreate backing file: %v", err)
	}

	store.sweepImage(ctx, idleAt.Add(time.Minute))
	if store.image.get(name) != nil {
		t.Fatal("expected drifted image entry to be removed from pool")
	}
	if !isFileClosed(pin) {
		t.Fatal("expected old pin FD to be closed")
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "detach ") {
			t.Fatalf("must not detach when pinned file inode drifted, got calls=%v", *calls)
		}
	}
}

func TestHybridStoreCloseRacesWithConcurrentImageOpenPin(t *testing.T) {
	const name = "img-rfs-close-race"
	fx := newManagedImageTestFixture(t, name, 10, 1010, cubestorPmemAlignBytes)
	store := fx.store
	ctx := context.Background()

	// Block the real read-only open until after Close.
	if err := os.Remove(fx.backing); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fx.backing, 0600); err != nil {
		t.Fatal(err)
	}

	acquireDone := make(chan error, 1)
	go func() {
		_, _, _, err := store.AcquireSharedImageVolume(ctx, name, "sb-close-race")
		acquireDone <- err
	}()

	// The recovery record is saved between the two pool-closed checks.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(fx.dir, name)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for attachment record")
		}
		time.Sleep(time.Millisecond)
	}
	if err := store.Close(ctx); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(fx.backing, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = <-acquireDone
	writer.Close()
	checkImageFDCount(t, fx.backing, 0)
	if err == nil || !strings.Contains(err.Error(), "pool closed") {
		t.Fatalf("expected pool closed error after concurrent Close, got %v", err)
	}
	if store.image.get(name) != nil {
		t.Fatal("closed pool must not retain entry from concurrent trackDevice")
	}
	if err := store.Close(ctx); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}

func TestInitHostImagePoolIgnoresPreResetCubeboxRowsAndDrainsTmpfs(t *testing.T) {
	const (
		volTmpfs    = "img-rfs-inithost-tmpfs"
		volPreReset = "img-rfs-inithost-prereset"
	)
	store, calls := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	backing := newTestImagePinFile(t)
	idTmpfs := newTestImageIdentity(store, volTmpfs, 11, 1111, 1, cubestorPmemAlignBytes)
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		if dev == backing {
			return idTmpfs, nil
		}
		return cubestorDeviceIdentity{}, errCubestorDeviceNotAttached
	}

	dir := t.TempDir()
	prevDir := cubestorImageDir
	cubestorImageDir = dir
	t.Cleanup(func() { cubestorImageDir = prevDir })

	tmpPool := &memoryDevices{dir: dir}
	if err := tmpPool.save(volTmpfs, memoryAttachment{Path: backing, Binding: idTmpfs}); err != nil {
		t.Fatalf("seed tmpfs record: %v", err)
	}

	preResetBox := makeRecoveryImageCubeBox("sb-prereset", cubeboxpb.ContainerState_CONTAINER_RUNNING, volPreReset)
	l := &local{
		config:          &Config{},
		cubestorManager: store,
		cubeboxAPI:      testRecoveryCubeboxAPI{boxes: []*cubeboxstore.CubeBox{preResetBox}},
	}
	// InitHost passes recoverOwners=false so pre-reset rows cannot create ghost refs.
	if err := l.initCubestorImageFor(store, false); err != nil {
		t.Fatalf("initCubestorImageFor(false) failed: %v", err)
	}
	if store.image == nil {
		t.Fatal("expected store.image to be initialized")
	}
	if store.image.has(volPreReset) {
		t.Fatal("pre-reset cubebox row must not create ghost image ref during InitHost")
	}
	d := store.image.get(volTmpfs)
	if d == nil || len(d.refs) != 0 || d.idle.IsZero() {
		t.Fatalf("expected surviving tmpfs record to start idle, got %+v", d)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "devices") {
			t.Fatalf("InitHost must not enumerate devices for pre-reset rows, got calls=%v", *calls)
		}
	}

	// Surviving tmpfs attachment drains via TTL sweep.
	store.sweepImage(context.Background(), d.idle.Add(time.Minute))
	if store.image.get(volTmpfs) != nil {
		t.Fatal("expected surviving tmpfs attachment to drain after TTL")
	}
}

func TestManagedImageVolumeConcurrentAcquireReleaseSweepDeactivateRace(t *testing.T) {
	const name = "img-rfs-managed-race"
	fx := newManagedImageTestFixture(t, name, 8, 808, cubestorPmemAlignBytes)
	store := fx.store
	store.image.ttl = 5 * time.Millisecond
	ctx := context.Background()

	var (
		mu       sync.Mutex
		attached = true
		opened   []*os.File
	)
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		isAttached := attached
		mu.Unlock()
		if !isAttached {
			return cubestorDeviceIdentity{}, errCubestorDeviceNotAttached
		}
		return newTestImageIdentity(store, name, 8, 808, 1, cubestorPmemAlignBytes), nil
	}
	origRun := store.run
	store.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 {
			switch bare[0] {
			case "attach":
				mu.Lock()
				attached = true
				mu.Unlock()
				return []byte("device /dev/null\n"), nil
			case "detach":
				mu.Lock()
				for i, f := range opened {
					if !isFileClosed(f) {
						t.Errorf("pin FD #%d still open when detach ran", i)
					}
				}
				attached = false
				mu.Unlock()
			}
		}
		return origRun(ctx, bin, args...)
	}

	store.runDeviceSweep(store.image)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		sbID := fmt.Sprintf("sb-race-%d", g)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _, refID, err := store.AcquireSharedImageVolume(ctx, name, sbID)
				if err == nil && refID != "" {
					store.image.mu.Lock()
					pin := store.image.entries[name].pin
					store.image.mu.Unlock()
					mu.Lock()
					opened = append(opened, pin)
					mu.Unlock()
					time.Sleep(2 * time.Millisecond)
					store.releaseImage(name, refID)
				}
				time.Sleep(3 * time.Millisecond)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			_ = store.DeactivateSharedImageVolume(ctx, name)
			time.Sleep(4 * time.Millisecond)
		}
	}()
	wg.Wait()

	if err := store.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	mu.Lock()
	files := append([]*os.File(nil), opened...)
	mu.Unlock()
	if len(files) == 0 {
		t.Fatal("expected at least one pin FD to be opened")
	}
	for i, f := range files {
		if !isFileClosed(f) {
			t.Fatalf("opened pin FD #%d was not closed after Close", i)
		}
	}
}

func TestImageDeviceCloseDuringLegacyAcquire(t *testing.T) {
	const name = "img-close-legacy"
	fx := newManagedImageTestFixture(t, name, 5, 505, cubestorPmemAlignBytes)
	s := fx.store
	run := s.run
	s.run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "info" {
			return fmt.Appendf(nil, "%d", cubestorPmemAlignBytes), nil
		}
		return run(ctx, bin, args...)
	}
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		_ = s.Close(t.Context())
		return cubestorDeviceIdentity{}, errCubestorBindingNotFound
	}
	acquire := func() {
		t.Helper()
		_, _, _, err := s.AcquireSharedImageVolume(t.Context(), name, "sb")
		if err == nil || !strings.Contains(err.Error(), "pool closed") || s.image.has(name) {
			t.Fatalf("expected closed pool and no pending ref, got %v", err)
		}
	}
	acquire()
	before := len(*fx.calls)
	acquire()
	if len(*fx.calls) != before {
		t.Fatalf("unexpected CLI calls after close: %v", (*fx.calls)[before:])
	}
}
