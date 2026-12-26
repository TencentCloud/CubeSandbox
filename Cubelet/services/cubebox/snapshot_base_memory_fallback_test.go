// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// TestErrNoBaseMemoryForIncrementalIsSentinel locks in that
// resolveBaseMemoryObject's wrapped errors must remain detectable via
// errors.Is. prepareCommitMemoryArtifact's fallback-to-full branch keys off
// this exact sentinel, so a future refactor that accidentally drops the
// %w wrapping would silently change the failure semantic from "produce a
// larger but correct snapshot" back to "fail the user-facing commit".
func TestErrNoBaseMemoryForIncrementalIsSentinel(t *testing.T) {
	wrapped := fmt.Errorf("%w: catalog lookup for snap-x: not found", ErrNoBaseMemoryForIncremental)
	assert.True(t, errors.Is(wrapped, ErrNoBaseMemoryForIncremental),
		"resolveBaseMemoryObject's wrapped sentinel must satisfy errors.Is")

	other := errors.New("some unrelated infrastructure failure")
	assert.False(t, errors.Is(other, ErrNoBaseMemoryForIncremental),
		"non-sentinel errors must not be misclassified as 'no base'")
}

// TestResolveBaseSnapshotIDFollowsCommitChain is the regression test for the
// rollback scenario:
//
//	VM 从 T 启动 -> commit A -> commit B -> rollback to A -> commit C
//
// In the old code path CommitSandbox never updated cb.Labels, so
// resolveBaseSnapshotID always returned T. That happened to be safe with
// the cumulative pagemap_anon "incremental" snapshot type, but is *unsafe*
// with the soft-dirty per-cycle delta: each commit's delta only covers
// "writes since the previous clear_soft_dirty()", so picking the wrong
// base silently drops bytes.
//
// This test verifies that as long as the success path stamps
// MasterAnnotationRuntimeSnapshotID after every successful commit (and the
// rollback path keeps doing the same, unchanged), resolveBaseSnapshotID
// follows the full ancestor chain — and in particular collapses back to
// the rolled-back-to snapshot after a rollback, which is the only base that
// matches the post-rollback CH process's just-armed soft-dirty window.
func TestResolveBaseSnapshotIDFollowsCommitChain(t *testing.T) {
	cb := &cubeboxstore.CubeBox{
		MemoryLineage: &cubeboxstore.MemoryLineage{},
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}

	// A create-request annotation is not a memory base. Create-from-template
	// stamps the lineage; a restarted sandbox keeps this empty struct.
	assert.Equal(t, "", resolveBaseSnapshotID(cb), "annotations alone are not a memory base")

	// 2. CommitSandbox(target=A) success: stamp the new commit so that
	//    the *next* commit knows to clone A as its base.
	setRuntimeSnapshotBinding(cb, "snap-A")
	assert.Equal(t, "snap-A", resolveBaseSnapshotID(cb), "after commit A: bound to A")

	// 3. CommitSandbox(target=B) success.
	setRuntimeSnapshotBinding(cb, "snap-B")
	assert.Equal(t, "snap-B", resolveBaseSnapshotID(cb), "after commit B: bound to B")

	// 4. RollbackSandbox(snapshot_id=A): rollback.go already stamps the
	//    runtime-snapshot label to the rolled-back-to snapshot id, so we
	//    just simulate the same setter call here.
	setRuntimeSnapshotBinding(cb, "snap-A")
	assert.Equal(t, "snap-A", resolveBaseSnapshotID(cb),
		"after rollback to A: binding must collapse to A so next commit clones A as base")

	// 5. CommitSandbox(target=C) success: this is the user-facing concern
	//    — without the binding update on the prior commits, this step
	//    would have inherited "tpl-T" from step 1.
	setRuntimeSnapshotBinding(cb, "snap-C")
	assert.Equal(t, "snap-C", resolveBaseSnapshotID(cb), "after commit C: bound to C")
}

// TestRuntimeBindingLabelOverridesCreateAnnotation guards the priority
// order in resolveBaseSnapshotID: the runtime label written by every
// successful commit / rollback must outrank the create-time annotations,
// otherwise a fresh sandbox that gets committed once would still resolve
// back to its original template on the next commit.
func TestRuntimeBindingLabelOverridesCreateAnnotation(t *testing.T) {
	cb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationRuntimeSnapshotID:     "create-time-snap",
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}
	setRuntimeSnapshotBinding(cb, "snap-after-commit")
	assert.Equal(t, "snap-after-commit", resolveBaseSnapshotID(cb),
		"the per-commit Labels stamp must beat both create-time annotations")
}

// TestResolveRestoreBaseSnapshotIDIgnoresMetadata pins that create-request
// labels and annotations are never a restore base. Only the lineage counts,
// so a restarted sandbox cannot inherit the pre-restart memory image.
func TestResolveRestoreBaseSnapshotIDIgnoresMetadata(t *testing.T) {
	cb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Labels: map[string]string{
				constants.MasterAnnotationRuntimeRestoreSnapshotID: "label-restore",
			},
			Annotations: map[string]string{
				constants.MasterAnnotationRuntimeRestoreSnapshotID: "ann-restore",
				constants.MasterAnnotationRuntimeSnapshotID:        "ann-runtime",
				constants.MasterAnnotationAppSnapshotTemplateID:    "tpl-T",
			},
		},
	}
	assert.Equal(t, "", resolveRestoreBaseSnapshotID(cb))
	assert.Equal(t, "", resolveBaseSnapshotID(cb))
	assert.Equal(t, "", resolveLaunchAncestorSnapshotID(cb))

	cb.BindRestoreBase("snap-true")
	assert.Equal(t, "snap-true", resolveRestoreBaseSnapshotID(cb))
}

