// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ext4image

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images/erofsimage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// fakePreparer swaps in for the real erofsimage.Preparer; it records the
// request it was given and returns a canned result.
type fakePreparer struct {
	req erofsimage.Request
	err error
}

func (f *fakePreparer) Prepare(_ context.Context, req erofsimage.Request) error {
	f.req = req
	return f.err
}

func withEROFSPreparer(t *testing.T, p rootfsPreparer) *string {
	t.Helper()
	orig := newEROFSPreparer
	var gotBlobDir string
	t.Cleanup(func() { newEROFSPreparer = orig })
	newEROFSPreparer = func(blobDir string) rootfsPreparer { gotBlobDir = blobDir; return p }
	return &gotBlobDir
}

func erofsSpec(annotations map[string]string) *cubeimages.ImageSpec {
	all := map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}
	for k, v := range annotations {
		all[k] = v
	}
	return &cubeimages.ImageSpec{Image: "rfs-1", Annotations: all}
}

// EnsurePmemRootfs with format=erofs calls the preparer with the manifest
// URL annotation passed through unchanged (no cubemaster_http_addr is
// configured in this test, so there is nothing to rewrite), the token and
// expected digest, the composite image path, and never touches the ext4
// artifact download endpoint at all.
func TestEnsurePmemRootfsErofsCallsThePreparerWithTheManifestURLUnchanged(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	ext4Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// t.Fatal from a handler goroutine only marks the test as failed
		// without stopping it (testing.T.FailNow may only be called from
		// the test's own goroutine); t.Error reports the failure safely.
		t.Error("the ext4 artifact download endpoint must never be called for an EROFS spec")
	}))
	defer ext4Server.Close()

	manifestServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer manifestServer.Close()

	prep := &fakePreparer{}
	gotBlobDir := withEROFSPreparer(t, prep)

	manifestURL := manifestServer.URL + "/cube/template/artifact/manifest?artifact_id=rfs-1"
	spec := erofsSpec(map[string]string{
		constants.MasterAnnotationRootfsArtifactURL:    ext4Server.URL,
		constants.MasterAnnotationRootfsArtifactSHA256: "deadbeef",
		constants.MasterAnnotationRootfsManifestURL:    manifestURL,
		constants.MasterAnnotationRootfsArtifactToken:  "tok-1",
		constants.MasterAnnotationRootfsManifestDigest: "sha256:expected",
	})
	ctx := constants.WithImageSpec(context.Background(), spec)

	require.NoError(t, EnsurePmemRootfs(ctx, "cubebox", "rfs-1"))

	require.Equal(t, "tok-1", prep.req.Token)
	require.Equal(t, "sha256:expected", prep.req.ExpectedDigest)
	require.Equal(t, pmem.GetRawImageFilePath("cubebox", "rfs-1"), prep.req.ImagePath)
	require.Equal(t, manifestURL, prep.req.ManifestURL)
	require.Equal(t, erofsimage.BlobDirName, filepath.Base(*gotBlobDir))
}

func TestEnsurePmemRootfsErofsNoManifestURLIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	withEROFSPreparer(t, &fakePreparer{})

	spec := erofsSpec(nil)
	ctx := constants.WithImageSpec(context.Background(), spec)
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-1")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "manifest url is empty")
}

// A 404/410 from the preparer (erofsimage.Unobtainable) is a plain error:
// every node would see the same answer.
func TestEnsurePmemRootfsErofsUnobtainableIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	prep := &fakePreparer{err: fmt.Errorf("fetch manifest: %w", &erofsimage.StatusError{Code: http.StatusNotFound})}
	withEROFSPreparer(t, prep)

	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: "http://master.example/cube/template/artifact/manifest"})
	ctx := constants.WithImageSpec(context.Background(), spec)
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-1")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
}

// Any other preparer error (a transfer failure, a digest mismatch) is
// RootfsUnavailable so the scheduler tries another node.
func TestEnsurePmemRootfsErofsOtherErrorIsRootfsUnavailable(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	prep := &fakePreparer{err: errors.New("download rootfs object x: status 500")}
	withEROFSPreparer(t, prep)

	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: "http://master.example/cube/template/artifact/manifest"})
	ctx := constants.WithImageSpec(context.Background(), spec)
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-1")
	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err))
}

