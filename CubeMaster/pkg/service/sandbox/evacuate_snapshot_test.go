// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func candidate(mode snapshotmode.Mode, capture snapshotmode.Capture, backend string) snapshotsource.Snapshot {
	return snapshotsource.Snapshot{
		SnapshotID:     "snap-" + string(mode) + "-" + string(capture),
		Mode:           mode,
		Backend:        backend,
		RemoteStatus:   constants.RemoteStatusReady,
		RootfsCapture:  capture,
		ExportUUIDs:    `{"rootfs":"u1","metadata":"u2"}`,
		ContainerCount: 1,
		CreatedAt:      time.Now(),
	}
}

// The qualification rules are the snapshot's own properties: a rootfs copied
// while the guest kept writing may be torn on JFS, but S3 freezes the volume.
func TestSnapshotUnusableReason(t *testing.T) {
	cases := []struct {
		name    string
		snap    snapshotsource.Snapshot
		backend string
		want    string
	}{
		{"jfs vm_paused", candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "jfs"), "jfs", ""},
		{"jfs fs_frozen", candidate(snapshotmode.Full, snapshotmode.CaptureFsFrozen, "jfs"), "jfs", ""},
		{"jfs live", candidate(snapshotmode.Full, snapshotmode.CaptureLive, "jfs"), "jfs", "rootfs_capture_live"},
		{"jfs unknown", candidate(snapshotmode.Full, "", "jfs"), "jfs", "rootfs_capture_unknown"},
		{"cubestor vm_paused", candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "cubestor"), "cubestor", ""},
		{"cubestor fs_frozen", candidate(snapshotmode.Full, snapshotmode.CaptureFsFrozen, "cubestor"), "cubestor", ""},
		{"cubestor live", candidate(snapshotmode.Full, snapshotmode.CaptureLive, "cubestor"), "cubestor", "rootfs_capture_live"},
		{"cubestor unknown", candidate(snapshotmode.Full, "", "cubestor"), "cubestor", "rootfs_capture_unknown"},
		{"fs-only cubestor", candidate(snapshotmode.FsOnly, "", "cubestor"), "cubestor", ""},
		{"s3 live", candidate(snapshotmode.Full, snapshotmode.CaptureLive, "s3"), "s3", ""},
		{"s3 unknown", candidate(snapshotmode.Full, "", "s3"), "s3", ""},
		{"fs-only jfs", candidate(snapshotmode.FsOnly, "", "jfs"), "jfs", ""},
		{"not ready", func() snapshotsource.Snapshot {
			s := candidate(snapshotmode.FsOnly, "", "jfs")
			s.RemoteStatus = constants.RemoteStatusInProgress
			return s
		}(), "jfs", "remote_status_inprogress"},
		{"multi container", func() snapshotsource.Snapshot {
			s := candidate(snapshotmode.FsOnly, "", "jfs")
			s.ContainerCount = 2
			return s
		}(), "jfs", "container_count_2"},
		{"unreadable request", func() snapshotsource.Snapshot {
			s := candidate(snapshotmode.FsOnly, "", "jfs")
			s.ContainerCount = 0
			return s
		}(), "jfs", "container_count_0"},
		{"xfs", candidate(snapshotmode.FsOnly, "", "xfs"), "xfs", "backend_not_shared"},
		{"s3 without uuids", func() snapshotsource.Snapshot {
			s := candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "s3")
			s.ExportUUIDs = ""
			return s
		}(), "s3", "export_uuids_missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, snapshotUnusableReason(tc.snap, tc.backend))
		})
	}
}

func TestFilterSnapshotCandidatesKeepsUsable(t *testing.T) {
	usable := candidate(snapshotmode.FsOnly, "", "jfs")
	unusable := candidate(snapshotmode.Full, snapshotmode.CaptureLive, "jfs")

	snaps := filterSnapshotCandidates([]snapshotsource.Snapshot{unusable, usable}, "jfs")
	require.Len(t, snaps, 1)
	require.Equal(t, usable.SnapshotID, snaps[0].SnapshotID)
}