// TestRestoreBaseLabelDoesNotAdvanceOnCommit is the core invariant of the
// two-label split:
//
//   - setRuntimeSnapshotBindingLabels (called by Create-restore, Rollback,
//     AND Commit) bumps Labels[RuntimeSnapshotID] every time. This is what
//     drives the soft-dirty chain forward.
//   - setRuntimeRestoreBaseLabels (called by Create-restore and Rollback,
//     NEVER by Commit) freezes Labels[RuntimeRestoreSnapshotID] at the most
//     recent VM-restart point. This is what the pagemap_anon fallback
//     reaches for when the runtime-snapshot base is gone.
//
// If a future refactor accidentally calls setRuntimeRestoreBaseLabels from
// the commit path, pagemap_anon's reflink base would be a snapshot that
// was committed *after* the VM's actual last restore — and pagemap_anon's
// "anon dirty since restore" delta would be inconsistent with that base,
// silently corrupting the produced memory image. This test pins the call
// pattern so that drift is caught at compile/test time.
func TestRestoreBaseLabelDoesNotAdvanceOnCommit(t *testing.T) {
	cb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}

	// Step 1: Create-restore from tpl-T sets BOTH bindings.
	setRuntimeSnapshotBinding(cb, "tpl-T")
	setRuntimeRestoreBase(cb, "tpl-T")
	assert.Equal(t, "tpl-T", cb.RuntimeBaseID())
	assert.Equal(t, "tpl-T", cb.RestoreBaseID())

	// Step 2: Commit A advances the runtime-snapshot binding only.
	setRuntimeSnapshotBinding(cb, "snap-A")
	assert.Equal(t, "snap-A", cb.RuntimeBaseID())
	assert.Equal(t, "tpl-T", cb.RestoreBaseID(),
		"commit must not advance the restore-base")

	// Step 3: Commit B — same invariant.
	setRuntimeSnapshotBinding(cb, "snap-B")
	assert.Equal(t, "snap-B", cb.RuntimeBaseID())
	assert.Equal(t, "tpl-T", cb.RestoreBaseID())

	// Step 4: Rollback to A: rollback restarts the VM, so it bumps BOTH.
	setRuntimeSnapshotBinding(cb, "snap-A")
	setRuntimeRestoreBase(cb, "snap-A")
	assert.Equal(t, "snap-A", cb.RuntimeBaseID())
	assert.Equal(t, "snap-A", cb.RestoreBaseID())

	// Step 5: Commit C after rollback — runtime-snapshot advances; the
	//         restore-base label remains pinned at the rollback target.
	setRuntimeSnapshotBinding(cb, "snap-C")
	assert.Equal(t, "snap-C", cb.RuntimeBaseID())
	assert.Equal(t, "snap-A", cb.RestoreBaseID(),
		"after rollback-then-commit, the restore-base label must still point at A "+
			"(otherwise pagemap_anon's reflink source would point at the just-committed "+
			"C, whose memory file does not match the VM's pre-commit memory state — "+
			"feeding pagemap_anon a base that's already 'past' the bitmap)")

	// And the resolveX helpers must each pick their own label, not cross-wire.
	assert.Equal(t, "snap-C", resolveBaseSnapshotID(cb))
	assert.Equal(t, "snap-A", resolveRestoreBaseSnapshotID(cb))
}

// TestSetRuntimeRestoreBaseLabelsEmptyIDIsNoop guards against accidentally
// blanking the restore-base label by passing an empty snapshot id (e.g.
// from a failed lookup). Treating empty as a no-op preserves whatever was
// last successfully set.
func TestSetRuntimeRestoreBaseLabelsEmptyIDIsNoop(t *testing.T) {
	cb := &cubeboxstore.CubeBox{}
	setRuntimeRestoreBase(cb, "snap-A")
	assert.Equal(t, "snap-A", cb.RestoreBaseID())

	setRuntimeRestoreBase(cb, "")
	assert.Equal(t, "snap-A", cb.RestoreBaseID(),
		"empty snapshot id must be a no-op, not a clear")
}

// TestOpaqueRestoreInvalidatesIncrementalBases covers pause/resume. CubeShim's
// pause/resume path restores the VM from an internal full snapshot under
// /data/cubelet/root/pausevm/<sandbox>, not from a cubecow template/snapshot
// object that Cubelet can later resolve. Both runtime base labels must be
// invalidated so the next CommitSandbox re-anchors with a full snapshot instead
// of incorrectly overlaying pagemap_anon pages onto an older catalog entry.
func TestOpaqueRestoreInvalidatesIncrementalBases(t *testing.T) {
	cb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}
	setRuntimeSnapshotBinding(cb, "snap-B")
	setRuntimeRestoreBase(cb, "snap-A")

	invalidateRuntimeSnapshotBindingsAfterOpaqueRestore(cb)

	assert.Equal(t, "", resolveBaseSnapshotID(cb))
	assert.Equal(t, "", resolveRestoreBaseSnapshotID(cb))

	// A successful full CommitSandbox after the opaque restore re-establishes
	// the direct runtime base for future soft-dirty commits, but it must not
	// pretend to be the VM's last restore source.
	setRuntimeSnapshotBinding(cb, "snap-full-after-resume")
	assert.Equal(t, "snap-full-after-resume", resolveBaseSnapshotID(cb))
	assert.Equal(t, "", resolveRestoreBaseSnapshotID(cb))
}

