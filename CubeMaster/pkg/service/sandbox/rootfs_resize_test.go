// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func sampleRootfsReq(sizeLimit string) *types.CreateCubeSandboxReq {
	return &types.CreateCubeSandboxReq{
		Volumes: []*types.Volume{
			{
				Name: "rootfs",
				VolumeSource: &types.VolumeSource{
					EmptyDir: &types.EmptyDirVolumeSource{
						Medium:    0,
						SizeLimit: sizeLimit,
					},
				},
			},
		},
		Annotations: map[string]string{
			constants.CubeAnnotationWritableLayerSize: sizeLimit,
			constants.CubeAnnotationsSystemDiskSize:   "2",
		},
	}
}

func TestParseRootfsSizeValidation(t *testing.T) {
	q, err := ParseRootfsSize("4Gi")
	require.NoError(t, err)
	require.Equal(t, int64(4<<30), q.Value())

	q, err = ParseRootfsSize("2560Mi")
	require.NoError(t, err)
	require.Equal(t, int64(2560<<20), q.Value())

	// 1Pi is the maximum accepted size.
	q, err = ParseRootfsSize("1Pi")
	require.NoError(t, err)
	require.Equal(t, int64(maxRootfsSizeBytes), q.Value())

	for _, bad := range []string{"", "   ", "0", "-1Gi", "100m", "not-a-size", "2Pi", "10Pi", "1025Ti"} {
		_, err := ParseRootfsSize(bad)
		require.Error(t, err, "expected error for %q", bad)
	}
	_, err = ParseRootfsSize("2Pi")
	require.ErrorContains(t, err, "exceeds maximum supported size (1Pi)")
}