func TestApplyEvacuationSnapshot(t *testing.T) {
	t.Run("jfs full", func(t *testing.T) {
		req := &types.CreateCubeSandboxReq{Annotations: map[string]string{}}
		applyEvacuationSnapshot(req, candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "jfs"))
		require.Equal(t, "jfs", req.Backend)
		require.Equal(t, "full", req.SnapshotMode)
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal])
		require.NotContains(t, req.Annotations, constants.CubeAnnotationSnapshotCrossNode)
		require.NotContains(t, req.Annotations, constants.CubeAnnotationSnapshotRemoteUUIDs)
	})

	t.Run("s3 full", func(t *testing.T) {
		req := &types.CreateCubeSandboxReq{Annotations: map[string]string{}}
		snap := candidate(snapshotmode.Full, snapshotmode.CaptureLive, "s3")
		applyEvacuationSnapshot(req, snap)
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationSnapshotCrossNode])
		require.Equal(t, snap.ExportUUIDs, req.Annotations[constants.CubeAnnotationSnapshotRemoteUUIDs])
	})

	t.Run("fs-only", func(t *testing.T) {
		req := &types.CreateCubeSandboxReq{Annotations: map[string]string{
			constants.CubeAnnotationJFSTemplateVariantPolicy: "hf1",
			constants.CubeAnnotationJFSTemplateVariantID:     "tpl-x-hf1-y",
		}}
		applyEvacuationSnapshot(req, candidate(snapshotmode.FsOnly, "", "jfs"))
		require.Equal(t, "fs-only", req.SnapshotMode)
		require.NotContains(t, req.Annotations, constants.CubeAnnotationRestoreRootfsOnly)
		// The restored artifact is the snapshot, so the run template resolves
		// from the snapshot's package rather than the template it came from.
		require.Equal(t, "snap-fs-only-", req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		// A snapshot is one artifact for every node: no per-host variant.
		require.NotContains(t, req.Annotations, constants.CubeAnnotationJFSTemplateVariantPolicy)
		require.NotContains(t, req.Annotations, constants.CubeAnnotationJFSTemplateVariantID)
		require.Equal(t, "snap-fs-only-", req.Annotations[constants.CubeAnnotationRuntimeSnapshotID])
	})
}

// A snapshot source must not leak the previous attempt's bindings either.
func TestBuildEvacuationRequestWithSnapshot(t *testing.T) {
	original := &types.CreateCubeSandboxReq{
		Request:      &types.Request{RequestID: "orig"},
		InstanceType: "cubebox",
		Backend:      "jfs",
		Annotations: map[string]string{
			constants.CubeAnnotationAppSnapshotTemplateID:     "tpl-original",
			constants.CubeAnnotationRuntimeSnapshotID:         "stale",
			constants.CubeAnnotationSnapshotRemoteUUIDs:       "stale-uuids",
			constants.CubeAnnotationRestoreRootfsOnly:         "true",
			constants.CubeAnnotationSnapshotCrossNode:         "true",
			constants.CubeAnnotationRuntimeSnapshotAttachedAt: "2026-05-01T00:00:00Z",
		},
	}
	snap := candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "jfs")
	req, err := buildEvacuationRequest(original, "sb", 1, &snap)
	require.NoError(t, err)
	require.Equal(t, snap.SnapshotID, req.Annotations[constants.CubeAnnotationRuntimeSnapshotID])
	require.Equal(t, snap.SnapshotID, req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	require.Equal(t, "full", req.SnapshotMode)
	require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
	// JFS artifacts need no import, so the S3-only markers stay absent.
	require.NotContains(t, req.Annotations, constants.CubeAnnotationSnapshotCrossNode)
	require.NotContains(t, req.Annotations, constants.CubeAnnotationSnapshotRemoteUUIDs)
	require.NotContains(t, req.Annotations, constants.CubeAnnotationRuntimeSnapshotAttachedAt)
}