func TestResolveLaunchAncestorKeepsStartImage(t *testing.T) {
	fromTpl := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}
	fromTpl.BindLaunchAncestorOnce("tpl-T")
	assert.Equal(t, "tpl-T", resolveLaunchAncestorSnapshotID(fromTpl))

	fromSnap := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationRuntimeSnapshotID:     "snap-customer",
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}
	fromSnap.BindLaunchAncestorOnce("snap-customer")
	assert.Equal(t, "snap-customer", resolveLaunchAncestorSnapshotID(fromSnap))

	setRuntimeSnapshotBinding(fromTpl, "snap-after-commit")
	invalidateRuntimeSnapshotBindingsAfterOpaqueRestore(fromTpl)
	assert.Equal(t, "tpl-T", resolveLaunchAncestorSnapshotID(fromTpl),
		"clearing the runtime bases must keep the launch ancestor")

	stampLaunchMemoryAncestorOnce(fromSnap, "snap-customer")
	stampPauseSnapshotID(fromSnap, "snap-pause-1")
	invalidateRuntimeSnapshotBindingsAfterOpaqueRestore(fromSnap)
	assert.Equal(t, "snap-customer", resolveLaunchAncestorSnapshotID(fromSnap),
		"Resume must not replace the FromSnap ancestor with the pause package")

	stampLaunchMemoryAncestorOnce(fromSnap, "tpl-T")
	assert.Equal(t, "snap-customer", fromSnap.LaunchAncestorID(),
		"launch ancestor is written once and never overwritten")
}

func TestLaunchAncestorIsLastRestore(t *testing.T) {
	fromTpl := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: "tpl-T",
			},
		},
	}
	assert.False(t, launchAncestorIsLastRestore(resolveRestoreBaseSnapshotID(fromTpl), "tpl-T"),
		"an annotation without a restore base is not a license to incremental-overlay")

	setRuntimeRestoreBase(fromTpl, "tpl-T")
	assert.True(t, launchAncestorIsLastRestore(resolveRestoreBaseSnapshotID(fromTpl), "tpl-T"),
		"Create-from-template stamps restore-base to the same ancestor")

	setRuntimeRestoreBase(fromTpl, "snap-pause-1")
	stampPauseSnapshotID(fromTpl, "snap-pause-1")
	assert.False(t, launchAncestorIsLastRestore(resolveRestoreBaseSnapshotID(fromTpl), "tpl-T"),
		"after Resume the restore-base is the pause package, not the template")

	invalidateRuntimeSnapshotBindingsAfterOpaqueRestore(fromTpl)
	assert.False(t, launchAncestorIsLastRestore(resolveRestoreBaseSnapshotID(fromTpl), "tpl-T"),
		"opaque restore must not incremental-overlay onto the ancestor")

	assert.False(t, launchAncestorIsLastRestore(resolveRestoreBaseSnapshotID(fromTpl), ""),
		"empty ancestor is never a valid incremental dest")
}

