// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package workflow

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestRestartDestroyKeepsResources(t *testing.T) {
	t.Parallel()
	require.False(t, restartDestroyKeepsResources(nil))
	require.False(t, restartDestroyKeepsResources(&DestroyContext{}))
	require.False(t, restartDestroyKeepsResources(&CreateContext{IsRestart: true}))
	require.True(t, restartDestroyKeepsResources(&DestroyContext{IsRestartDestroy: true}))
}

func TestReuseForMirrorsRestart(t *testing.T) {
	t.Parallel()
	require.False(t, ReuseFor(nil).Storage)
	require.False(t, ReuseFor(&CreateContext{}).Network)
	got := ReuseFor(&CreateContext{IsRestart: true})
	require.True(t, got.Storage && got.Network && got.Volume && got.CubeboxMeta)
}

func TestCreateContextIsPauseResume(t *testing.T) {
	t.Parallel()

	require.False(t, (*CreateContext)(nil).IsPauseResume())
	require.False(t, (&CreateContext{}).IsPauseResume())
	require.False(t, (&CreateContext{ReqInfo: &cubebox.RunCubeSandboxRequest{}}).IsPauseResume())

	fromTpl := &CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-abc",
			},
		},
	}
	require.False(t, fromTpl.IsPauseResume())

	pauseResume := &CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: map[string]string{
				constants.MasterAnnotationPauseSnapshotID:   "snap-pause1",
				constants.MasterAnnotationRuntimeSnapshotID: "snap-pause1",
			},
		},
	}
	require.True(t, pauseResume.IsPauseResume())
	require.True(t, pauseResume.IsGuestMountRestore())
	require.False(t, fromTpl.IsGuestMountRestore())

	fromSnap := &CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			Annotations: map[string]string{
				constants.MasterAnnotationRuntimeSnapshotID: "snap-runtime1",
			},
		},
	}
	require.False(t, fromSnap.IsPauseResume())
	require.True(t, fromSnap.IsGuestMountRestore())
	require.False(t, (*CreateContext)(nil).IsGuestMountRestore())
	require.False(t, (&CreateContext{}).IsGuestMountRestore())
}

func TestSnapshotTemplateIDUsesJFSVariant(t *testing.T) {
	t.Parallel()

	ctx := &CreateContext{ReqInfo: &cubebox.RunCubeSandboxRequest{
		InstanceType: cubebox.InstanceType_cubebox.String(),
		Annotations: map[string]string{
			constants.MasterAnnotationAppSnapshotTemplateID:    "tpl-a",
			constants.MasterAnnotationJFSTemplateVariantID:     "tpl-a-hf1-deadbeef",
			constants.MasterAnnotationJFSTemplateVariantPolicy: constants.MasterJFSTemplateVariantPolicyV1,
		},
	}}
	templateID, ok := ctx.GetSnapshotTemplateID()
	require.True(t, ok)
	require.Equal(t, "tpl-a-hf1-deadbeef", templateID)

	ctx.ReqInfo.Annotations = map[string]string{
		constants.MasterAnnotationAppSnapshotTemplateID:    "tpl-a",
		constants.MasterAnnotationJFSTemplateVariantID:     "tpl-a-hf1-deadbeef",
		constants.MasterAnnotationJFSTemplateVariantPolicy: constants.MasterJFSTemplateVariantPolicyV1,
		constants.MasterAnnotationRuntimeSnapshotID:        "snap-a",
	}
	templateID, ok = ctx.GetSnapshotTemplateID()
	require.True(t, ok)
	require.Equal(t, "snap-a", templateID)
}

// IsColdBoot is the first predicate every restore decision consults, so the
// matrix has to keep "starts a fresh VM" and "restores guest memory" disjoint.
func TestCreateContextIsColdBoot(t *testing.T) {
	t.Parallel()

	artifact := func(mode string, ann map[string]string) *CreateContext {
		if ann == nil {
			ann = map[string]string{}
		}
		ann[constants.MasterAnnotationRuntimeSnapshotID] = "snap-1"
		return &CreateContext{
			// Production parses the wire field into this typed field; both are
			// set here so the test exercises the same predicate.
			SnapshotMode: snapshotmode.Normalize(mode),
			ReqInfo: &cubebox.RunCubeSandboxRequest{
				InstanceType: cubebox.InstanceType_cubebox.String(),
				SnapshotMode: mode,
				Annotations:  ann,
			},
		}
	}

	require.False(t, (*CreateContext)(nil).IsColdBoot())
	require.False(t, (&CreateContext{}).IsColdBoot())
	// A restart keeps its disk and boots fresh, with no artifact at all.
	require.True(t, (&CreateContext{IsRestart: true}).IsColdBoot())
	// A plain create has no artifact snapshot.
	require.False(t, (&CreateContext{ReqInfo: &cubebox.RunCubeSandboxRequest{
		InstanceType: cubebox.InstanceType_cubebox.String(),
	}}).IsColdBoot())
	// fs-only always cold boots.
	require.True(t, artifact("fs-only", nil).IsColdBoot())
	// A full snapshot normally restores memory...
	require.False(t, artifact("full", nil).IsColdBoot())
	// ...unless Master asked for its rootfs alone.
	require.True(t, artifact("full", map[string]string{
		constants.MasterAnnotationRestoreRootfsOnly: "true",
	}).IsColdBoot())
	// A rootfs-only request without an artifact is not a restore at all.
	require.False(t, (&CreateContext{ReqInfo: &cubebox.RunCubeSandboxRequest{
		InstanceType: cubebox.InstanceType_cubebox.String(),
		Annotations:  map[string]string{constants.MasterAnnotationRestoreRootfsOnly: "true"},
	}}).IsColdBoot())

	coldBoot := artifact("full", map[string]string{
		constants.MasterAnnotationRestoreRootfsOnly: "true",
	})
	require.True(t, coldBoot.IsRootfsOnlyRestore())
	require.True(t, coldBoot.IsColdBootFromSnapshot())
	// A restart is never a cold boot *from a snapshot*: it reuses its disk.
	restart := artifact("full", map[string]string{
		constants.MasterAnnotationRestoreRootfsOnly: "true",
	})
	restart.IsRestart = true
	require.False(t, restart.IsColdBootFromSnapshot())
	// A capture in progress is never a restore.
	creating := artifact("fs-only", nil)
	creating.ReqInfo.Annotations[constants.MasterAnnotationsAppSnapshotCreate] = "true"
	require.False(t, creating.IsColdBoot())
}
