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
	"testing"
	"time"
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
	var sawImportWithVerifyAndType bool
	for _, c := range *calls {
		if strings.HasPrefix(c, "import ") && strings.Contains(c, "--verify") && strings.Contains(c, "--type image") {
			sawImportWithVerifyAndType = true
		}
	}
	if !sawImportWithVerifyAndType {
		t.Fatalf("expected import call with --verify and --type image, got: %v", *calls)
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

func TestEnsureSharedImageVolumeWaitsForConcurrentPeerImport(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	origRun := store.run
	infoChecks := 0
	store.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 && bare[0] == "import" {
			// Simulate peer having just created the file with incomplete header.
			_ = os.WriteFile(filepath.Join(store.sharedDir, "img-rfs-race"), []byte("partial"), 0o600)
			return cubestorTestJSONError(cubestorErrVolumeAlreadyExists, "import", "cubestorcli: already exists"), errors.New("exit status 1")
		}
		if len(bare) > 0 && bare[0] == "info" {
			infoChecks++
			if infoChecks == 2 {
				// First poll sees an all-zero header while peer is still streaming.
				return cubestorTestJSONError("VOLUME_CORRUPT", "info", "cubestor image byte order does not match this host"), errors.New("exit status 1")
			}
			if infoChecks >= 3 {
				// Peer finishes streaming and writes FULL header.
				cubestorTestImages(t, "img-rfs-race", 8192, store.sharedDir)
			}
		}
		return origRun(ctx, name, args...)
	}

	err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-race", func(_ context.Context, dstPath string) error {
		return os.WriteFile(dstPath, make([]byte, 8192), 0o600)
	})
	if err != nil {
		t.Fatalf("EnsureSharedImageVolume should wait for concurrent peer import: %v", err)
	}
}

