// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ext4image

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// TestEnsurePmemRootfsNoSpecIsPlainError: a missing artifact with no image
// spec at all is a condition every node hits the same way (nothing names a
// source), so it is a plain error, not RootfsUnavailable -- excluding this
// node from scheduling would not help.
func TestEnsurePmemRootfsNoSpecIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	err := EnsurePmemRootfs(context.Background(), "cubebox", "rfs-no-spec")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "not exist")
}

// TestEnsurePmemRootfsNoDownloadURLIsPlainError: a spec with annotations but
// no artifact URL is, like the no-spec case, a condition every node would
// hit identically.
func TestEnsurePmemRootfsNoDownloadURLIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		"some.other.annotation": "value",
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-no-url")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "not exist and download failed")
}

// TestEnsurePmemRootfsNotFoundIsPlainError: the source answering 404 means
// the object does not exist there, period -- another node asking the same
// source gets the same 404, so this is not node-local.
func TestEnsurePmemRootfsNotFoundIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: server.URL,
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-404")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "not exist and download failed")
}

// TestEnsurePmemRootfsGoneIsPlainError: 410 Gone is the same "does not exist
// anywhere" signal as 404.
func TestEnsurePmemRootfsGoneIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	}))
	defer server.Close()

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: server.URL,
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-410")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "not exist and download failed")
}

// TestEnsurePmemRootfsServerErrorIsRootfsUnavailable: a 5xx is the source's
// own trouble right now -- another node (or a retry) may still succeed, so
// this stays RootfsUnavailable.
func TestEnsurePmemRootfsServerErrorIsRootfsUnavailable(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: server.URL,
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-503")
	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "not exist and download failed")
}

// TestEnsurePmemRootfsTransferErrorIsRootfsUnavailable: the connection drops
// mid-response -- a transport-level failure specific to this attempt/node,
// not a statement that the object is missing.
func TestEnsurePmemRootfsTransferErrorIsRootfsUnavailable(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 100))
		hj, ok := w.(http.Hijacker)
		require.True(t, ok)
		conn, _, err := hj.Hijack()
		require.NoError(t, err)
		_ = conn.Close()
	}))
	defer server.Close()

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: server.URL,
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-transfer-error")
	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "not exist and download failed")
}

// TestEnsurePmemRootfsDialErrorIsRootfsUnavailable: the source is simply
// unreachable from this node right now (connection refused) -- a transport
// failure, not an "object does not exist" answer.
func TestEnsurePmemRootfsDialErrorIsRootfsUnavailable(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	deadURL := "http://" + ln.Addr().String()
	require.NoError(t, ln.Close())

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: deadURL,
	}})
	gotErr := EnsurePmemRootfs(ctx, "cubebox", "rfs-dial-error")
	require.Error(t, gotErr)
	require.True(t, IsRootfsUnavailable(gotErr))
	require.Contains(t, gotErr.Error(), "not exist and download failed")
}

// TestEnsurePmemRootfsDigestMismatchIsRootfsUnavailable: the artifact
// downloads but fails the digest check during the download itself --
// possibly a corrupt resume on this node, so another node may still succeed.
func TestEnsurePmemRootfsDigestMismatchIsRootfsUnavailable(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	rootfs := bytes.Repeat([]byte("r"), 2048)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(rootfs) }))
	defer server.Close()

	// A wrong sha256 makes downloadArtifact fail the digest check and remove
	// the partial, which is still classified as "download failed" by
	// EnsurePmemRootfs (not a separate validation branch) -- cover that case
	// with a mismatched checksum.
	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL:    server.URL,
		constants.MasterAnnotationRootfsArtifactSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-bad-sha")
	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err))
}

// TestEnsurePmemRootfsPostDownloadValidationFailureIsRootfsUnavailable
// reaches the post-download branch (utils.go ~89/92): the download succeeds
// (and, with no expected sha, the digest check is skipped) but the
// downloaded file is too small for utils.FileExistAndValid, so the
// "downloaded pmem file ... validation failed" branch fires. Reaching the
// sibling "downloaded pmem file ... not exist" branch (exist==false,
// err==nil right after a successful download) needs os.Stat to fail on a
// file downloadArtifact just renamed into place; Cubelet has no gomonkey
// dependency to fault os.Stat for only that one call, and this package does
// not use gomonkey elsewhere, so that branch is left uncovered here.
func TestEnsurePmemRootfsPostDownloadValidationFailureIsRootfsUnavailable(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	tooSmall := bytes.Repeat([]byte("s"), 512)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(tooSmall) }))
	defer server.Close()

	ctx := constants.WithImageSpec(context.Background(), &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: server.URL,
	}})
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-too-small")
	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err))
	require.Contains(t, err.Error(), "validation failed")
}

// TestEnsurePmemRootfsCanceledContextDuringDownloadIsPlainError: when the
// caller already gave up (ctx canceled) by the time the download fails, that
// says nothing about this node's ability to serve the rootfs, so the error
// must not carry RootfsUnavailable -- the scheduler should not blame (and
// exclude) a node for the caller's own timeout.
func TestEnsurePmemRootfsCanceledContextDuringDownloadIsPlainError(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	block := make(chan struct{})
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-block
	}))
	defer server.Close()
	defer close(block)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = constants.WithImageSpec(ctx, &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL: server.URL,
	}})
	// Cancel only once the request is in flight, so the lock is already held
	// and the failure comes from the download itself.
	go func() {
		<-started
		cancel()
	}()

	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-canceled")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not exist and download failed")
	require.False(t, IsRootfsUnavailable(err))
}

// TestEnsurePmemRootfsEmptyParamsIsPlainError: input validation failures stay
// plain errors -- they are a caller bug, not a node-local rootfs problem.
func TestEnsurePmemRootfsEmptyParamsIsPlainError(t *testing.T) {
	for _, tc := range []struct{ instanceType, imageRef string }{
		{"", "artifact"},
		{"cubebox", ""},
		{"", ""},
	} {
		err := EnsurePmemRootfs(context.Background(), tc.instanceType, tc.imageRef)
		require.Error(t, err)
		require.False(t, IsRootfsUnavailable(err))
	}
}

// TestIsRootfsUnavailableWrapping: IsRootfsUnavailable must see through
// fmt.Errorf("%w", ...) wrapping (as EnsureImage/PullImage now do) but not
// through "%v", which discards the coded error entirely.
func TestIsRootfsUnavailableWrapping(t *testing.T) {
	base := rootfsUnavailable("pmem file %s not exist", "/tmp/x")
	require.True(t, IsRootfsUnavailable(base))

	wrapped := fmt.Errorf("ensure pmem file failed: %w", base)
	require.True(t, IsRootfsUnavailable(wrapped))

	flattened := fmt.Errorf("ensure pmem file failed: %v", base)
	require.False(t, IsRootfsUnavailable(flattened))
}

// TestIsRootfsUnavailableOtherCodesAreFalse: a *ret.Error with a different
// code must not be misclassified.
func TestIsRootfsUnavailableOtherCodesAreFalse(t *testing.T) {
	require.False(t, IsRootfsUnavailable(nil))
	require.False(t, IsRootfsUnavailable(fmt.Errorf("plain error")))
	other := ret.Errorf(errorcode.ErrorCode_CreateImageFailed, "pull failed")
	require.False(t, IsRootfsUnavailable(other))
	require.False(t, IsRootfsUnavailable(fmt.Errorf("wrapped: %w", other)))
}