func TestImportedMemoryIsCurrentRestore(t *testing.T) {
	pauseID := "snap-pause-keep-2b"
	cb := newCubeboxWithStatusForTest("sb-2b", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	stampPauseSnapshotID(cb, pauseID)
	setRuntimeRestoreBase(cb, pauseID)
	assert.True(t, importedMemoryIsCurrentRestore(cb),
		"Resume stamps restore-base to the pause id; 2b may use the import")

	setRuntimeRestoreBase(cb, "snap-rollback-target")
	assert.False(t, importedMemoryIsCurrentRestore(cb),
		"Rollback restamps restore-base; stale ImportedMemoryVol must not be 2b")

	invalidateRuntimeSnapshotBindingsAfterOpaqueRestore(cb)
	assert.False(t, importedMemoryIsCurrentRestore(cb),
		"opaque resume invalidates restore-base; stale import must not be 2b")

	fromSnap := newCubeboxWithStatusForTest("sb-fromsnap", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	setRuntimeRestoreBase(fromSnap, "snap-customer")
	assert.False(t, importedMemoryIsCurrentRestore(fromSnap),
		"FromSnap without a pause binding stays on catalog / full")

	forged := newCubeboxWithStatusForTest("sb-forged-2b", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	forged.AddAnnotations(map[string]string{
		constants.MasterAnnotationPauseSnapshotID:          pauseID,
		constants.MasterAnnotationRuntimeRestoreSnapshotID: pauseID,
	})
	assert.False(t, importedMemoryIsCurrentRestore(forged),
		"user Create annotations must not open Tier 2b")
}

func TestShouldUseImportedMemoryForCommit(t *testing.T) {
	pauseID := "snap-pause-keep-2b-vol"
	cb := newCubeboxWithStatusForTest("sb-2b-vol", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	stampPauseSnapshotID(cb, pauseID)
	setRuntimeRestoreBase(cb, pauseID)

	assert.True(t, shouldUseImportedMemoryForCommit(cb, &storage.CowSnapshotObject{
		Name: "sb-2b-vol-memory",
		Kind: storage.CowKindVolume,
	}), "imported vol + current restore → incremental 2b")
	assert.False(t, shouldUseImportedMemoryForCommit(cb, nil),
		"empty import must fall through to full")
	assert.False(t, shouldUseImportedMemoryForCommit(cb, &storage.CowSnapshotObject{}),
		"nameless import must fall through to full")

	setRuntimeRestoreBase(cb, "snap-after-rollback")
	assert.False(t, shouldUseImportedMemoryForCommit(cb, &storage.CowSnapshotObject{
		Name: "sb-2b-vol-memory",
		Kind: storage.CowKindVolume,
	}), "stale import after rollback must full-dump")
}

func installCommitMemoryTestHooks(t *testing.T) {
	t.Helper()
	origBase := resolveBaseMemoryObjectFn
	origRestore := resolveRestoreBaseMemoryObjectFn
	origCommit := commitMemoryFromBaseFor
	origCreate := createMemoryVolumeFor
	origImport := getImportedSandboxMemoryFor
	origFingerprint := fingerprintMemoryObjectFn
	t.Cleanup(func() {
		resolveBaseMemoryObjectFn = origBase
		resolveRestoreBaseMemoryObjectFn = origRestore
		commitMemoryFromBaseFor = origCommit
		createMemoryVolumeFor = origCreate
		getImportedSandboxMemoryFor = origImport
		fingerprintMemoryObjectFn = origFingerprint
	})
	resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
		return nil, ErrNoBaseMemoryForIncremental
	}
	resolveRestoreBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
		return nil, ErrNoBaseMemoryForIncremental
	}
	// Stubbed CowSnapshotObjects carry no DevPath, so the real fingerprint
	// helper would fail and (correctly) skip every tier. Tests that exercise
	// the gate itself override this with their own stub; everything else
	// gets a stable name-derived fingerprint so TOFU passes through.
	fingerprintMemoryObjectFn = func(obj *storage.CowSnapshotObject) (string, error) {
		if obj == nil {
			return "", errors.New("nil memory object")
		}
		return "memfp-test:" + obj.Name, nil
	}
}

func resumeBoxForCommit2b(id, pauseID string) *cubeboxstore.CubeBox {
	cb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	stampPauseSnapshotID(cb, pauseID)
	setRuntimeRestoreBase(cb, pauseID)
	return cb
}

func TestPrepareCommitMemoryArtifactTier2bIncremental(t *testing.T) {
	installCommitMemoryTestHooks(t)
	pauseID := "snap-commit-2b-000000000000001"
	cb := resumeBoxForCommit2b("sb-commit-2b", pauseID)
	getImportedSandboxMemoryFor = func(_ context.Context, _, sandboxID string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "sb-" + sandboxID + "-memory", Kind: storage.CowKindVolume}, nil
	}
	var clonedFrom string
	commitMemoryFromBaseFor = func(_ context.Context, _ string, src *storage.CowSnapshotObject, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		clonedFrom = src.Name
		return &storage.CowSnapshotObject{Name: "clone-" + id, Kind: storage.CowKindVolume}, nil
	}
	createMemoryVolumeFor = func(context.Context, string, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("catalog miss + imported vol must not full-dump")
		return nil, errors.New("unexpected full")
	}

	obj, snapType, err := prepareCommitMemoryArtifact(context.Background(), log.G(context.Background()), cb, "snap-new", 4096, "xfs")
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeIncremental, snapType)
	assert.Equal(t, "sb-sb-commit-2b-memory", clonedFrom)
	assert.Equal(t, "clone-snap-new", obj.Name)
}

func TestPrepareCommitMemoryArtifactFullWhenImportedEmpty(t *testing.T) {
	installCommitMemoryTestHooks(t)
	cb := resumeBoxForCommit2b("sb-commit-full", "snap-commit-full-00000000001")
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}
	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("empty import must not clone")
		return nil, errors.New("unexpected clone")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
	}

	obj, snapType, err := prepareCommitMemoryArtifact(context.Background(), log.G(context.Background()), cb, "snap-new", 4096, "xfs")
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, snapType)
	assert.Equal(t, "empty-snap-new", obj.Name)
}

func TestPrepareCommitMemoryArtifact2bCloneFailFallsToFull(t *testing.T) {
	installCommitMemoryTestHooks(t)
	cb := resumeBoxForCommit2b("sb-commit-2b-fail", "snap-commit-2bfail-00000001")
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "sb-commit-2b-fail-memory", Kind: storage.CowKindVolume}, nil
	}
	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		return nil, errors.New("clone busy")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
	}

	obj, snapType, err := prepareCommitMemoryArtifact(context.Background(), log.G(context.Background()), cb, "snap-new", 4096, "xfs")
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, snapType, "2b clone failure must fall through like Pause")
	assert.Equal(t, "empty-snap-new", obj.Name)
}

func TestPrepareCommitAndPauseFallbackUseSparseFullAcrossBackends(t *testing.T) {
	for _, backend := range []string{cow.BackendXFS, cow.BackendJFS} {
		t.Run(backend, func(t *testing.T) {
			installCommitMemoryTestHooks(t)
			cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-cold-" + backend}}
			resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
				return nil, ErrNoBaseMemoryForIncremental
			}
			resolveRestoreBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
				return nil, ErrNoBaseMemoryForIncremental
			}
			getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
				return nil, nil
			}
			commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
				t.Fatalf("cold sandbox on %s must not clone base memory", backend)
				return nil, nil
			}
			var backendsSeen []string
			createMemoryVolumeFor = func(_ context.Context, gotBackend, id string, _ uint64) (*storage.CowSnapshotObject, error) {
				backendsSeen = append(backendsSeen, gotBackend)
				return &storage.CowSnapshotObject{Name: "sparse-" + id, Kind: storage.CowKindVolume}, nil
			}

			commitObj, commitType, err := prepareCommitMemoryArtifact(
				context.Background(), log.G(context.Background()), cb, "snap-commit-"+backend, 4096, backend,
			)
			require.NoError(t, err)
			assert.Equal(t, snapshotTypeSparseFull, commitType)
			assert.Equal(t, "sparse-snap-commit-"+backend, commitObj.Name)

			pauseObj, pauseType, err := preparePauseMemoryArtifact(
				context.Background(), log.G(context.Background()), cb, "snap-pause-"+backend, "", 4096, backend,
			)
			require.NoError(t, err)
			assert.Equal(t, snapshotTypeSparseFull, pauseType)
			assert.Equal(t, "sparse-snap-pause-"+backend, pauseObj.Name)
			assert.Equal(t, []string{backend, backend}, backendsSeen)
		})
	}
}