func TestAttachDeactivateAndDeleteSharedImageVolume(t *testing.T) {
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

	dev, size, err := store.AttachSharedImageVolume(context.Background(), "img-rfs-3")
	if err != nil {
		t.Fatalf("AttachSharedImageVolume failed: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
		t.Fatalf("got dev=%q size=%d, want /dev/nbd7 %d", dev, size, cubestorPmemAlignBytes)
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

	t.Run("non-header codes, unsupported version, and malformed info fail fast", func(t *testing.T) {
		cases := []struct {
			name string
			out  string
			err  error
		}{
			{
				name: "CONFIG_INVALID with EOF message",
				out:  `{"version":1,"code":"CONFIG_INVALID","errno":22,"errno_name":"EINVAL","command":"info","message":"unexpected EOF"}`,
				err:  errors.New("exit status 22"),
			},
			{
				name: "unknown FUTURE_CODE with EOF message",
				out:  `{"version":1,"code":"FUTURE_CODE","errno":5,"errno_name":"EIO","command":"info","message":"unexpected EOF"}`,
				err:  errors.New("exit status 5"),
			},
			{
				name: "unsupported version 2 with read header I/O message",
				out:  `{"version":2,"code":"IO_ERROR","errno":5,"errno_name":"EIO","command":"info","message":"read header: Input/output error"}`,
				err:  errors.New("exit status 5"),
			},
			{
				name: "malformed parseCubestorInfo virtual_size",
				out:  "virtual_size not-a-number\n",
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
						return []byte(tc.out + "\n"), tc.err
					}
					return nil, nil
				}
				err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-fastfail", func(context.Context, string) error {
					t.Fatal("fetcher must not be called on non-retryable info error")
					return nil
				})
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if infoCalls != 1 {
					t.Fatalf("expected single info call (fail-fast), got %d", infoCalls)
				}
			})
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

	t.Run("failed peer import vanishing is detected via infoOverlay without sharedDir", func(t *testing.T) {
		store, _ := newFakeCubestorStore(t)
		sharedDir := store.sharedDir
		store.sharedDir = "" // plugin/config mode: no local POSIX sharedDir
		store.configPath = "/etc/cubestor.conf"
		origRun := store.run
		infoCalls := 0
		imported := false
		store.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			bare := cubestorTestArgs(args)
			if len(bare) > 0 && bare[0] == "info" {
				infoCalls++
				if infoCalls == 1 {
					return cubestorTestJSONError("IO_ERROR", "info", "read header /shared/img-rfs-vanish: Input/output error"), errors.New("exit status 1")
				}
				return cubestorTestJSONError(cubestorErrVolumeNotFound, "info", "info: img-rfs-vanish not found"), errors.New("exit status 1")
			}
			if len(bare) > 0 && bare[0] == "import" {
				imported = true
				cubestorTestImages(t, "img-rfs-vanish", cubestorPmemAlignBytes, sharedDir, store.localDir)
				return nil, nil
			}
			return origRun(ctx, name, args...)
		}
		err := store.EnsureSharedImageVolume(context.Background(), "img-rfs-vanish", func(_ context.Context, dstPath string) error {
			return os.WriteFile(dstPath, make([]byte, 4096), 0o600)
		})
		if err != nil {
			t.Fatalf("EnsureSharedImageVolume should recover after vanished peer import: %v", err)
		}
		if !imported {
			t.Fatal("expected local import after peer import vanished")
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

func TestAttachSharedImageVolumeRejectsUnalignedSize(t *testing.T) {
	store, calls := newFakeCubestorStore(t)
	cubestorTestImages(t, "img-rfs-unaligned", 8192, store.sharedDir)

	if _, _, err := store.AttachSharedImageVolume(context.Background(), "img-rfs-unaligned"); err == nil || !strings.Contains(err.Error(), "2 MiB aligned") {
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

func TestAttachSharedImageVolumeLocalPolicyFlags(t *testing.T) {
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
			dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
			if err != nil || dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
				t.Fatalf("attach returned dev=%q size=%d err=%v", dev, size, err)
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

func newTestImagePinFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "backing-dev")
	if err := os.WriteFile(p, []byte("ext4-image-data"), 0o600); err != nil {
		t.Fatalf("create backing file: %v", err)
	}
	return p
}

func isFileClosed(f *os.File) bool {
	if f == nil {
		return true
	}
	_, err := f.Stat()
	return err != nil
}

func currentImagePin(s *HybridStore, name string) (imagePin, bool) {
	s.imagePinMu.Lock()
	defer s.imagePinMu.Unlock()
	pin, ok := s.imagePins[name]
	return pin, ok
}

type imagePinTestFixture struct {
	store     *HybridStore
	calls     *[]string
	name      string
	backing   string
	openCalls atomic.Int32
	readCalls atomic.Int32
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

func newImagePinTestFixture(t *testing.T, name string, minor uint32, sysfsIno, size uint64) *imagePinTestFixture {
	t.Helper()
	store, calls := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	cubestorTestImages(t, name, size, store.sharedDir)
	backing := newTestImagePinFile(t)

	fx := &imagePinTestFixture{
		store:   store,
		calls:   calls,
		name:    name,
		backing: backing,
	}
	id := newTestImageIdentity(store, name, minor, sysfsIno, 1, size)
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		fx.readCalls.Add(1)
		return id, nil
	}
	store.imageOpenFn = func(string) (*os.File, error) {
		fx.openCalls.Add(1)
		return os.Open(backing)
	}
	return fx
}

func TestAttachSharedImageVolumePinsAndReusesSingleReadOnlyFD(t *testing.T) {
	const name = "img-rfs-pin-reuse"
	fx := newImagePinTestFixture(t, name, 1, 101, cubestorPmemAlignBytes)
	store, calls := fx.store, fx.calls

	dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("first AttachSharedImageVolume failed: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
		t.Fatalf("got dev=%q size=%d, want /dev/nbd7 %d", dev, size, cubestorPmemAlignBytes)
	}
	if fx.openCalls.Load() != 1 {
		t.Fatalf("open calls after first attach = %d, want 1", fx.openCalls.Load())
	}
	if fx.readCalls.Load() != 1 {
		t.Fatalf("readDevice calls after first attach = %d, want 1", fx.readCalls.Load())
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "info ") && strings.Contains(c, "--size") {
			t.Fatalf("unexpected info --size fallback when identity provides SizeBytes: %v", *calls)
		}
	}

	pin1, ok := currentImagePin(store, name)
	if !ok || pin1.file == nil || isFileClosed(pin1.file) {
		t.Fatalf("expected live pinned FD after first attach, got ok=%v pin=%+v", ok, pin1)
	}
	metrics, err := store.GetMetrics(context.Background())
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_pins"] != 1 {
		t.Fatalf("image_pins metric = %d, want 1", metrics["image_pins"])
	}

	// Hold restoreLocks to prove a warm fast-path hit does not block on it,
	// reuses the same FD, and performs only a single identity lookup.
	releaseRestore := store.restoreLocks.lock(name)
	defer releaseRestore()

	dev2, size2, err := store.AttachSharedImageVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("second AttachSharedImageVolume failed: %v", err)
	}
	if dev2 != dev || size2 != size {
		t.Fatalf("second attach got dev=%q size=%d, want %q %d", dev2, size2, dev, size)
	}
	if fx.openCalls.Load() != 1 {
		t.Fatalf("open calls after warm reuse = %d, want 1", fx.openCalls.Load())
	}
	if fx.readCalls.Load() != 2 {
		t.Fatalf("readDevice calls after warm reuse = %d, want 2 (1 per attach)", fx.readCalls.Load())
	}
	pin2, ok := currentImagePin(store, name)
	if !ok || pin2.file != pin1.file {
		t.Fatalf("expected same *os.File reused, got %p vs %p", pin2.file, pin1.file)
	}
}

func TestAttachSharedImageVolumeConcurrentFirstAttachOpensSingleFD(t *testing.T) {
	const name = "img-rfs-concurrent"
	fx := newImagePinTestFixture(t, name, 2, 202, cubestorPmemAlignBytes)
	store, calls := fx.store, fx.calls

	store.imageOpenFn = func(string) (*os.File, error) {
		fx.openCalls.Add(1)
		time.Sleep(15 * time.Millisecond)
		return os.Open(fx.backing)
	}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
			if err != nil {
				errs[idx] = err
				return
			}
			if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
				errs[idx] = fmt.Errorf("unexpected dev=%q size=%d", dev, size)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	if fx.openCalls.Load() != 1 {
		t.Fatalf("concurrent first attach opened FD %d times, want 1", fx.openCalls.Load())
	}
	attachCount := 0
	for _, c := range *calls {
		if strings.HasPrefix(c, "attach ") {
			attachCount++
		}
	}
	if attachCount != 1 {
		t.Fatalf("concurrent first attach invoked attach %d times, want 1 (%v)", attachCount, *calls)
	}
	pin, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin.file) {
		t.Fatalf("expected one live pin after concurrent first attach, got ok=%v pin=%+v", ok, pin)
	}
}

