// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// withExt4Image attaches an ext4-backed image to req's first container, so
// ensureRootfsBeforeVolumeAttach treats it as a rootfs that must be prepared.
func withExt4Image(req *cubeboxpb.RunCubeSandboxRequest, imageRef string) *cubeboxpb.RunCubeSandboxRequest {
	req.Containers[0].Image = &cubeimages.ImageSpec{Image: imageRef, StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}
	return req
}

// TestCreateMarksRootfsUnavailable models TestCreateMarksResumeCapacityRejection:
// a resume whose rootfs this node cannot prepare must fail before the create
// flow runs, report RootfsUnavailable, and mark both ExtResumeRootfsUnavailable
// and ExtVolumeAttachNotStarted so Master releases its plugin-volume
// reservation and tries another node.
func TestCreateMarksRootfsUnavailable(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	paused := resumableForCreateTest("sb-rootfs", "1000m", "2Gi")
	rows := []*cubeboxstore.CubeBox{
		runningForCreateTest("run-1"), runningForCreateTest("run-2"), paused,
	}
	flow := &fakeCreateFlow{}
	s, _ := resumeCreateService(t, paused, rows, flow, 1.0, 16000, "8Gi")

	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	wantErr := ret.Errorf(errorcode.ErrorCode_RootfsUnavailable, "pmem file %s not exist and download failed: boom", "rootfs-1")
	ensurePmemRootfsFn = func(context.Context, string, string) error { return wantErr }

	req := withExt4Image(resumeCreateRequest(paused.ID), "rootfs-1")
	rsp, err := s.Create(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_RootfsUnavailable, rsp.Ret.RetCode)
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtResumeRootfsUnavailable]))
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtVolumeAttachNotStarted]))
	require.Zero(t, flow.createCalls, "a rootfs failure must be caught before the create flow runs")
	require.Empty(t, s.cubeboxMgr.reserved, "the admission reservation must be released")
}

// TestCreateRewritesNoSpaceRootfsFailureForOldMasterCompat covers the
// disk-full case: the create flow's own image step surfaces a wrapped
// RootfsUnavailable error whose message contains "no space left". Unlike a
// plain rootfs failure, this one's ret code is rewritten back to
// NoSpaceLeftOnDevice (a code every Master, old or new, already reschedules
// on), while ExtResumeRootfsUnavailable still marks it for the new resume
// loop. This replaces the old "RootfsUnavailable wins over no-space-left"
// behavior per the mixed-version-rollout fixup.
func TestCreateRewritesNoSpaceRootfsFailureForOldMasterCompat(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	paused := resumableForCreateTest("sb-rootfs-nospace", "1000m", "2Gi")
	rows := []*cubeboxstore.CubeBox{
		runningForCreateTest("run-1"), runningForCreateTest("run-2"), paused,
	}
	innerErr := ret.Errorf(errorcode.ErrorCode_RootfsUnavailable, "pmem file %s not exist and download failed: no space left on device", "rootfs-2")
	flow := &fakeCreateFlow{createErr: fmt.Errorf("ensure image: %w", innerErr)}
	s, _ := resumeCreateService(t, paused, rows, flow, 1.0, 16000, "8Gi")

	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	ensurePmemRootfsFn = func(context.Context, string, string) error { return nil }

	req := withExt4Image(resumeCreateRequest(paused.ID), "rootfs-2")
	rsp, err := s.Create(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_NoSpaceLeftOnDevice, rsp.Ret.RetCode,
		"a disk-full rootfs failure must rewrite to NoSpaceLeftOnDevice so an old Master still reschedules")
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtResumeRootfsUnavailable]),
		"the new resume loop must still see this as a rootfs failure despite the rewritten code")
	require.Equal(t, 1, flow.createCalls)
	require.Empty(t, s.cubeboxMgr.reserved)
}