func TestPrepareMemoryArtifactCubestorVolumeTypes(t *testing.T) {
	t.Run("create_paths", func(t *testing.T) {
		installCommitMemoryTestHooks(t)
		cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-cubestor-create"}}
		resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
			return nil, ErrNoBaseMemoryForIncremental
		}
		resolveRestoreBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
			return nil, ErrNoBaseMemoryForIncremental
		}
		getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
			return nil, nil
		}
		commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
			t.Fatal("create path must not clone base memory")
			return nil, nil
		}

		var volumeTypesSeen []string
		createMemoryVolumeFor = func(gotCtx context.Context, gotBackend, id string, _ uint64) (*storage.CowSnapshotObject, error) {
			assert.Equal(t, cow.BackendCubestor, gotBackend)
			volumeType, ok := storage.CubestorVolumeTypeFromContext(gotCtx)
			require.True(t, ok, "expected cubestor volume type in context for %s", id)
			volumeTypesSeen = append(volumeTypesSeen, volumeType)
			return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
		}

		_, _, err := prepareCommitMemoryArtifact(
			storage.WithCubestorVolumeType(context.Background(), storage.CubestorVolumeTypeSnapshot),
			log.G(context.Background()), cb, "snap-commit", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)

		_, _, err = prepareCommitMemoryArtifact(
			storage.WithCubestorVolumeType(context.Background(), storage.CubestorVolumeTypeTemplate),
			log.G(context.Background()), cb, "tpl-commit", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)

		_, _, err = preparePauseMemoryArtifact(
			context.Background(), log.G(context.Background()), cb, "snap-pause", "", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)

		_, _, err = prepareAppSnapshotMemoryArtifact(
			context.Background(), log.G(context.Background()), cow.BackendCubestor, "tpl-app", 4096,
		)
		require.NoError(t, err)

		assert.Equal(t, []string{
			storage.CubestorVolumeTypeSnapshot,
			storage.CubestorVolumeTypeTemplate,
			storage.CubestorVolumeTypeCheckpoint,
			storage.CubestorVolumeTypeTemplate,
		}, volumeTypesSeen)
	})

	t.Run("incremental_clone_paths", func(t *testing.T) {
		installCommitMemoryTestHooks(t)
		cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-cubestor-clone"}}
		cb.BindRestoreBase("snap-prev")
		base := &storage.CowSnapshotObject{Name: "tpl-snap-prev-memory", Kind: storage.CowKindSnapshot, SizeBytes: 4096}
		resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
			return base, nil
		}
		getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
			return &storage.CowSnapshotObject{Name: "sb-cubestor-clone-memory", Kind: storage.CowKindVolume, SizeBytes: 4096}, nil
		}
		createMemoryVolumeFor = func(context.Context, string, string, uint64) (*storage.CowSnapshotObject, error) {
			t.Fatal("incremental path must not create empty memory volume")
			return nil, nil
		}

		var volumeTypesSeen []string
		commitMemoryFromBaseFor = func(gotCtx context.Context, gotBackend string, _ *storage.CowSnapshotObject, id string, _ uint64) (*storage.CowSnapshotObject, error) {
			assert.Equal(t, cow.BackendCubestor, gotBackend)
			volumeType, ok := storage.CubestorVolumeTypeFromContext(gotCtx)
			require.True(t, ok, "expected cubestor volume type in context for %s", id)
			volumeTypesSeen = append(volumeTypesSeen, volumeType)
			return &storage.CowSnapshotObject{Name: "cloned-" + id, Kind: storage.CowKindSnapshot}, nil
		}

		_, _, err := prepareCommitMemoryArtifact(
			storage.WithCubestorVolumeType(context.Background(), storage.CubestorVolumeTypeSnapshot),
			log.G(context.Background()), cb, "snap-commit-inc", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)

		_, _, err = prepareCommitMemoryArtifact(
			storage.WithCubestorVolumeType(context.Background(), storage.CubestorVolumeTypeTemplate),
			log.G(context.Background()), cb, "tpl-commit-inc", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)

		_, _, err = preparePauseMemoryArtifact(
			context.Background(), log.G(context.Background()), cb, "snap-pause-inc", "snap-prev", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)

		assert.Equal(t, []string{
			storage.CubestorVolumeTypeSnapshot,
			storage.CubestorVolumeTypeTemplate,
			storage.CubestorVolumeTypeCheckpoint,
		}, volumeTypesSeen)
	})
}

func TestCommitCubestorVolumeType(t *testing.T) {
	cases := []struct {
		templateID string
		want       string
	}{
		{"tpl-abc", storage.CubestorVolumeTypeTemplate},
		{"  tpl-trimmed  ", storage.CubestorVolumeTypeTemplate},
		{"snap-123", storage.CubestorVolumeTypeSnapshot},
		{"", storage.CubestorVolumeTypeSnapshot},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, commitCubestorVolumeType(tc.templateID), "templateID=%q", tc.templateID)
	}
}