func TestAttachSharedImageVolumeReplacesPinOnBindingOrPathChange(t *testing.T) {
	const name = "img-rfs-rebind"
	fx := newImagePinTestFixture(t, name, 1, 301, cubestorPmemAlignBytes)
	store := fx.store

	var mu sync.Mutex
	curDev := "/dev/ublkb1"
	curID := newTestImageIdentity(store, name, 1, 301, 1, cubestorPmemAlignBytes)

	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		mu.Lock()
		dev := curDev
		mu.Unlock()
		switch bare[0] {
		case "attach":
			return []byte("device " + dev + "\n"), nil
		case "devices":
			return []byte(strings.TrimPrefix(dev, "/dev/") + " size 2097152 plugin cubestor name " + name + "\n"), nil
		default:
			return []byte("ok\n"), nil
		}
	}
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		defer mu.Unlock()
		if dev != curDev {
			return cubestorDeviceIdentity{}, os.ErrNotExist
		}
		return curID, nil
	}

	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("initial attach failed: %v", err)
	}
	pin1, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin1.file) {
		t.Fatalf("expected live pin1, got ok=%v", ok)
	}

	// Same path, generation bumped (same-slot re-attach).
	mu.Lock()
	curID.Gen = 2
	mu.Unlock()
	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("rebind attach failed: %v", err)
	}
	pin2, ok := currentImagePin(store, name)
	if !ok || pin2.file == pin1.file || isFileClosed(pin2.file) {
		t.Fatalf("expected new live pin2 after Gen change, got pin2=%+v", pin2)
	}
	if !isFileClosed(pin1.file) {
		t.Fatal("expected previous pin1 FD to be closed after Gen change")
	}

	// Device path and sysfs_ino changed.
	mu.Lock()
	curDev = "/dev/ublkb2"
	curID.Minor = 2
	curID.SysfsIno = 302
	mu.Unlock()
	dev3, _, err := store.AttachSharedImageVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("path change attach failed: %v", err)
	}
	if dev3 != "/dev/ublkb2" {
		t.Fatalf("dev3 = %q, want /dev/ublkb2", dev3)
	}
	pin3, ok := currentImagePin(store, name)
	if !ok || pin3.path != "/dev/ublkb2" || pin3.file == pin2.file || isFileClosed(pin3.file) {
		t.Fatalf("expected new live pin3 on /dev/ublkb2, got pin3=%+v", pin3)
	}
	if !isFileClosed(pin2.file) {
		t.Fatal("expected previous pin2 FD to be closed after path change")
	}
	if fx.openCalls.Load() != 3 {
		t.Fatalf("open calls = %d, want 3", fx.openCalls.Load())
	}
}

