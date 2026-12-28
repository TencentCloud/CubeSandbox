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
	"testing"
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