func TestApplyRootfsResizeScaleUpIdempotentAndRejectsShrinkOrS3(t *testing.T) {
	base := sampleRootfsReq("2Gi")
	req := sampleRootfsReq("2Gi")
	req.RootfsSize = "4Gi"

	err := ApplyRootfsResize(base, req, req.RootfsSize, 2<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.Empty(t, req.RootfsSize)
	require.Equal(t, "4Gi", req.Volumes[0].VolumeSource.EmptyDir.SizeLimit)
	require.Equal(t, "4Gi", req.Annotations[constants.CubeAnnotationWritableLayerSize])
	require.Equal(t, "4", req.Annotations[constants.CubeAnnotationsSystemDiskSize])
	// Base template spec must remain untouched.
	require.Equal(t, "2Gi", base.Volumes[0].VolumeSource.EmptyDir.SizeLimit)

	// 512Mi-aligned non-GiB target (e.g. 2560Mi) is accepted.
	mibStepReq := sampleRootfsReq("2Gi")
	err = ApplyRootfsResize(base, mibStepReq, "2560Mi", 2<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.Equal(t, "2560Mi", mibStepReq.Volumes[0].VolumeSource.EmptyDir.SizeLimit)
	require.Equal(t, "3", mibStepReq.Annotations[constants.CubeAnnotationsSystemDiskSize])

	// Unaligned targets (not a multiple of 512Mi, e.g. 2049Mi, 2100Mi, 2097664Ki, decimal 4G) are rejected.
	for _, unaligned := range []string{"2049Mi", "2100Mi", "2097664Ki", "4G", "2147484160"} {
		badReq := sampleRootfsReq("2Gi")
		err = ApplyRootfsResize(base, badReq, unaligned, 2<<30, constants.SnapshotBackendXFS)
		require.ErrorContains(t, err, "multiple of 512Mi", "expected step error for %q", unaligned)
	}

	// Equal size is an idempotent no-op (even if baseline itself is not 512Mi-aligned).
	sameReq := sampleRootfsReq("2Gi")
	sameReq.RootfsSize = "2Gi"
	err = ApplyRootfsResize(base, sameReq, sameReq.RootfsSize, 2<<30, constants.SnapshotBackendS3)
	require.NoError(t, err)
	require.Empty(t, sameReq.RootfsSize)

	decimalBase := sampleRootfsReq("2G")
	decimalSameReq := sampleRootfsReq("2G")
	err = ApplyRootfsResize(decimalBase, decimalSameReq, "2G", 0, constants.SnapshotBackendXFS)
	require.NoError(t, err)

	// Shrink is rejected.
	shrinkReq := sampleRootfsReq("2Gi")
	err = ApplyRootfsResize(base, shrinkReq, "1Gi", 2<<30, constants.SnapshotBackendXFS)
	require.ErrorContains(t, err, "must be >= baseline")

	// Cubestor backend is supported on growth.
	cubeReq := sampleRootfsReq("2Gi")
	err = ApplyRootfsResize(base, cubeReq, "4Gi", 2<<30, constants.SnapshotBackendCubestor)
	require.NoError(t, err)
	require.Equal(t, "4Gi", cubeReq.Volumes[0].VolumeSource.EmptyDir.SizeLimit)

	// S3 backend is rejected on growth.
	s3Req := sampleRootfsReq("2Gi")
	err = ApplyRootfsResize(base, s3Req, "4Gi", 2<<30, constants.SnapshotBackendS3)
	require.ErrorContains(t, err, "s3")

	// Missing baseline metadata is rejected instead of defaulting to 0.
	err = ApplyRootfsResize(&types.CreateCubeSandboxReq{}, &types.CreateCubeSandboxReq{}, "4Gi", 0, constants.SnapshotBackendXFS)
	require.ErrorContains(t, err, "baseline rootfs size metadata is missing")
}

func TestRootfsDiskSizeMB(t *testing.T) {
	req := sampleRootfsReq("4Gi")
	require.Equal(t, int32(4096), RootfsDiskSizeMB(req))
	req2 := sampleRootfsReq("2100Mi")
	require.Equal(t, int32(2100), RootfsDiskSizeMB(req2))
	require.Equal(t, int32(2048), RootfsDiskSizeMBFromAnnotations(map[string]string{
		constants.CubeAnnotationsSystemDiskSize: "2",
	}))
}

func TestResolveRootfsResizePlanWithoutBaselineRejectsSubGiBShrink(t *testing.T) {
	// Without baseline metadata, a 1Gi snapshot must reject requests < 1Gi
	// rather than clamping them to the 1Gi backend minimum as a no-op.
	for _, smaller := range []string{"1Mi", "512Mi", "100"} {
		_, err := ResolveRootfsResizePlan(&types.CreateCubeSandboxReq{}, smaller, 1<<30, constants.SnapshotBackendXFS)
		require.ErrorContains(t, err, "must be >= snapshot rootfs size", "expected shrink error for %q", smaller)
	}

	// Exact match against 1Gi snapshot without baseline remains an idempotent no-op.
	plan, err := ResolveRootfsResizePlan(&types.CreateCubeSandboxReq{}, "1Gi", 1<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.False(t, plan.NeedsResize())

	// Scale-up above 1Gi snapshot without baseline succeeds.
	plan, err = ResolveRootfsResizePlan(&types.CreateCubeSandboxReq{}, "2Gi", 1<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.True(t, plan.NeedsResize())
}

func TestRootfsResizePrefersRootfsVolumeAndSkipsPluginAndExtraEmptyDirs(t *testing.T) {
	base := &types.CreateCubeSandboxReq{
		Volumes: []*types.Volume{
			{
				Name: "plugin-data",
				VolumeSource: &types.VolumeSource{
					EmptyDir: &types.EmptyDirVolumeSource{Medium: 0, SizeLimit: "10Gi"},
				},
			},
			{
				Name: "scratch",
				VolumeSource: &types.VolumeSource{
					EmptyDir: &types.EmptyDirVolumeSource{Medium: 0, SizeLimit: "512Mi"},
				},
			},
			{
				Name: rootfsWritableVolumeName,
				VolumeSource: &types.VolumeSource{
					EmptyDir: &types.EmptyDirVolumeSource{Medium: 0, SizeLimit: "2Gi"},
				},
			},
		},
		Annotations: map[string]string{
			AnnotationPluginVolumeSources:             `[{"name":"plugin-data","driver":"s3"}]`,
			constants.CubeAnnotationWritableLayerSize: "2Gi",
			constants.CubeAnnotationsSystemDiskSize:   "2",
		},
	}

	q, ok, err := BaselineRootfsSize(base)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(2<<30), q.Value())

	req := &types.CreateCubeSandboxReq{
		Volumes:     append([]*types.Volume(nil), base.Volumes...),
		Annotations: map[string]string{AnnotationPluginVolumeSources: base.Annotations[AnnotationPluginVolumeSources]},
	}
	plan, err := ResolveRootfsResizePlan(base, "4Gi", 2<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.True(t, plan.NeedsResize())
	plan.ApplyTo(req)

	require.Equal(t, "10Gi", req.Volumes[0].VolumeSource.EmptyDir.SizeLimit)
	require.Equal(t, "512Mi", req.Volumes[1].VolumeSource.EmptyDir.SizeLimit)
	require.Equal(t, "4Gi", req.Volumes[2].VolumeSource.EmptyDir.SizeLimit)
	// Base template volume must remain untouched.
	require.Equal(t, "2Gi", base.Volumes[2].VolumeSource.EmptyDir.SizeLimit)
}

func TestResolveRootfsResizePlanNormalizesLegacyGiBRoundedSnapshotBaseline(t *testing.T) {
	// Legacy snapshots created before this change stored `system_disk_size << 30`,
	// rounding an unaligned 2560Mi baseline up to 3Gi (3072Mi).
	base := sampleRootfsReq("2560Mi")
	base.Annotations[constants.CubeAnnotationsSystemDiskSize] = "3"

	// Passing the documented equal baseline ("2560Mi") must be an idempotent no-op.
	plan, err := ResolveRootfsResizePlan(base, "2560Mi", 3<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.False(t, plan.NeedsResize())

	// Shrinking below the 2560Mi baseline is still rejected.
	_, err = ResolveRootfsResizePlan(base, "2Gi", 3<<30, constants.SnapshotBackendXFS)
	require.ErrorContains(t, err, "must be >=")

	// Scaling up above 2560Mi (to 3Gi or 4Gi) succeeds.
	plan, err = ResolveRootfsResizePlan(base, "3Gi", 3<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.True(t, plan.NeedsResize())

	plan, err = ResolveRootfsResizePlan(base, "4Gi", 3<<30, constants.SnapshotBackendXFS)
	require.NoError(t, err)
	require.True(t, plan.NeedsResize())

	// Genuine larger snapshot volume (e.g. stale 2Gi metadata with an actual 4Gi
	// snapshot volume) is NOT normalized away and still rejects shrinking.
	base2Gi := sampleRootfsReq("2Gi")
	_, err = ResolveRootfsResizePlan(base2Gi, "2Gi", 4<<30, constants.SnapshotBackendXFS)
	require.ErrorContains(t, err, "must be >= snapshot rootfs size")
	_, err = ResolveRootfsResizePlan(base2Gi, "3Gi", 4<<30, constants.SnapshotBackendXFS)
	require.ErrorContains(t, err, "must be >= snapshot rootfs size")
}