func TestAttachSharedImageVolumeSkipsPinWithoutUnifiedBinding(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	const name = "img-rfs-legacy"
	cubestorTestImages(t, name, cubestorPmemAlignBytes, store.sharedDir)
	origRun := store.run
	store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		out, err := origRun(ctx, path, args...)
		if err == nil && len(cubestorTestArgs(args)) > 0 && cubestorTestArgs(args)[0] == "attach" {
			cubestorTestImages(t, name, cubestorPmemAlignBytes, store.sharedDir, store.localDir)
		}
		return out, err
	}

	var openCalls atomic.Int32
	store.imageOpenFn = func(string) (*os.File, error) {
		openCalls.Add(1)
		return nil, errors.New("must not open without unified binding")
	}

	dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("AttachSharedImageVolume failed: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
		t.Fatalf("got dev=%q size=%d, want /dev/nbd7 %d", dev, size, cubestorPmemAlignBytes)
	}
	if openCalls.Load() != 0 {
		t.Fatalf("open calls = %d, want 0 for pre-binding device", openCalls.Load())
	}
	metrics, err := store.GetMetrics(context.Background())
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_pins"] != 0 {
		t.Fatalf("image_pins = %d, want 0", metrics["image_pins"])
	}
}

func TestAttachSharedImageVolumeDegradesOnOpenFailureAndRecovers(t *testing.T) {
	const name = "img-rfs-open-err"
	fx := newImagePinTestFixture(t, name, 3, 303, cubestorPmemAlignBytes)
	store := fx.store

	var mu sync.Mutex
	curGen := uint64(1)
	failOpen := true

	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		gen := curGen
		mu.Unlock()
		return newTestImageIdentity(store, name, 3, 303, gen, cubestorPmemAlignBytes), nil
	}
	store.imageOpenFn = func(string) (*os.File, error) {
		mu.Lock()
		shouldFail := failOpen
		mu.Unlock()
		if shouldFail {
			return nil, os.ErrPermission
		}
		return os.Open(fx.backing)
	}

	// Open failure degrades gracefully without failing attach.
	dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("AttachSharedImageVolume should succeed when pin open fails: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
		t.Fatalf("got dev=%q size=%d", dev, size)
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected no pin recorded after open failure")
	}

	// Subsequent attach recovers and pins the FD.
	mu.Lock()
	failOpen = false
	mu.Unlock()
	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("recovery attach failed: %v", err)
	}
	pin1, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin1.file) {
		t.Fatalf("expected live pin after recovery, got ok=%v", ok)
	}

	// If binding changes later and re-open fails, stale FD must be evicted and closed.
	mu.Lock()
	curGen = 2
	failOpen = true
	mu.Unlock()
	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("rebind attach with failing open should still succeed: %v", err)
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected mismatched stale pin to be evicted when re-open fails")
	}
	if !isFileClosed(pin1.file) {
		t.Fatal("expected evicted stale pin FD to be closed")
	}
}

func TestSharedImageVolumeUnpinsBeforeDetachAndRecoversFromDetachFailure(t *testing.T) {
	const name = "img-rfs-gc-recover"
	fx := newImagePinTestFixture(t, name, 4, 404, cubestorPmemAlignBytes)
	store := fx.store

	var mu sync.Mutex
	failDetach := true
	var observedClosedBeforeDetach bool
	var checkedFile *os.File

	origRun := store.run
	store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) > 0 && bare[0] == "detach" {
			mu.Lock()
			f := checkedFile
			shouldFail := failDetach
			mu.Unlock()
			if f != nil && isFileClosed(f) {
				if _, ok := currentImagePin(store, name); !ok {
					observedClosedBeforeDetach = true
				}
			}
			if shouldFail {
				return []byte("device busy"), errors.New("exit status 16")
			}
		}
		return origRun(ctx, path, args...)
	}

	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}
	pin1, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin1.file) {
		t.Fatalf("expected live pin1, got ok=%v", ok)
	}

	// Failed GC detach still unpinned before detach, returns the original error,
	// and leaves no closed FD in the table.
	mu.Lock()
	checkedFile = pin1.file
	mu.Unlock()
	err := store.DeactivateSharedImageVolume(context.Background(), name)
	if err == nil || !strings.Contains(err.Error(), "device busy") {
		t.Fatalf("expected original detach error, got %v", err)
	}
	if !observedClosedBeforeDetach {
		t.Fatal("expected pin1 to be removed and closed before detach ran")
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected no pin entry remaining after failed detach")
	}
	metrics, err := store.GetMetrics(context.Background())
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_pins"] != 0 {
		t.Fatalf("image_pins = %d, want 0 after failed detach", metrics["image_pins"])
	}

	// Next attach re-verifies the still-attached device and establishes a fresh pin.
	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("re-attach after failed detach failed: %v", err)
	}
	pin2, ok := currentImagePin(store, name)
	if !ok || pin2.file == pin1.file || isFileClosed(pin2.file) {
		t.Fatalf("expected fresh live pin2, got ok=%v pin2=%+v", ok, pin2)
	}

	// Retry GC delete succeeds and closes pin2 before detaching.
	mu.Lock()
	failDetach = false
	observedClosedBeforeDetach = false
	checkedFile = pin2.file
	mu.Unlock()
	if err := store.DeleteSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("DeleteSharedImageVolume failed: %v", err)
	}
	if !observedClosedBeforeDetach {
		t.Fatal("expected pin2 to be removed and closed before delete detach ran")
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected pin table empty after DeleteSharedImageVolume")
	}
}

