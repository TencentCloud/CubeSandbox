// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// pauseEROFSSandbox builds a running sandbox, with the shim's preflight
// capability absent (same recipe as TestUpdateWithPauseCowSkipsPreflightTheShimDoesNotRoute),
// so updateWithPauseCow runs its real rootfs-digest read and then stops at
// the next step (getCubeboxSnapshotSpec, via fakeCubeboxAPI.getErr) before
// touching any CoW backend.
func pauseEROFSSandbox(t *testing.T, id, imageID string) *cubeboxstore.CubeBox {
	t.Helper()
	sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	root := installShimArtifactForTest(t, "v0.8.0",
		map[string]uint32{capability.CapUpdateSnapshotCapture: 1})
	pinShimArtifactForTest(sb, root, "v0.8.0")
	first := sb.FirstContainer()
	first.Config = &cubebox.ContainerConfig{
		Image:        &cubeimages.ImageSpec{Image: imageID, StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()},
		VolumeMounts: []*cubebox.VolumeMounts{{Name: "root", ContainerPath: "/"}},
	}
	return sb
}

func pauseWithFakeRuntime(t *testing.T, sb *cubeboxstore.CubeBox, snapshotID string) *cubebox.UpdateCubeSandboxResponse {
	t.Helper()
	preflightPauseNotBusyForTest = func(context.Context, *cubeboxstore.CubeBox) error { return nil }
	t.Cleanup(func() { preflightPauseNotBusyForTest = nil })

	s := &service{cubeboxMgr: &local{cubeboxManger: &fakeCubeboxAPI{
		cb:     sb,
		getErr: errors.New("runtime unavailable"),
	}}}
	rsp, err := s.updateWithPauseCow(context.Background(), &cubebox.UpdateCubeSandboxRequest{
		RequestID: "req-" + snapshotID,
		SandboxID: sb.ID,
		Annotations: map[string]string{
			constants.MasterAnnotationPauseSnapshotID: snapshotID,
			constants.MasterAnnotationStorageBackend:  "xfs",
		},
	}, sb)
	require.NoError(t, err)
	return rsp
}

// A sandbox mapping a layered EROFS image whose record carries a manifest
// digest reads it successfully and proceeds past the rootfs check to the
// next step, the same way TestUpdateWithPauseCowSkipsPreflightTheShimDoesNotRoute
// does without any EROFS image at all. This is as far as the current test
// harness can observe: the catalog write itself (buildPauseSnapshotCatalogEntry
// plus pauseCatalog.RootfsManifestDigests = rootfsDigests in updateWithPauseCow)
// happens much later, after a real CoW freeze and package, which has no
// lightweight fake in this package to drive end to end.
func TestUpdateWithPauseCowErofsWithDigestProceedsPastRootfsCheck(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-img", "sha256:"+repeatByte("a"))

	sb := pauseEROFSSandbox(t, "sb-pause-erofs-ok", "erofs-img")
	rsp := pauseWithFakeRuntime(t, sb, "snap-erofs-digest-ok-00000000001")

	require.Equal(t, errorcode.ErrorCode_Unknown, rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "failed to get cubebox",
		"pause must reach the step after the rootfs digest read, proving the EROFS record was read successfully")
}

// A sandbox mapping a layered EROFS image whose record has no manifest
// digest fails the pause with PreConditionFailed before anything is frozen
// or allocated: sandboxRootfsManifestDigests is read (and must fail) before
// restarts.Suspend and every later step in updateWithPauseCow.
func TestUpdateWithPauseCowErofsWithoutDigestFailsBeforeFreezing(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	withErofsRecord(t, "cubebox", "erofs-img-nodigest", "") // no ManifestDigest.

	sb := pauseEROFSSandbox(t, "sb-pause-erofs-nodigest", "erofs-img-nodigest")
	rsp := pauseWithFakeRuntime(t, sb, "snap-erofs-digest-no-00000000001")

	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "rootfs manifest digest")
}

// An EROFS superblock with no format record must fail the pause too: the
// "never silent" rule applies at this early check the same as it does to
// the catalog builders.
func TestUpdateWithPauseCowErofsMagicWithoutRecordFailsBeforeFreezing(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)
	path := pmem.GetRawImageFilePath("cubebox", "erofs-img-magiconly")
	writeImageAt(t, path, erofsMagicBytes()) // magic present, no record at all.

	sb := pauseEROFSSandbox(t, "sb-pause-erofs-magiconly", "erofs-img-magiconly")
	rsp := pauseWithFakeRuntime(t, sb, "snap-erofs-magiconly-00000001")

	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "without a recorded manifest digest")
}

// A sandbox CubeMaster marked as EROFS whose image cannot be found by any
// path also fails the pause, instead of silently pausing with no digests.
func TestUpdateWithPauseCowAnnotatedErofsNoImageFoundFailsBeforeFreezing(t *testing.T) {
	baseDir := t.TempDir()
	initTestPmemPathsForDigestTest(t, baseDir)

	sb := newCubeboxWithStatusForTest("sb-pause-erofs-noimage", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	root := installShimArtifactForTest(t, "v0.8.0", map[string]uint32{capability.CapUpdateSnapshotCapture: 1})
	pinShimArtifactForTest(sb, root, "v0.8.0")
	first := sb.FirstContainer()
	first.Config = &cubebox.ContainerConfig{
		VolumeMounts: []*cubebox.VolumeMounts{{Name: "root", ContainerPath: "/"}},
	}
	sb.Annotations = map[string]string{constants.MasterAnnotationRootfsFormat: "erofs"}

	rsp := pauseWithFakeRuntime(t, sb, "snap-erofs-noimage-000000001")

	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "sb-pause-erofs-noimage")
}