// An ENOSPC-flavored preparer error keeps "no space left" in the message, so
// callers that grep for it (noSpaceLeft in services/cubebox) still see it.
func TestEnsurePmemRootfsErofsDiskFullKeepsTheMessage(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	prep := &fakePreparer{err: fmt.Errorf("EROFS blobs need 100 bytes, 10 are free: %w", syscall.ENOSPC)}
	withEROFSPreparer(t, prep)

	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: "http://master.example/cube/template/artifact/manifest"})
	ctx := constants.WithImageSpec(context.Background(), spec)
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-1")
	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "no space left on device")
}

// A canceled caller context during the prepare says nothing about this
// node, so the failure must stay a plain error.
func TestEnsurePmemRootfsErofsCanceledContextIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prep := &fakePreparer{err: errors.New("boom")}
	withEROFSPreparer(t, prep)

	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: "http://master.example/cube/template/artifact/manifest"})
	err := EnsurePmemRootfs(constants.WithImageSpec(ctx, spec), "cubebox", "rfs-1")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
}

// A spec without the erofs format annotation and an existing image never
// reaches any preparer: EnsurePmemRootfs stays on the plain ext4
// already-in-place path.
func TestEnsurePmemRootfsNonErofsExistingImageSkipsThePreparer(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	writeRawImageFile(t, "cubebox", "rfs-ext4", make([]byte, 4096))
	prep := &fakePreparer{err: errors.New("must not be called")}
	withEROFSPreparer(t, prep)

	spec := &cubeimages.ImageSpec{Image: "rfs-ext4"}
	err := EnsurePmemRootfs(constants.WithImageSpec(context.Background(), spec), "cubebox", "rfs-ext4")
	require.NoError(t, err)
}

// InUse is wired from the node's image-in-use checker when one is set.
func TestEnsurePmemRootfsErofsWiresInUseFromTheChecker(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	prep := &fakePreparer{}
	withEROFSPreparer(t, prep)

	var checkedID string
	SetImageInUseChecker(func(artifactID string) (bool, error) { checkedID = artifactID; return true, nil })
	t.Cleanup(func() { SetImageInUseChecker(nil) })

	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: "http://master.example/cube/template/artifact/manifest"})
	require.NoError(t, EnsurePmemRootfs(constants.WithImageSpec(context.Background(), spec), "cubebox", "rfs-1"))

	require.NotNil(t, prep.req.InUse)
	inUse, err := prep.req.InUse()
	require.NoError(t, err)
	require.True(t, inUse)
	require.Equal(t, "rfs-1", checkedID)
}

// ScheduleEROFSBlobReclaim coalesces requests that arrive while a reclaim is
// already running into exactly one more pass, instead of one pass per call.
func TestScheduleEROFSBlobReclaimCoalesces(t *testing.T) {
	origFn := reclaimEROFSBlobsFn
	t.Cleanup(func() { reclaimEROFSBlobsFn = origFn })

	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	var mu sync.Mutex
	reclaimEROFSBlobsFn = func(ctx context.Context, instanceType string) ([]string, error) {
		n := calls.Add(1)
		started <- struct{}{}
		if n == 1 {
			<-release // hold the first pass open so later calls coalesce.
		}
		mu.Lock()
		defer mu.Unlock()
		return nil, nil
	}

	ScheduleEROFSBlobReclaim("cubebox")
	<-started // first pass is running.
	ScheduleEROFSBlobReclaim("cubebox")
	ScheduleEROFSBlobReclaim("cubebox")
	ScheduleEROFSBlobReclaim("cubebox")
	close(release)
	<-started // the coalesced second pass.

	// Wait for the background goroutine to actually finish (reclaimRunning
	// cleared), not just for calls to reach 2: polling calls alone could
	// observe it mid-pass, before a (wrongly) scheduled third pass has had
	// a chance to start.
	require.Eventually(t, func() bool {
		reclaimMu.Lock()
		defer reclaimMu.Unlock()
		return !reclaimRunning["cubebox"]
	}, 2*time.Second, 10*time.Millisecond, "the reclaim goroutine never finished")

	require.Equal(t, int32(2), calls.Load(),
		"a burst of reclaim requests must cost exactly one more pass, not one per request")
}

// EROFSBlobDir sits next to the artifact directories of an instance type.
func TestEROFSBlobDir(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	got := EROFSBlobDir("cubebox")
	want := pmem.GetPmemBasePath("cubebox") + "/" + erofsimage.BlobDirName
	require.Equal(t, want, got)
}