func TestAttachSharedImageVolumeUnalignedCleanupVerifiesBindingUnderWriteLock(t *testing.T) {
	t.Run("detaches matching unaligned binding without pinning", func(t *testing.T) {
		const name = "img-rfs-unaligned-id"
		fx := newImagePinTestFixture(t, name, 5, 505, 8192)
		store, calls := fx.store, fx.calls

		store.imageOpenFn = func(string) (*os.File, error) {
			fx.openCalls.Add(1)
			return nil, errors.New("must not pin unaligned volume")
		}

		if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err == nil || !strings.Contains(err.Error(), "2 MiB aligned") {
			t.Fatalf("expected 2 MiB alignment error, got %v", err)
		}
		if fx.openCalls.Load() != 0 {
			t.Fatalf("open calls = %d, want 0", fx.openCalls.Load())
		}
		var sawDetach bool
		for _, c := range *calls {
			if c == "detach --name "+name {
				sawDetach = true
			}
		}
		if !sawDetach {
			t.Fatalf("expected detach of matching unaligned binding, got %v", *calls)
		}
	})

	t.Run("does not detach replacement binding after lock handoff", func(t *testing.T) {
		const name = "img-rfs-unaligned-rebound"
		fx := newImagePinTestFixture(t, name, 6, 606, 8192)
		store, calls := fx.store, fx.calls

		store.readDevice = func(string) (cubestorDeviceIdentity, error) {
			if fx.readCalls.Add(1) == 1 {
				return newTestImageIdentity(store, name, 6, 606, 1, 8192), nil
			}
			// Simulate the device being rebound with a newer generation before
			// cleanupUnalignedImageAttachment acquires the exclusive lock.
			return newTestImageIdentity(store, name, 6, 606, 2, cubestorPmemAlignBytes), nil
		}

		if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err == nil || !strings.Contains(err.Error(), "2 MiB aligned") {
			t.Fatalf("expected 2 MiB alignment error, got %v", err)
		}
		for _, c := range *calls {
			if strings.HasPrefix(c, "detach ") {
				t.Fatalf("must not detach replaced binding (Gen 2), got calls=%v", *calls)
			}
		}
	})
}

func TestHybridStoreCloseDuringImageOpenPreventsLeakAndIsIdempotent(t *testing.T) {
	const name = "img-rfs-close-race"
	fx := newImagePinTestFixture(t, name, 7, 707, cubestorPmemAlignBytes)
	store, calls := fx.store, fx.calls

	openedCh := make(chan *os.File, 1)
	releaseCh := make(chan struct{})
	store.imageOpenFn = func(string) (*os.File, error) {
		f, err := os.Open(fx.backing)
		if err != nil {
			return nil, err
		}
		openedCh <- f
		<-releaseCh
		return f, nil
	}

	attachDone := make(chan error, 1)
	go func() {
		_, _, err := store.AttachSharedImageVolume(context.Background(), name)
		attachDone <- err
	}()

	var openedFile *os.File
	select {
	case openedFile = <-openedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for imageOpenFn")
	}

	// Close finishes while AttachSharedImageVolume is between os.Open and registration.
	if err := store.Close(context.Background()); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	close(releaseCh)

	if err := <-attachDone; err != nil {
		t.Fatalf("AttachSharedImageVolume failed: %v", err)
	}

	if !isFileClosed(openedFile) {
		t.Fatal("expected FD opened before Close to be closed instead of leaked")
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected no pin registered after Close")
	}
	metrics, err := store.GetMetrics(context.Background())
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_pins"] != 0 {
		t.Fatalf("image_pins = %d, want 0 after Close", metrics["image_pins"])
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "detach ") {
			t.Fatalf("Close must not detach kernel block devices, got calls=%v", *calls)
		}
	}

	// Repeated Close calls must be idempotent and safe.
	if err := store.Close(context.Background()); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}