// TestUnifiedRootfsOnlyColdBootAcrossLaunchSources verifies all three launch
// sources (template, original full snapshot, original fs-only snapshot) cold
// boot rootfs-only when a sandbox has no newer snapshots of its own.
func TestUnifiedRootfsOnlyColdBootAcrossLaunchSources(t *testing.T) {
	spec := sandboxspec.SpecRow{SandboxID: "sb", Backend: "jfs"}

	t.Run("from template sets rootfs_only", func(t *testing.T) {
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-base",
				constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
				constants.CubeAnnotationJFSTemplateVariantID:     "tpl-base-hf1-src",
			},
		}
		item := evacuateOne(context.Background(), spec, "node-a", true, onePrefetch(orig, nil, nil, nil))
		require.Equal(t, EvacuatePlanned, item.State)
		require.Equal(t, restoreSourceTemplate, item.RestoreSource)

		req, err := buildEvacuationRequest(orig, "sb", 1, nil)
		require.NoError(t, err)
		require.Equal(t, "tpl-base", req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal])
		require.Equal(t, hostcompat.VariantPolicyV1, req.Annotations[constants.CubeAnnotationJFSTemplateVariantPolicy])
		require.NotContains(t, req.Annotations, constants.CubeAnnotationJFSTemplateVariantID)
	})

	t.Run("from original full snapshot falls back to rootfs_only", func(t *testing.T) {
		originFull := candidate(snapshotmode.Full, snapshotmode.CaptureVMPaused, "jfs")
		originFull.SnapshotID = "snap-origin-full"
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: originFull.SnapshotID,
			},
		}
		prefetch := onePrefetch(orig, nil, nil, nil)
		prefetch.originSnaps["sb"] = &originFull
		item := evacuateOne(context.Background(), spec, "node-a", true, prefetch)
		require.Equal(t, EvacuatePlanned, item.State)
		require.Equal(t, restoreSourceSnapshot, item.RestoreSource)
		require.Equal(t, "snap-origin-full", item.SnapshotID)

		req, err := buildEvacuationRequest(orig, "sb", 1, &originFull)
		require.NoError(t, err)
		require.Equal(t, "snap-origin-full", req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal])
	})

	t.Run("from original fs-only snapshot stays fs-only cold boot", func(t *testing.T) {
		originFsOnly := candidate(snapshotmode.FsOnly, "", "jfs")
		originFsOnly.SnapshotID = "snap-origin-fsonly"
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: originFsOnly.SnapshotID,
			},
		}
		prefetch := onePrefetch(orig, nil, nil, nil)
		prefetch.originSnaps["sb"] = &originFsOnly
		item := evacuateOne(context.Background(), spec, "node-a", true, prefetch)
		require.Equal(t, EvacuatePlanned, item.State)
		require.Equal(t, restoreSourceSnapshot, item.RestoreSource)
		require.Equal(t, "snap-origin-fsonly", item.SnapshotID)

		req, err := buildEvacuationRequest(orig, "sb", 1, &originFsOnly)
		require.NoError(t, err)
		require.Equal(t, "snap-origin-fsonly", req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		require.Equal(t, "fs-only", req.SnapshotMode)
		require.NotContains(t, req.Annotations, constants.CubeAnnotationRestoreRootfsOnly)
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal])
	})

	t.Run("s3 template keeps locality", func(t *testing.T) {
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "s3",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "tpl-s3",
			},
		}
		req, err := buildEvacuationRequest(orig, "sb", 1, nil)
		require.NoError(t, err)
		require.Equal(t, "true", req.Annotations[constants.CubeAnnotationRestoreRootfsOnly])
		require.NotContains(t, req.Annotations, constants.CubeAnnotationSnapshotAllowNonLocal)
	})

	t.Run("plain image sandbox does not set rootfs_only", func(t *testing.T) {
		orig := &types.CreateCubeSandboxReq{RestartPolicy: "OnFailure", Backend: "jfs"}
		req, err := buildEvacuationRequest(orig, "sb", 1, nil)
		require.NoError(t, err)
		require.NotContains(t, req.Annotations, constants.CubeAnnotationRestoreRootfsOnly)
	})
}