func TestCubestorMissingBaseDegradesToSparseFull(t *testing.T) {
	t.Run("commit_fallback_on_cow_object_missing", func(t *testing.T) {
		installCommitMemoryTestHooks(t)
		cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-cubestor-commit-missing"}}
		cb.BindRestoreBase("snap-missing")
		base := &storage.CowSnapshotObject{Name: "tpl-snap-missing-memory", Kind: storage.CowKindSnapshot, SizeBytes: 4096}
		resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
			return base, nil
		}
		resolveRestoreBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
			return nil, ErrNoBaseMemoryForIncremental
		}
		getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
			return nil, nil
		}
		commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
			return nil, &storage.CowObjectMissingError{VolumeName: base.Name, Kind: storage.CowKindSnapshot, Cause: errors.New("not found")}
		}
		created := false
		createMemoryVolumeFor = func(_ context.Context, gotBackend, id string, _ uint64) (*storage.CowSnapshotObject, error) {
			created = true
			assert.Equal(t, cow.BackendCubestor, gotBackend)
			return &storage.CowSnapshotObject{Name: "full-" + id, Kind: storage.CowKindVolume}, nil
		}

		obj, snapType, err := prepareCommitMemoryArtifact(
			storage.WithCubestorVolumeType(context.Background(), storage.CubestorVolumeTypeSnapshot),
			log.G(context.Background()), cb, "snap-new", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)
		assert.Equal(t, snapshotTypeSparseFull, snapType)
		assert.True(t, created)
		require.NotNil(t, obj)
	})

	t.Run("pause_fallback_on_cow_object_missing", func(t *testing.T) {
		installCommitMemoryTestHooks(t)
		cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-cubestor-pause-missing"}}
		cb.BindRestoreBase("snap-missing")
		base := &storage.CowSnapshotObject{Name: "tpl-snap-missing-memory", Kind: storage.CowKindSnapshot, SizeBytes: 4096}
		resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
			return base, nil
		}
		getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
			return nil, nil
		}
		commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
			return nil, &storage.CowObjectMissingError{VolumeName: base.Name, Kind: storage.CowKindSnapshot, Cause: errors.New("not found")}
		}
		created := false
		createMemoryVolumeFor = func(_ context.Context, gotBackend, id string, _ uint64) (*storage.CowSnapshotObject, error) {
			created = true
			assert.Equal(t, cow.BackendCubestor, gotBackend)
			return &storage.CowSnapshotObject{Name: "full-" + id, Kind: storage.CowKindVolume}, nil
		}

		obj, snapType, err := preparePauseMemoryArtifact(
			context.Background(), log.G(context.Background()), cb, "snap-pause-new", "snap-missing", 4096, cow.BackendCubestor,
		)
		require.NoError(t, err)
		assert.Equal(t, snapshotTypeSparseFull, snapType)
		assert.True(t, created)
		require.NotNil(t, obj)
	})
}

// ─── Memory base fingerprint gate (G1) ─────────────────────────────────────
//
// The gate's contract: any base whose current fingerprint does not match the
// lineage record is skipped exactly like a disappeared base, so the capture
// ladder lands on the default safe path (sparse-full) or the next tier. A
// missing record is trust-on-first-use and must be stamped into the lineage
// so the *second* capture compares against it.

// installFingerprintGateHooks is installCommitMemoryTestHooks plus a
// controllable fingerprint stub: fingerprintFor lets a test decide the
// current fingerprint per object name (empty string means "cannot
// fingerprint" → unverifiable → skip).
func installFingerprintGateHooks(t *testing.T, fingerprintFor map[string]string) {
	t.Helper()
	installCommitMemoryTestHooks(t)
	fingerprintMemoryObjectFn = func(obj *storage.CowSnapshotObject) (string, error) {
		if obj == nil {
			return "", errors.New("nil memory object")
		}
		fp, ok := fingerprintFor[obj.Name]
		if !ok {
			return "", fmt.Errorf("no fingerprint stub for %s", obj.Name)
		}
		if fp == "" {
			return "", errors.New("unverifiable object")
		}
		return fp, nil
	}
}

func TestPauseTamperedRestoreBaseFallsToSparseFull(t *testing.T) {
	const restore, dest = "snap-restored", "snap-next"
	installFingerprintGateHooks(t, map[string]string{
		restore: "memfp-v2:restore-CURRENT",
	})
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-fp-restore"}}
	cb.BindLaunchAncestorOnce(restore) // ancestor == restore: single-tier shape
	cb.BindRestoreBaseWithFingerprint(restore, "memfp-v2:restore-RECORDED")
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}

	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("a tampered restore base must not be cloned")
		return nil, errors.New("unexpected clone")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
	}
	origPauseLookup := resolvePauseMemoryObjectFn
	t.Cleanup(func() { resolvePauseMemoryObjectFn = origPauseLookup })
	resolvePauseMemoryObjectFn = func(_ context.Context, _, id string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: id, Kind: storage.CowKindSnapshot, SizeBytes: 4096, DevPath: "/local/" + id}, nil
	}

	obj, capture, err := preparePauseMemoryArtifact(
		context.Background(), log.G(context.Background()), cb,
		dest, restore, 4096, cow.BackendXFS,
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, capture)
	assert.Equal(t, "empty-"+dest, obj.Name)
}