func TestAttachAndDeactivateSharedImageVolumeConcurrentRace(t *testing.T) {
	const name = "img-rfs-hammer"
	fx := newImagePinTestFixture(t, name, 8, 808, cubestorPmemAlignBytes)
	store := fx.store

	// Track attached state across both attach and detach so concurrent workers
	// exercise genuine cold attaches, warm fast-path hits, re-pins, and detaches.
	var devMu sync.Mutex
	isAttached := false
	var cliAttachCalls, cliDetachCalls atomic.Int32
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		if len(bare) == 0 {
			return []byte("ok\n"), nil
		}
		devMu.Lock()
		defer devMu.Unlock()
		switch bare[0] {
		case "attach":
			cliAttachCalls.Add(1)
			isAttached = true
			return []byte("name " + name + "\ndevice /dev/nbd7\nsize 2097152\n"), nil
		case "detach":
			cliDetachCalls.Add(1)
			isAttached = false
			return []byte("ok\n"), nil
		case "devices":
			if isAttached {
				return []byte("nbd7 size 2097152 plugin cubestor name " + name + "\n"), nil
			}
			return []byte(""), nil
		default:
			return []byte("ok\n"), nil
		}
	}

	var openedMu sync.Mutex
	var openedFiles []*os.File
	store.imageOpenFn = func(string) (*os.File, error) {
		f, err := os.Open(fx.backing)
		if err != nil {
			return nil, err
		}
		openedMu.Lock()
		openedFiles = append(openedFiles, f)
		openedMu.Unlock()
		return f, nil
	}

	const (
		attachWorkers     = 4
		deactivateWorkers = 2
		itersPerWorker    = 15
	)
	var (
		attachOK     atomic.Int32
		deactivateOK atomic.Int32
		errMu        sync.Mutex
		opErrs       []error
	)
	recordErr := func(err error) {
		errMu.Lock()
		opErrs = append(opErrs, err)
		errMu.Unlock()
	}

	var wg sync.WaitGroup
	for i := 0; i < attachWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < itersPerWorker; j++ {
				dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
				if err != nil {
					recordErr(fmt.Errorf("attach failed: %w", err))
					continue
				}
				if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
					recordErr(fmt.Errorf("attach returned unexpected dev=%q size=%d", dev, size))
					continue
				}
				attachOK.Add(1)
			}
		}()
	}
	for i := 0; i < deactivateWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < itersPerWorker; j++ {
				if err := store.DeactivateSharedImageVolume(context.Background(), name); err != nil {
					recordErr(fmt.Errorf("deactivate failed: %w", err))
					continue
				}
				deactivateOK.Add(1)
			}
		}()
	}
	wg.Wait()

	if len(opErrs) > 0 {
		t.Fatalf("concurrent operations produced %d errors (first: %v)", len(opErrs), opErrs[0])
	}
	if want := int32(attachWorkers * itersPerWorker); attachOK.Load() != want {
		t.Fatalf("attach successes = %d, want %d", attachOK.Load(), want)
	}
	if want := int32(deactivateWorkers * itersPerWorker); deactivateOK.Load() != want {
		t.Fatalf("deactivate successes = %d, want %d", deactivateOK.Load(), want)
	}
	if cliAttachCalls.Load() == 0 || cliDetachCalls.Load() != int32(deactivateWorkers*itersPerWorker) {
		t.Fatalf("unexpected CLI counts: attach=%d detach=%d", cliAttachCalls.Load(), cliDetachCalls.Load())
	}

	if err := store.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	openedMu.Lock()
	defer openedMu.Unlock()
	if len(openedFiles) == 0 {
		t.Fatal("expected at least one pin FD to be opened during concurrent stress test")
	}
	for i, f := range openedFiles {
		if !isFileClosed(f) {
			t.Fatalf("opened file #%d leaked after Close", i)
		}
	}
}

