// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ext4image

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images/erofsimage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

// A real Preparer whose manifest source never answers must still classify
// as RootfsUnavailable: it gives up within its own stall window, well short
// of the generous 30s deadline the caller (the CubeAPI create route) hands
// it, and the caller's own context -- not the internal stall watch -- must
// not be what ends it.
func TestEnsurePmemRootfsErofsStalledSourceIsRootfsUnavailableWithinTheStallWindow(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closed.Close() // every request to closed.URL now fails to connect.

	real := &erofsimage.Preparer{BlobDir: t.TempDir(), StallTimeout: 300 * time.Millisecond}
	withEROFSPreparer(t, real)

	manifestURL := closed.URL + "/cube/template/artifact/manifest?artifact_id=rfs-1"
	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: manifestURL})
	// A generous budget matching the CubeAPI create route's own deadline;
	// the test wants to show the stall watch ends this long before it does.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	err := EnsurePmemRootfs(constants.WithImageSpec(ctx, spec), "cubebox", "rfs-1")
	elapsed := time.Since(start)

	require.Error(t, err)
	require.True(t, IsRootfsUnavailable(err), "err = %v", err)
	require.Less(t, elapsed, 3*time.Second,
		"must give up within the stall window, not the ~90s full retries or the 30s caller deadline would take")
	require.NoError(t, ctx.Err(), "the caller's own context must still be alive: the internal stall watch, not the caller's deadline, ended this")
}

// A preparer error that wraps both ErrNoProgress (the window closed) and a
// 404 (no node could ever get this object) must still classify as a plain
// error, not RootfsUnavailable: the 404 means retrying on another node
// cannot help either, regardless of whether the window also fired.
func TestEnsurePmemRootfsErofsUnobtainableEvenIfTheWatchAlsoFired(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPaths(t, baseDir)
	notFound := fmt.Errorf("fetch manifest: %w", &erofsimage.StatusError{Code: http.StatusNotFound})
	prep := &fakePreparer{err: fmt.Errorf("%w; last error: %w", erofsimage.ErrNoProgress, notFound)}
	withEROFSPreparer(t, prep)

	spec := erofsSpec(map[string]string{constants.MasterAnnotationRootfsManifestURL: "http://master.example/cube/template/artifact/manifest"})
	ctx := constants.WithImageSpec(context.Background(), spec)
	err := EnsurePmemRootfs(ctx, "cubebox", "rfs-1")
	require.Error(t, err)
	require.False(t, IsRootfsUnavailable(err), "a 404 means no node could get it, even if the stall watch also fired")
}