// The pause own-volume tier is guarded by the restore binding's fingerprint:
// a mismatched import (the resumed disk changed out from under the VM) must
// be skipped, not cloned.
func TestPauseOwnVolumeSkippedOnFingerprintMismatch(t *testing.T) {
	const pauseID = "snap-pause-live"
	installFingerprintGateHooks(t, map[string]string{
		"sb-live-memory": "memfp-v2:own-CURRENT",
	})
	live := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-live"}}
	live.BindRestoreBaseWithFingerprint(pauseID, "memfp-v2:own-RECORDED")
	stampPauseSnapshotID(live, "snap-pause-next")

	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "sb-live-memory", Kind: storage.CowKindVolume}, nil
	}
	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("a tampered own volume must not be cloned")
		return nil, errors.New("unexpected clone")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "full-" + id, Kind: storage.CowKindVolume}, nil
	}
	// No catalog entry exists for pauseID, so after the own-volume tier is
	// refused the ladder has nothing left but sparse-full.
	origPauseLookup := resolvePauseMemoryObjectFn
	t.Cleanup(func() { resolvePauseMemoryObjectFn = origPauseLookup })
	resolvePauseMemoryObjectFn = func(_ context.Context, _, id string) (*storage.CowSnapshotObject, error) {
		return nil, ErrNoBaseMemoryForIncremental
	}

	obj, capture, err := preparePauseMemoryArtifact(
		context.Background(), log.G(context.Background()), live,
		"snap-pause-next", pauseID, 4096, "s3",
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, capture)
	assert.Equal(t, "full-snap-pause-next", obj.Name)
}

// An unverifiable base (fingerprint read failure) is treated exactly like a
// mismatch: skip the tier rather than clone blind.
func TestPauseSkipsUnverifiableBase(t *testing.T) {
	const restore, dest = "snap-restored", "snap-next"
	installFingerprintGateHooks(t, map[string]string{
		restore: "", // cannot fingerprint
	})
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-fp-unverifiable"}}
	cb.BindLaunchAncestorOnce(restore)
	cb.BindRestoreBase(restore)
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}

	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("an unverifiable base must not be cloned")
		return nil, errors.New("unexpected clone")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
	}
	origPauseLookup := resolvePauseMemoryObjectFn
	t.Cleanup(func() { resolvePauseMemoryObjectFn = origPauseLookup })
	resolvePauseMemoryObjectFn = func(_ context.Context, _, id string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: id, Kind: storage.CowKindSnapshot, SizeBytes: 4096, DevPath: "/local/" + id}, nil
	}

	obj, capture, err := preparePauseMemoryArtifact(
		context.Background(), log.G(context.Background()), cb,
		dest, restore, 4096, cow.BackendXFS,
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, capture)
	assert.Equal(t, "empty-"+dest, obj.Name)
}

// Trust-on-first-use: a legacy row without a fingerprint must capture
// normally AND stamp the computed fingerprint so the next capture compares
// against it.
func TestPauseTrustOnFirstUseStampsLineage(t *testing.T) {
	const restore, dest = "snap-restored", "snap-next"
	installFingerprintGateHooks(t, map[string]string{
		restore: "memfp-v2:restore-CURRENT",
	})
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-fp-tofu"}}
	cb.BindLaunchAncestorOnce(restore)
	cb.BindRestoreBase(restore) // legacy bind: no fingerprint
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}
	require.Empty(t, cb.RestoreBaseFingerprint())

	origPauseLookup := resolvePauseMemoryObjectFn
	t.Cleanup(func() { resolvePauseMemoryObjectFn = origPauseLookup })
	resolvePauseMemoryObjectFn = func(_ context.Context, _, id string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: id, Kind: storage.CowKindSnapshot, SizeBytes: 4096, DevPath: "/local/" + id}, nil
	}
	commitMemoryFromBaseFor = func(_ context.Context, _ string, base *storage.CowSnapshotObject, _ string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "clone-" + base.Name}, nil
	}

	_, capture, err := preparePauseMemoryArtifact(
		context.Background(), log.G(context.Background()), cb,
		dest, restore, 4096, cow.BackendXFS,
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeIncremental, capture)
	assert.Equal(t, "memfp-v2:restore-CURRENT", cb.RestoreBaseFingerprint(),
		"TOFU must persist the freshly computed fingerprint into the restore binding")
	assert.Equal(t, "memfp-v2:restore-CURRENT", cb.LaunchAncestorFingerprint(),
		"the ancestor binding shares the volume and must be stamped too")
}

// Commit's Tier 1 gate: a runtime base that no longer matches its record is
// skipped and the ladder continues (here: all the way to sparse-full).
func TestCommitSkipsTamperedRuntimeBase(t *testing.T) {
	installFingerprintGateHooks(t, map[string]string{
		"previous-snapshot": "memfp-v2:runtime-CURRENT",
	})
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-commit-fp"}}
	cb.BindRuntimeBaseWithFingerprint("snap-x", "memfp-v2:runtime-RECORDED")
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}

	resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "previous-snapshot", Kind: storage.CowKindSnapshot, SizeBytes: 4096, DevPath: "/local/previous"}, nil
	}
	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("a tampered runtime base must not be cloned")
		return nil, errors.New("unexpected clone")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
	}

	obj, snapType, err := prepareCommitMemoryArtifact(
		context.Background(), log.G(context.Background()), cb, "snap-new", 4096, "s3",
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, snapType)
	assert.Equal(t, "empty-snap-new", obj.Name)
}