func TestAttachSharedImageVolumeFastPathRebindDoesNotClobberNewerPin(t *testing.T) {
	const name = "img-rfs-fast-rebind-race"
	fx := newImagePinTestFixture(t, name, 1, 901, cubestorPmemAlignBytes)
	store := fx.store

	idB1 := newTestImageIdentity(store, name, 1, 901, 1, cubestorPmemAlignBytes)
	idB2 := newTestImageIdentity(store, name, 2, 902, 2, cubestorPmemAlignBytes)

	// Pre-seed ownership with stale B1 and no pin so G1 enters the fast path,
	// reads B1, misses imagePinSatisfied, and must acquire restoreLocks.
	store.rememberDeviceWithIdentity(name, "/dev/ublkb1", idB1, nil)

	var mu sync.Mutex
	curDev := "/dev/ublkb1"
	curID := idB1
	g1SawB1 := make(chan struct{})
	allowG1Continue := make(chan struct{})
	var firstRead atomic.Bool

	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		mu.Lock()
		dev := curDev
		mu.Unlock()
		switch bare[0] {
		case "devices":
			return []byte(strings.TrimPrefix(dev, "/dev/") + " size 2097152 plugin cubestor name " + name + "\n"), nil
		case "attach":
			return []byte("device " + dev + "\n"), nil
		default:
			return []byte("ok\n"), nil
		}
	}
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		d, id := curDev, curID
		mu.Unlock()
		if dev == "/dev/ublkb1" && firstRead.CompareAndSwap(false, true) {
			close(g1SawB1)
			<-allowG1Continue
			return idB1, nil
		}
		if dev != d {
			return cubestorDeviceIdentity{}, os.ErrNotExist
		}
		return id, nil
	}
	var openPaths []string
	var openMu sync.Mutex
	store.imageOpenFn = func(path string) (*os.File, error) {
		openMu.Lock()
		openPaths = append(openPaths, path)
		openMu.Unlock()
		if path == "/dev/ublkb1" {
			return nil, os.ErrNotExist
		}
		return os.Open(fx.backing)
	}

	// Hold restoreLocks so G1 stops right after reading B1 in the fast path,
	// while we switch the device to B2 and let G2 establish pin2.
	holdRestore := store.restoreLocks.lock(name)

	g1DevCh := make(chan string, 1)
	g1ErrCh := make(chan error, 1)
	go func() {
		dev, _, err := store.AttachSharedImageVolume(context.Background(), name)
		g1DevCh <- dev
		g1ErrCh <- err
	}()

	<-g1SawB1

	// Switch live device from B1 to B2 and release G1 to queue on restoreLocks.
	mu.Lock()
	curDev = "/dev/ublkb2"
	curID = idB2
	mu.Unlock()
	close(allowG1Continue)

	// Let G2 establish pin2 while restoreLocks is held, then release G1.
	store.rememberDeviceWithIdentity(name, "/dev/ublkb2", idB2, nil)
	store.pinImageLocked(context.Background(), name, "/dev/ublkb2", idB2)
	pin2, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin2.file) {
		t.Fatalf("expected G2 pin2 to be live, got ok=%v", ok)
	}
	holdRestore()

	if err := <-g1ErrCh; err != nil {
		t.Fatalf("G1 AttachSharedImageVolume failed: %v", err)
	}
	if dev := <-g1DevCh; dev != "/dev/ublkb2" {
		t.Fatalf("G1 returned stale device %q, want /dev/ublkb2", dev)
	}

	after, ok := currentImagePin(store, name)
	if !ok || after.file != pin2.file || isFileClosed(after.file) || !after.binding.matchesCached(idB2) || after.path != "/dev/ublkb2" {
		t.Fatalf("G1 clobbered newer B2 pin: got ok=%v pin=%+v, want B2 pin %+v", ok, after, pin2)
	}
	openMu.Lock()
	for _, p := range openPaths {
		if p == "/dev/ublkb1" {
			t.Fatalf("G1 must not attempt to open stale path /dev/ublkb1, opens=%v", openPaths)
		}
	}
	openMu.Unlock()
}

func TestAttachSharedImageVolumeUnpinsWhenExternalDeviceVanishesAndReattachFails(t *testing.T) {
	const name = "img-rfs-vanish"
	fx := newImagePinTestFixture(t, name, 9, 909, cubestorPmemAlignBytes)
	store := fx.store

	var mu sync.Mutex
	vanished := false

	origRun := store.run
	store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		bare := cubestorTestArgs(args)
		mu.Lock()
		isVanished := vanished
		mu.Unlock()
		if isVanished {
			switch bare[0] {
			case "devices":
				return []byte(""), nil
			case "attach":
				return []byte("daemon unavailable"), errors.New("exit status 1")
			}
		}
		return origRun(ctx, path, args...)
	}
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		isVanished := vanished
		mu.Unlock()
		if isVanished {
			return cubestorDeviceIdentity{}, os.ErrNotExist
		}
		return newTestImageIdentity(store, name, 9, 909, 1, cubestorPmemAlignBytes), nil
	}

	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("initial attach failed: %v", err)
	}
	pin1, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin1.file) {
		t.Fatalf("expected live pin1, got ok=%v", ok)
	}

	// Simulate external device disappearance + re-attach failure.
	mu.Lock()
	vanished = true
	mu.Unlock()
	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err == nil {
		t.Fatal("expected re-attach error after device vanished")
	}

	if !isFileClosed(pin1.file) {
		t.Fatal("expected stale pin1 FD to be closed after device vanished and re-attach failed")
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected stale pin1 entry to be removed")
	}
	metrics, err := store.GetMetrics(context.Background())
	if err != nil {
		t.Fatalf("GetMetrics failed: %v", err)
	}
	if metrics["image_pins"] != 0 {
		t.Fatalf("image_pins = %d, want 0", metrics["image_pins"])
	}
}