// TestCreateMarksRootfsUnavailableAsNoSpaceAtPreCheck covers the same
// disk-full rewrite, but for the pre-check path (ensureRootfsBeforeVolumeAttach
// failing before the create flow ever runs).
func TestCreateMarksRootfsUnavailableAsNoSpaceAtPreCheck(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	paused := resumableForCreateTest("sb-rootfs-nospace-precheck", "1000m", "2Gi")
	rows := []*cubeboxstore.CubeBox{
		runningForCreateTest("run-1"), runningForCreateTest("run-2"), paused,
	}
	flow := &fakeCreateFlow{}
	s, _ := resumeCreateService(t, paused, rows, flow, 1.0, 16000, "8Gi")

	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	wantErr := ret.Errorf(errorcode.ErrorCode_RootfsUnavailable, "pmem file %s not exist and download failed: no space left on device", "rootfs-precheck")
	ensurePmemRootfsFn = func(context.Context, string, string) error { return wantErr }

	req := withExt4Image(resumeCreateRequest(paused.ID), "rootfs-precheck")
	rsp, err := s.Create(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_NoSpaceLeftOnDevice, rsp.Ret.RetCode)
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtResumeRootfsUnavailable]))
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtVolumeAttachNotStarted]))
	require.Zero(t, flow.createCalls)
	require.Empty(t, s.cubeboxMgr.reserved)
}

// TestCreateMarksPluginVolumeRootfsUnavailableWithoutResume covers an
// ordinary (non-resume) create that merely carries a plugin-volume
// reservation via AnnotationPluginVolumeSources: reportsPluginVolumeAttach
// does not require a resume annotation, so the same pre-check and ExtInfo
// marking must apply.
func TestCreateMarksPluginVolumeRootfsUnavailableWithoutResume(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	flow := &fakeCreateFlow{}
	s, _ := resumeCreateService(t, nil, nil, flow, 1.0, 16000, "8Gi")

	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	wantErr := ret.Errorf(errorcode.ErrorCode_RootfsUnavailable, "pmem file %s not exist and download failed: boom", "rootfs-plain")
	ensurePmemRootfsFn = func(context.Context, string, string) error { return wantErr }

	req := withExt4Image(&cubeboxpb.RunCubeSandboxRequest{
		RequestID: "req-new-plugin",
		Containers: []*cubeboxpb.ContainerConfig{{
			Name:      "main",
			Resources: &cubeboxpb.Resource{Cpu: "1", Mem: "512Mi"},
		}},
		Annotations: map[string]string{cubeboxpb.AnnotationPluginVolumeSources: `[{"name":"shared","driver":"s3"}]`},
	}, "rootfs-plain")
	require.Empty(t, resumeFromPauseSandboxID(req), "this request must not be a resume")

	rsp, err := s.Create(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_RootfsUnavailable, rsp.Ret.RetCode)
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtResumeRootfsUnavailable]))
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtVolumeAttachNotStarted]))
	require.Zero(t, flow.createCalls)
	require.Empty(t, s.cubeboxMgr.reserved)
}

// TestCreatePreCheckPlainErrorDoesNotMarkRootfsUnavailable covers a pre-check
// failure that is NOT a rootfs problem (e.g. a plain validation error):
// ExtResumeRootfsUnavailable must not be set, even though
// ExtVolumeAttachNotStarted still is (the volume reservation genuinely was
// never attached).
func TestCreatePreCheckPlainErrorDoesNotMarkRootfsUnavailable(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	paused := resumableForCreateTest("sb-plain-precheck-fail", "1000m", "2Gi")
	rows := []*cubeboxstore.CubeBox{
		runningForCreateTest("run-1"), runningForCreateTest("run-2"), paused,
	}
	flow := &fakeCreateFlow{}
	s, _ := resumeCreateService(t, paused, rows, flow, 1.0, 16000, "8Gi")

	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	ensurePmemRootfsFn = func(context.Context, string, string) error { return fmt.Errorf("instanceType or imageRef is empty") }

	req := withExt4Image(resumeCreateRequest(paused.ID), "rootfs-plain-fail")
	rsp, err := s.Create(context.Background(), req)

	require.NoError(t, err)
	require.NotEqual(t, errorcode.ErrorCode_RootfsUnavailable, rsp.Ret.RetCode)
	require.NotContains(t, rsp.ExtInfo, cubeboxpb.ExtResumeRootfsUnavailable)
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtVolumeAttachNotStarted]))
	require.Zero(t, flow.createCalls)
	require.Empty(t, s.cubeboxMgr.reserved)
}