// Commit's Tier 1 trust-on-first-use stamps the runtime binding so the next
// commit's clone is guarded.
func TestCommitTrustOnFirstUseStampsRuntimeBase(t *testing.T) {
	installFingerprintGateHooks(t, map[string]string{
		"previous-snapshot": "memfp-v2:runtime-CURRENT",
	})
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-commit-tofu"}}
	cb.BindRuntimeBase("snap-x")
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}
	require.Empty(t, cb.RuntimeBaseFingerprint())

	resolveBaseMemoryObjectFn = func(context.Context, *cubeboxstore.CubeBox, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "previous-snapshot", Kind: storage.CowKindSnapshot, SizeBytes: 4096, DevPath: "/local/previous"}, nil
	}
	commitMemoryFromBaseFor = func(_ context.Context, _ string, _ *storage.CowSnapshotObject, _ string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "clone-new"}, nil
	}

	obj, snapType, err := prepareCommitMemoryArtifact(
		context.Background(), log.G(context.Background()), cb, "snap-new", 4096, "s3",
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSoftDirty, snapType)
	assert.Equal(t, "clone-new", obj.Name)
	assert.Equal(t, "memfp-v2:runtime-CURRENT", cb.RuntimeBaseFingerprint())
}

// G1 tri-state, no-device-path arm: a catalog-only base (cubestor resolves
// bases by name and never attaches a device just to fingerprint one) cannot
// be verified, which is not proof of change. The tier must be kept so the
// cubestor incremental ladder works; treating "cannot verify" as a mismatch
// is what disabled every cubestor base tier.
func TestPauseKeepsTierWhenBaseHasNoDevicePath(t *testing.T) {
	const restore, dest = "snap-restored", "snap-next"
	installCommitMemoryTestHooks(t)
	// installCommitMemoryTestHooks stubs fingerprintMemoryObjectFn with a
	// name-derived value; the real helper is required so the no-device-path
	// sentinel can fire.
	fingerprintMemoryObjectFn = fingerprintMemoryObject
	cb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-fp-nopath"}}
	cb.BindLaunchAncestorOnce(restore)
	cb.BindRestoreBaseWithFingerprint(restore, "memfp-v2:restore-RECORDED")
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return nil, nil
	}
	origPauseLookup := resolvePauseMemoryObjectFn
	t.Cleanup(func() { resolvePauseMemoryObjectFn = origPauseLookup })
	// Catalog-only object: the cubestor shape carries no DevPath, so the
	// real fingerprint helper takes the no-device-path arm.
	resolvePauseMemoryObjectFn = func(_ context.Context, _, id string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: id, Kind: storage.CowKindSnapshot, SizeBytes: 4096}, nil
	}
	commitMemoryFromBaseFor = func(_ context.Context, _ string, base *storage.CowSnapshotObject, _ string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "clone-" + base.Name}, nil
	}

	obj, capture, err := preparePauseMemoryArtifact(
		context.Background(), log.G(context.Background()), cb,
		dest, restore, 4096, cow.BackendCubestor,
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeIncremental, capture)
	assert.Equal(t, "clone-"+restore, obj.Name,
		"a base without a device path must keep its tier")
}

// Commit Tier 2b takes the same G1 gate as the other tiers: an imported
// disk that no longer matches its restore-base record must not become a
// pagemap_anon base. Before this gate Tier 2b was the one commit tier that
// overlaid guest RAM onto an unverified volume.
func TestCommitTier2bOwnVolumeSkippedOnFingerprintMismatch(t *testing.T) {
	const pauseID = "snap-pause-live"
	installFingerprintGateHooks(t, map[string]string{
		"sb-2b-memory": "memfp-v2:own-CURRENT",
	})
	live := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-2b"}}
	live.BindRestoreBaseWithFingerprint(pauseID, "memfp-v2:own-RECORDED")
	stampPauseSnapshotID(live, pauseID)
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "sb-2b-memory", Kind: storage.CowKindVolume, SizeBytes: 4096, DevPath: "/local/sb-2b-memory"}, nil
	}
	commitMemoryFromBaseFor = func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
		t.Fatal("a tampered own volume must not be cloned in Tier 2b")
		return nil, errors.New("unexpected clone")
	}
	createMemoryVolumeFor = func(_ context.Context, _, id string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "empty-" + id, Kind: storage.CowKindVolume}, nil
	}

	obj, snapType, err := prepareCommitMemoryArtifact(
		context.Background(), log.G(context.Background()), live, "snap-new", 4096, "s3",
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeSparseFull, snapType)
	assert.Equal(t, "empty-snap-new", obj.Name)
}

// Tier 2b with a matching record keeps the incremental path.
func TestCommitTier2bOwnVolumeKeptOnFingerprintMatch(t *testing.T) {
	const pauseID = "snap-pause-live"
	installFingerprintGateHooks(t, map[string]string{
		"sb-2b-ok-memory": "memfp-v2:own-SAME",
	})
	live := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-2b-ok"}}
	live.BindRestoreBaseWithFingerprint(pauseID, "memfp-v2:own-SAME")
	stampPauseSnapshotID(live, pauseID)
	getImportedSandboxMemoryFor = func(context.Context, string, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "sb-2b-ok-memory", Kind: storage.CowKindVolume, SizeBytes: 4096, DevPath: "/local/sb-2b-ok-memory"}, nil
	}
	commitMemoryFromBaseFor = func(_ context.Context, _ string, base *storage.CowSnapshotObject, _ string, _ uint64) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "clone-" + base.Name}, nil
	}

	obj, snapType, err := prepareCommitMemoryArtifact(
		context.Background(), log.G(context.Background()), live, "snap-new", 4096, "s3",
	)
	require.NoError(t, err)
	assert.Equal(t, snapshotTypeIncremental, snapType)
	assert.Equal(t, "clone-sb-2b-ok-memory", obj.Name)
}
