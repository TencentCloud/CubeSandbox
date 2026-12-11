// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore/configenv"
)

func stubStatRootfsObject(t *testing.T, fn func(ctx context.Context, objectKey string) (bool, error)) {
	t.Helper()
	old := statRootfsObject
	statRootfsObject = fn
	t.Cleanup(func() { statRootfsObject = old })
}

// forceFSArtifactStore points the shared artifact store seam at a real
// fs-backed store rooted at a temp dir, by resetting the sync.Once that
// otherwise caches whatever the first caller in this test binary saw. This
// lets tests exercise verifyEROFSArtifactServability's "store configured"
// branch deterministically instead of depending on process-wide call order.
func forceFSArtifactStore(t *testing.T) {
	t.Helper()
	t.Setenv(configenv.EnvArtifactStoreBackend, "fs")
	t.Setenv(configenv.EnvArtifactStoreFSRoot, t.TempDir())
	origInst := artifactStoreInst
	artifactStoreOnce = sync.Once{}
	t.Cleanup(func() {
		artifactStoreOnce = sync.Once{}
		artifactStoreInst = origInst
	})
	require.NotNil(t, sharedArtifactStore(), "fs-backed artifact store must be constructible from a temp dir")
}

func TestProbeEROFSServabilityServable(t *testing.T) {
	a := erofsReadyArtifact(t, "rfs-erofs-probe-ok")
	stubStatRootfsObject(t, func(context.Context, string) (bool, error) { return true, nil })
	verdict, reason := probeEROFSServability(context.Background(), a)
	require.Equal(t, artifactServabilityServable, verdict)
	require.Empty(t, reason)
}

func TestProbeEROFSServabilityMissingObject(t *testing.T) {
	a := erofsReadyArtifact(t, "rfs-erofs-probe-missing")
	calls := 0
	stubStatRootfsObject(t, func(_ context.Context, key string) (bool, error) {
		calls++
		return false, nil // neither meta nor layer exists
	})
	verdict, reason := probeEROFSServability(context.Background(), a)
	require.Equal(t, artifactServabilityMissing, verdict)
	require.NotEmpty(t, reason)
	require.Equal(t, 1, calls, "must stop at the first missing object rather than checking the rest")
}

func TestProbeEROFSServabilityStatErrorReturnsUnknown(t *testing.T) {
	a := erofsReadyArtifact(t, "rfs-erofs-probe-err")
	stubStatRootfsObject(t, func(context.Context, string) (bool, error) { return false, errors.New("network blip") })
	verdict, reason := probeEROFSServability(context.Background(), a)
	require.Equal(t, artifactServabilityUnknown, verdict)
	require.NotEmpty(t, reason)
}

func TestProbeEROFSServabilityInvalidManifest(t *testing.T) {
	a := erofsReadyArtifact(t, "rfs-erofs-probe-badmanifest")
	a.RootfsManifest = "{not-json"
	verdict, reason := probeEROFSServability(context.Background(), a)
	require.Equal(t, artifactServabilityMissing, verdict)
	require.NotEmpty(t, reason)
}

// forceNoArtifactStore makes sharedArtifactStore report no store, whatever
// the environment of this test binary configures.
func forceNoArtifactStore(t *testing.T) {
	t.Helper()
	origInst := artifactStoreInst
	artifactStoreOnce = sync.Once{}
	artifactStoreOnce.Do(func() { artifactStoreInst = nil })
	t.Cleanup(func() {
		artifactStoreOnce = sync.Once{}
		artifactStoreInst = origInst
	})
	require.Nil(t, sharedArtifactStore())
}

// Without an artifact store configured, the probe is skipped entirely:
// the node fetches through CubeTemplateCenter, and a failed fetch
// reschedules there rather than demoting the row here.
func TestVerifyEROFSArtifactServabilitySkipsWithoutStore(t *testing.T) {
	forceNoArtifactStore(t)
	stubStatRootfsObject(t, func(context.Context, string) (bool, error) {
		t.Fatal("statRootfsObject must not be called when no artifact store is configured")
		return false, nil
	})
	a := erofsReadyArtifact(t, "rfs-erofs-verify-noconfig")
	require.NoError(t, verifyEROFSArtifactServability(context.Background(), a))
}

func TestVerifyEROFSArtifactServabilityDemotesOnMissingObject(t *testing.T) {
	forceFSArtifactStore(t)
	origDemote := demoteUnservableRootfsArtifact
	var demotedID string
	demoteUnservableRootfsArtifact = func(_ context.Context, artifactID, reason string) { demotedID = artifactID }
	t.Cleanup(func() { demoteUnservableRootfsArtifact = origDemote })
	stubStatRootfsObject(t, func(context.Context, string) (bool, error) { return false, nil })

	a := erofsReadyArtifact(t, "rfs-erofs-verify-demote")
	err := verifyEROFSArtifactServability(context.Background(), a)
	require.Error(t, err)
	require.Equal(t, a.ArtifactID, demotedID, "a missing object must demote the row so the next create rebuilds it")
}

func TestVerifyEROFSArtifactServabilityStatErrorLeavesRowAlone(t *testing.T) {
	forceFSArtifactStore(t)
	origDemote := demoteUnservableRootfsArtifact
	demoted := false
	demoteUnservableRootfsArtifact = func(context.Context, string, string) { demoted = true }
	t.Cleanup(func() { demoteUnservableRootfsArtifact = origDemote })
	stubStatRootfsObject(t, func(context.Context, string) (bool, error) { return false, errors.New("network blip") })

	a := erofsReadyArtifact(t, "rfs-erofs-verify-staterr")
	require.Error(t, verifyEROFSArtifactServability(context.Background(), a))
	require.False(t, demoted, "an unanswered Stat must leave the row alone, not demote it")
}

func TestVerifyEROFSArtifactServabilityServable(t *testing.T) {
	forceFSArtifactStore(t)
	stubStatRootfsObject(t, func(context.Context, string) (bool, error) { return true, nil })
	a := erofsReadyArtifact(t, "rfs-erofs-verify-ok")
	require.NoError(t, verifyEROFSArtifactServability(context.Background(), a))
}