func TestAttachSharedImageVolumeDowngradeToMissingBindingUnpinsUnderRestoreLock(t *testing.T) {
	const name = "img-rfs-downgrade"
	fx := newImagePinTestFixture(t, name, 10, 910, cubestorPmemAlignBytes)
	store := fx.store

	origRun := store.run
	store.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		out, err := origRun(ctx, path, args...)
		if err == nil && len(cubestorTestArgs(args)) > 0 && cubestorTestArgs(args)[0] == "attach" {
			cubestorTestImages(t, name, cubestorPmemAlignBytes, store.sharedDir, store.localDir)
		}
		return out, err
	}

	var mu sync.Mutex
	missingBinding := false
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		miss := missingBinding
		mu.Unlock()
		if miss {
			return cubestorDeviceIdentity{}, errCubestorBindingNotFound
		}
		return newTestImageIdentity(store, name, 10, 910, 1, cubestorPmemAlignBytes), nil
	}

	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("initial attach failed: %v", err)
	}
	pin1, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin1.file) {
		t.Fatalf("expected live pin1, got ok=%v", ok)
	}

	// Downgrade to missing unified binding (att.identity == nil). The fast path
	// must NOT unpin outside restoreLocks; it falls through to the slow path and
	// cleans up pin1 under restoreLocks.
	mu.Lock()
	missingBinding = true
	mu.Unlock()

	dev, size, err := store.AttachSharedImageVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("downgraded attach failed: %v", err)
	}
	if dev != "/dev/nbd7" || size != cubestorPmemAlignBytes {
		t.Fatalf("got dev=%q size=%d, want /dev/nbd7 %d", dev, size, cubestorPmemAlignBytes)
	}
	if !isFileClosed(pin1.file) {
		t.Fatal("expected pin1 to be closed after downgrade to missing binding")
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected pin entry removed after downgrade to missing binding")
	}
}

func TestOpenImagePinRejectsNonBlockDeviceAndNilFile(t *testing.T) {
	store, _ := newFakeCubestorStore(t)
	backing := newTestImagePinFile(t)

	// Default real open path must reject non-block files via verifyOpenedImageDevice.
	f, err := store.openImagePin(backing, cubestorDeviceIdentity{
		Major: 259,
		Minor: 1,
		Name:  "img-rfs-nonblk",
	})
	if err == nil || !strings.Contains(err.Error(), "not a block device") {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("expected non-block-device error, got f=%v err=%v", f, err)
	}

	// Custom opener returning (nil, nil) must be rejected so imagePins keeps its
	// non-nil file invariant.
	store.imageOpenFn = func(string) (*os.File, error) {
		return nil, nil
	}
	f, err = store.openImagePin("/dev/ublkb1", cubestorDeviceIdentity{Name: "img-rfs-nil"})
	if err == nil || f != nil {
		t.Fatalf("expected nil-file error, got f=%v err=%v", f, err)
	}
}

func TestAttachSharedImageVolumeFastPathIdentityMismatchUnpinsStaleFD(t *testing.T) {
	const name = "img-rfs-hijacked"
	fx := newImagePinTestFixture(t, name, 11, 911, cubestorPmemAlignBytes)
	store := fx.store

	var mu sync.Mutex
	hijacked := false
	store.readDevice = func(string) (cubestorDeviceIdentity, error) {
		mu.Lock()
		isHijacked := hijacked
		mu.Unlock()
		if isHijacked {
			return newTestImageIdentity(store, "sb-other-rootfs-gen0", 11, 911, 2, cubestorPmemAlignBytes), nil
		}
		return newTestImageIdentity(store, name, 11, 911, 1, cubestorPmemAlignBytes), nil
	}

	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err != nil {
		t.Fatalf("initial attach failed: %v", err)
	}
	pin1, ok := currentImagePin(store, name)
	if !ok || isFileClosed(pin1.file) {
		t.Fatalf("expected live pin1, got ok=%v", ok)
	}

	// Simulate the device binding being replaced by another export: fast path
	// fails identity verification, forgets ownership, and must unpin pin1.
	mu.Lock()
	hijacked = true
	mu.Unlock()
	if _, _, err := store.AttachSharedImageVolume(context.Background(), name); err == nil || !strings.Contains(err.Error(), "failed identity verification") {
		t.Fatalf("expected identity verification error, got %v", err)
	}
	if !isFileClosed(pin1.file) {
		t.Fatal("expected stale pin1 FD to be closed after fast-path identity verification failure")
	}
	if _, ok := currentImagePin(store, name); ok {
		t.Fatal("expected stale pin1 entry removed after fast-path identity verification failure")
	}
}