// A sandbox launched from a snapshot has no template to rebuild from. Its
// unusable or expired origin snapshot must skip the sandbox, not silently
// replace its disk with the template.
func TestEvacuateOneRefusesTemplateFallbackForSnapshotLaunch(t *testing.T) {
	spec := sandboxspec.SpecRow{SandboxID: "sb", Backend: "jfs"}

	t.Run("unusable origin snapshot", func(t *testing.T) {
		origin := candidate(snapshotmode.Full, snapshotmode.CaptureLive, "jfs")
		origin.SnapshotID = "snap-origin-live"
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: origin.SnapshotID,
			},
		}
		prefetch := onePrefetch(orig, nil, nil, nil)
		prefetch.originSnaps["sb"] = &origin

		item := evacuateOne(context.Background(), spec, "node-a", true, prefetch)
		require.Equal(t, EvacuateSkipped, item.State)
		require.Equal(t, "origin_snapshot_rootfs_capture_live", item.Reason)
		require.Empty(t, item.RestoreSource)
	})

	t.Run("missing origin snapshot", func(t *testing.T) {
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "snap-expired",
			},
		}
		item := evacuateOne(context.Background(), spec, "node-a", true, onePrefetch(orig, nil, nil, nil))
		require.Equal(t, EvacuateSkipped, item.State)
		require.Equal(t, "origin_snapshot_unavailable", item.Reason)
	})

	t.Run("own newer snapshot wins", func(t *testing.T) {
		own := candidate(snapshotmode.FsOnly, "", "jfs")
		own.SnapshotID = "snap-self-ok"
		orig := &types.CreateCubeSandboxReq{
			RestartPolicy: "OnFailure",
			Backend:       "jfs",
			Annotations: map[string]string{
				constants.CubeAnnotationAppSnapshotTemplateID: "snap-expired",
			},
		}
		item := evacuateOne(context.Background(), spec, "node-a", true,
			onePrefetch(orig, nil, nil, []snapshotsource.Snapshot{own}))
		require.Equal(t, EvacuatePlanned, item.State)
		require.Equal(t, restoreSourceSnapshot, item.RestoreSource)
		require.Equal(t, "snap-self-ok", item.SnapshotID)
	})
}

// TestBindJFSTemplateVariantFallsBackForRootfsOnly verifies that a
// heterogeneous target without a matching host-facts variant still resolves
// any READY variant when doing a rootfs-only cold boot, while memory restores
// keep the strict host-facts check.
func TestBindJFSTemplateVariantFallsBackForRootfsOnly(t *testing.T) {
	origResolver := jfsTemplateVariantResolver
	t.Cleanup(func() { jfsTemplateVariantResolver = origResolver })

	jfsTemplateVariantResolver = func(_ context.Context, templateID string, target *node.Node) (string, error) {
		if target == nil {
			return templateID + "-hf1-anyready", nil
		}
		return "", errors.New("no exact variant")
	}

	target := &node.Node{
		InsID:     "node-hetero",
		HostFacts: &node.HostFacts{CPUIDHash: "cpu-b", HostKernelRelease: "6.8.0"},
	}

	// Rootfs-only cold boot falls back to any READY variant.
	coldCtx := &createSandboxContext{
		ctx:        context.Background(),
		selectHost: target,
		cubeletReq: &cubebox.RunCubeSandboxRequest{
			Annotations: map[string]string{
				constants.CubeAnnotationStorageBackend:           "jfs",
				constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
				constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-1",
				constants.CubeAnnotationRestoreRootfsOnly:        "true",
			},
		},
	}
	require.NoError(t, coldCtx.bindJFSTemplateVariant())
	require.Equal(t, "tpl-1-hf1-anyready", coldCtx.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID])

	// Memory restore still refuses when exact variant is missing.
	warmCtx := &createSandboxContext{
		ctx:        context.Background(),
		selectHost: target,
		cubeletReq: &cubebox.RunCubeSandboxRequest{
			Annotations: map[string]string{
				constants.CubeAnnotationStorageBackend:           "jfs",
				constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
				constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-1",
			},
		},
	}
	require.Error(t, warmCtx.bindJFSTemplateVariant())
}
