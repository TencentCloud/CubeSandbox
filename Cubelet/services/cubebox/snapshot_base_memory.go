// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// Test hooks so prepareCommitMemoryArtifact's ladder can be driven without cubecow.
var (
	resolveBaseMemoryObjectFn        = resolveBaseMemoryObject
	resolveRestoreBaseMemoryObjectFn = resolveRestoreBaseMemoryObject
	commitMemoryFromBaseFor          = storage.CommitMemoryFromBaseFor
	createMemoryVolumeFor            = storage.CreateMemoryVolumeFor
	getImportedSandboxMemoryFor      = storage.GetImportedSandboxMemoryFor
)

// ErrNoBaseMemoryForIncremental is returned when CommitSandbox cannot
// determine a base memory object for the running sandbox. Without a base the
// hypervisor's incremental memory snapshot cannot be produced (it would have
// nothing to overlay anonymous CoW pages onto), so callers must surface this
// to the user instead of silently degrading to a full snapshot.
var ErrNoBaseMemoryForIncremental = errors.New("no base memory object for incremental snapshot")

// resolveBaseSnapshotID returns the snapshot the next soft-dirty commit
// clones. Only the sandbox's memory lineage is consulted. Create-request
// annotations are not a memory base: a restart rebuilds the CubeBox with an
// empty lineage, and reading the original template id here would overlay
// the new VM's dirty pages onto pre-restart memory.
func resolveBaseSnapshotID(cb *cubeboxstore.CubeBox) string {
	if cb == nil {
		return ""
	}
	return cb.RuntimeBaseID()
}

// resolveBaseMemoryObject looks up the cubecow memory object that backs the
// snapshot the sandbox is currently bound to. This is the source that
// CommitSandbox will reflink-clone for a soft-dirty / pagemap_anon
// incremental memory snapshot.
//
// Returns ErrNoBaseMemoryForIncremental wrapped with context on any of:
//   - the sandbox is not bound to any snapshot/template,
//   - the local catalog entry is missing or has no memory_vol recorded,
//   - the cubecow object can no longer be resolved on the host.
//
// Callers (notably prepareCommitMemoryArtifact) are expected to recognize
// the sentinel via errors.Is and gracefully fall back to a sparse-full snapshot;
// previous incarnations of CommitSandbox hard-failed instead, but with the
// soft-dirty path live we prefer "produce a slightly larger but correct
// snapshot" over "fail the user-facing commit when the lineage breaks".
func resolveBaseMemoryObject(ctx context.Context, cb *cubeboxstore.CubeBox, backend string) (*storage.CowSnapshotObject, error) {
	// Soft-dirty assumes the cloned file already holds every page modified up
	// to the previous commit. A MemoryEncodingCubeIAADirty snapshot only keeps
	// the raw base in MemoryVol (its dirty pages live in memory.stream), so it
	// cannot serve as a soft-dirty base; Tier 2 (pagemap_anon) handles it.
	return resolveMemoryObjectFromSnapshotIDFor(ctx, backend, resolveBaseSnapshotID(cb), false)
}

// resolveRestoreBaseSnapshotID returns the snapshot whose memory image the
// running VM was last restored from. Set by Create's restore path and by
// Rollback; Commit does not advance it. Empty means there is no pagemap_anon
// base. Create-request annotations are never a fallback.
func resolveRestoreBaseSnapshotID(cb *cubeboxstore.CubeBox) string {
	if cb == nil {
		return ""
	}
	return cb.RestoreBaseID()
}

// resolveRestoreBaseMemoryObject is the pagemap_anon fallback's analogue
// of resolveBaseMemoryObject: resolves the cubecow memory object for the
// snapshot the VM was last restored from. Same sentinel-error contract.
func resolveRestoreBaseMemoryObject(ctx context.Context, cb *cubeboxstore.CubeBox, backend string) (*storage.CowSnapshotObject, error) {
	return resolveMemoryObjectFromSnapshotID(ctx, backend, resolveRestoreBaseSnapshotID(cb))
}

// resolveLaunchAncestorSnapshotID is the memory base Pause copies from:
// the template or customer snapshot this sandbox was first started from.
// It ignores the last-commit / last-restore bindings and the pause snap
// itself (those change across Pause/Resume/Commit).
func resolveLaunchAncestorSnapshotID(cb *cubeboxstore.CubeBox) string {
	if cb == nil {
		return ""
	}
	return cb.LaunchAncestorID()
}

// launchAncestorFromRequest is the create-time translation of the request
// into a launch ancestor. It is the only place a create annotation may
// become a memory base, and only when this create actually restores memory.
// Restart does not call it.
func launchAncestorFromRequest(cb *cubeboxstore.CubeBox) string {
	if cb == nil {
		return ""
	}
	pauseID := stampedPauseSnapshotID(cb)
	for _, id := range []string{
		cb.Annotations[constants.MasterAnnotationLaunchMemorySnapshotID],
		cb.Annotations[constants.MasterAnnotationRuntimeSnapshotID],
		cb.Annotations[constants.MasterAnnotationAppSnapshotTemplateID],
	} {
		if isUsableLaunchAncestorID(id, pauseID) {
			return strings.TrimSpace(id)
		}
	}
	return ""
}

// launchAncestorIsLastRestore reports whether an incremental overlay onto a
// clone of the launch ancestor is valid. pagemap_anon records anon pages
// dirty *since the last restore*; the dest must already hold every still-
// clean page from that restore. The template/first customer snap only
// satisfies that when the VM was last restored from the same image — the
// first Pause after Create-from-template.
//
// After Resume the restore-base is the pause package. Resume keeps that
// catalog so the next Pause can clone it. Cloning the template and asking for
// incremental would drop
// every page that landed in the pause image and stayed clean. The next
// restore then comes up holey: agent health can still answer, then
// set_guest_date_time/reseed hang on ttrpc.
func launchAncestorIsLastRestore(restoreID, ancestorID string) bool {
	ancestorID = strings.TrimSpace(ancestorID)
	if ancestorID == "" {
		return false
	}
	// No restore base means this VM's memory is not the ancestor image.
	// Create-from-template stamps both together. Opaque resume and restart
	// leave the restore base empty on purpose; treating that as "ancestor
	// incremental is fine" would overlay fresh pages onto stale memory.
	return strings.TrimSpace(restoreID) == ancestorID
}

func isUsableLaunchAncestorID(id, pauseID string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if pauseID != "" && id == pauseID {
		return false
	}
	return true
}

func stampLaunchMemoryAncestorOnce(cb *cubeboxstore.CubeBox, id string) {
	if cb == nil {
		return
	}
	if !isUsableLaunchAncestorID(id, stampedPauseSnapshotID(cb)) {
		return
	}
	cb.BindLaunchAncestorOnce(id)
}

func resolveMemoryObjectFromSnapshotID(ctx context.Context, backend, snapshotID string) (*storage.CowSnapshotObject, error) {
	return resolveMemoryObjectFromSnapshotIDFor(ctx, backend, snapshotID, true)
}

func resolveMemoryObjectFromSnapshotIDFor(ctx context.Context, backend, snapshotID string, allowDirtyBase bool) (*storage.CowSnapshotObject, error) {
	if snapshotID == "" {
		return nil, fmt.Errorf("%w: sandbox is not bound to any snapshot or template", ErrNoBaseMemoryForIncremental)
	}
	entry, err := storage.GetLocalSnapshotFor(ctx, backend, snapshotID)
	if err != nil {
		return nil, fmt.Errorf("%w: catalog lookup for %s: %v", ErrNoBaseMemoryForIncremental, snapshotID, err)
	}
	memoryVol := strings.TrimSpace(entry.MemoryVol)
	if memoryVol == "" {
		return nil, fmt.Errorf("%w: catalog entry for %s has no memory_vol", ErrNoBaseMemoryForIncremental, snapshotID)
	}
	// An encoded image is not guest RAM. A MemoryEncodingCubeIAADirty entry
	// still stores the raw base image in MemoryVol (the modified pages live in
	// memory.stream), so pagemap_anon callers (allowDirtyBase=true) can reuse
	// it as their base; soft-dirty (allowDirtyBase=false) cannot.
	if storage.MemoryImageEncoded(entry) {
		if !(allowDirtyBase && strings.TrimSpace(entry.MemoryEncoding) == storage.MemoryEncodingCubeIAADirty) {
			return nil, fmt.Errorf("%w: memory of %s is %s-encoded and cannot be an overlay base",
				ErrNoBaseMemoryForIncremental, snapshotID, entry.MemoryEncoding)
		}
	}
	memoryKind := strings.TrimSpace(entry.MemoryKind)
	if memoryKind == "" {
		memoryKind = storage.CowKindVolume
	}
	// Cubestor clones by name under the source lifecycle lock. Resolving a
	// transient device here would create an attachment with no VM owner.
	if storage.IsCubestorBackend(backend) {
		return &storage.CowSnapshotObject{Name: memoryVol, Kind: memoryKind}, nil
	}
	devPath, err := storage.ResolveObjectPathFor(ctx, backend, memoryVol, memoryKind)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve %s/%s: %v", ErrNoBaseMemoryForIncremental, memoryVol, memoryKind, err)
	}
	return &storage.CowSnapshotObject{
		Name:    memoryVol,
		Kind:    memoryKind,
		DevPath: devPath,
	}, nil
}

func canUseIncrementalMemoryBase(base *storage.CowSnapshotObject, memorySizeBytes uint64) bool {
	if base == nil {
		return false
	}
	if memorySizeBytes == 0 {
		return true
	}
	// Regular-file backends (XFS reflink) expose file size via os.Stat; block
	// devices (e.g. /dev/mapper/...) report st.Size()==0 and fall through to
	// CommitMemoryFromBaseFor, which checks the true size and returns
	// storage.ErrMemorySnapshotTooSmall when undersized.
	if base.SizeBytes == 0 && base.DevPath != "" {
		if st, err := os.Stat(base.DevPath); err == nil && st.Size() > 0 {
			base.SizeBytes = uint64(st.Size())
		}
	}
	return base.SizeBytes == 0 || base.SizeBytes >= memorySizeBytes
}

func snapshotBaseFallbackError(err error) bool {
	return snapshotBaseDisappeared(err) || errors.Is(err, storage.ErrMemorySnapshotTooSmall)
}

// tryClonePauseCatalogBase clones the memory image of snapshotID as the memory
// artifact of a pause package and returns it with the snapshot type to take:
// snapshotTypeCompressedDirty when dirtyMode is on (the modified pages are then
// compressed over the clone, which stays untouched) and snapshotTypeIncremental
// otherwise. A base that cannot be used yields (nil, "", nil) and the caller
// falls back to a sparse-full snapshot.
func tryClonePauseCatalogBase(
	ctx context.Context,
	stepLog *log.CubeWrapperLogEntry,
	backend, label, snapshotID, templateID string,
	memorySizeBytes uint64,
	dirtyMode bool,
) (*storage.CowSnapshotObject, string, error) {
	base, err := resolveMemoryObjectFromSnapshotID(ctx, backend, snapshotID)
	if err != nil {
		if errors.Is(err, ErrNoBaseMemoryForIncremental) {
			stepLog.Warnf("pause memory artifact: %s %s unavailable (%v); falling back to sparse-full snapshot", label, snapshotID, err)
			return nil, "", nil
		}
		return nil, "", err
	}
	if !canUseIncrementalMemoryBase(base, memorySizeBytes) {
		stepLog.Warnf("pause memory artifact: %s %s size %d < %d; falling back to sparse-full snapshot", label, snapshotID, base.SizeBytes, memorySizeBytes)
		return nil, "", nil
	}
	memoryObject, cloneErr := commitMemoryFromBaseFor(ctx, backend, base, templateID, memorySizeBytes)
	if cloneErr != nil {
		if snapshotBaseFallbackError(cloneErr) {
			stepLog.Warnf("pause memory artifact: %s %s unusable (%v); falling back to sparse-full snapshot", label, snapshotID, cloneErr)
			return nil, "", nil
		}
		return nil, "", cloneErr
	}
	if dirtyMode {
		stepLog.Infof("pause memory artifact: cloned %s %s (%s/%s) -> %s as dirty base, snapshot type=%s",
			label, snapshotID, base.Name, base.Kind, memoryObject.Name, snapshotTypeCompressedDirty)
		return memoryObject, snapshotTypeCompressedDirty, nil
	}
	stepLog.Infof("pause memory artifact: cloned %s %s (%s/%s) -> %s, snapshot type=%s",
		label, snapshotID, base.Name, base.Kind, memoryObject.Name, snapshotTypeIncremental)
	return memoryObject, snapshotTypeIncremental, nil
}

// preparePauseMemoryArtifact builds the dest the VMM writes an incremental
// overlay into.
//
//  1. Own memory volume recorded by an older release. Resume keeps the pause
//     catalog; this volume is the live clone of that image when no local
//     catalog exists.
//  2. Launch ancestor, but only when that image is the VM's last restore
//     (first Pause after Create-from-template). See
//     [launchAncestorIsLastRestore].
//  3. Last-restore catalog. Resume keeps the pause package so this Pause
//     can incremental-overlay onto that image; Cubelet GCs the old
//     package after this Pause succeeds (or on Destroy).
//  4. Sparse-full dump into an empty volume when no catalog/volume base is
//     left (template gone, cold boot, restart, memory resize, or an
//     own-volume clone that failed).
func preparePauseMemoryArtifact(
	ctx context.Context,
	stepLog *log.CubeWrapperLogEntry,
	cb *cubeboxstore.CubeBox,
	templateID, priorPauseID string,
	memorySizeBytes uint64,
	backend string,
) (*storage.CowSnapshotObject, string, error) {
	ctx = storage.WithCubestorVolumeType(ctx, storage.CubestorVolumeTypeCheckpoint)
	// The modified pages can only be compressed over a reflink clone of a base
	// image, so a backend that does not share extents pauses as it would with
	// the setting off.
	dirtyMode := storage.DirtySnapshotsOn() && cow.IsReflinkBackend(backend)
	stampLaunchMemoryAncestorOnce(cb, resolveLaunchAncestorSnapshotID(cb))
	sandboxID := ""
	if cb != nil {
		sandboxID = strings.TrimSpace(cb.ID)
		if sandboxID == "" {
			sandboxID = strings.TrimSpace(cb.SandboxID)
		}
	}
	// Resolve the lineage once for the decision below. Pause already holds the
	// sandbox lifecycle lock, so this is about one decision reading one sample
	// rather than bracing for concurrent writers.
	ancestorID := resolveLaunchAncestorSnapshotID(cb)
	restoreID := resolveRestoreBaseSnapshotID(cb)
	if live, liveErr := getImportedSandboxMemoryFor(ctx, backend, sandboxID); liveErr != nil {
		stepLog.Warnf("pause memory artifact: own volume lookup failed (%v); trying a catalog base", liveErr)
	} else if live != nil {
		// The imported/cloned disk is only a valid pagemap_anon base while it
		// is still the image this VM was restored from. Restart and opaque
		// resume leave the disk behind but replace guest memory, so cloning it
		// would overlay the new VM's anon pages onto pre-restart bytes. Commit
		// applies the same gate through importedMemoryIsCurrentRestore; Pause
		// must not skip it.
		switch {
		case !importedMemoryWasLivePauseBase(restoreID, priorPauseID, ancestorID, sandboxRolledBackSinceCreate(cb)):
			stepLog.Warnf("pause memory artifact: own volume %s is not the live restore base for %s; skipping it", live.Name, sandboxID)
		case !canUseIncrementalMemoryBase(live, memorySizeBytes):
			stepLog.Warnf("pause memory artifact: own volume %s size %d < %d; skipping incremental base", live.Name, live.SizeBytes, memorySizeBytes)
		default:
			memoryObject, cloneErr := commitMemoryFromBaseFor(ctx, backend, live, templateID, memorySizeBytes)
			if cloneErr == nil {
				if dirtyMode {
					stepLog.Infof("pause memory artifact: cloned own volume %s/%s -> %s as dirty base, snapshot type=%s",
						live.Name, live.Kind, memoryObject.Name, snapshotTypeCompressedDirty)
					return memoryObject, snapshotTypeCompressedDirty, nil
				}
				stepLog.Infof("pause memory artifact: cloned own volume %s/%s -> %s, snapshot type=%s",
					live.Name, live.Kind, memoryObject.Name, snapshotTypeIncremental)
				return memoryObject, snapshotTypeIncremental, nil
			}
			stepLog.Warnf("pause memory artifact: own volume %s clone failed (%v); trying a catalog base", live.Name, cloneErr)
		}
	}

	if launchAncestorIsLastRestore(restoreID, ancestorID) {
		memoryObject, snapshotType, err := tryClonePauseCatalogBase(ctx, stepLog, backend, "launch ancestor", ancestorID, templateID, memorySizeBytes, dirtyMode)
		if err != nil {
			return nil, "", err
		}
		if memoryObject != nil {
			return memoryObject, snapshotType, nil
		}
	} else {
		stepLog.Warnf("pause memory artifact: launch ancestor %s is not last restore %s; skipping ancestor incremental",
			ancestorID, restoreID)
		if restoreID != "" {
			memoryObject, snapshotType, err := tryClonePauseCatalogBase(ctx, stepLog, backend, "last restore", restoreID, templateID, memorySizeBytes, dirtyMode)
			if err != nil {
				return nil, "", err
			}
			if memoryObject != nil {
				return memoryObject, snapshotType, nil
			}
		}
	}

	memoryObject, createErr := createMemoryVolumeFor(ctx, backend, templateID, memorySizeBytes)
	if createErr != nil {
		return nil, "", createErr
	}
	stepLog.Infof("pause memory artifact: created empty memory volume %s/%s, snapshot type=%s",
		memoryObject.Name, memoryObject.Kind, snapshotTypeSparseFull)
	return memoryObject, snapshotTypeSparseFull, nil
}

// commitCubestorVolumeType maps a CommitSandbox target ID to its Cubestor
// volume type. Control-plane template commits use a "tpl-" ID prefix,
// whereas user snapshots use "snap-".
func commitCubestorVolumeType(templateID string) string {
	if strings.HasPrefix(strings.TrimSpace(templateID), "tpl-") {
		return storage.CubestorVolumeTypeTemplate
	}
	return storage.CubestorVolumeTypeSnapshot
}

// prepareCommitMemoryArtifact returns the cubecow memory object that
// cube-runtime (CommitSandbox) will write its memory snapshot into, plus
// the snapshot type flag for this capture.
//
// Four-tier degradation:
//
// Tier 1 — soft-dirty + reflink from previous snapshot (the happy path).
// resolveBaseMemoryObject returns the runtime-binding snapshot's memory
// file; we reflink-clone it as the destination for this commit and ask
// cube-runtime for a soft-dirty per-cycle delta. The cloned file already
// contains the previous snapshot's memory bytes, satisfying soft-dirty's
// "destination must hold every still-clean page" precondition; the
// kernel-side soft-dirty bitmap only writes the pages the guest actually
// dirtied since the previous snapshot operation, giving a true delta and
// minimum disk write amplification.
//
// Tier 2 — incremental(pagemap_anon) + reflink from last-restore base.
// Reached when the runtime-binding snapshot's memory file no longer exists
// (e.g. operator deleted the most recent commit between commits). We look
// up the snapshot the VM was last *restored* from (a separate lineage
// binding that Commit does not advance) and reflink from its memory file.
// pagemap_anon's bitmap captures every anon page dirty *since the last
// restore*, which is exactly the delta we need to overlay onto that base to
// produce a self-contained image. If the VM is later restored from an
// opaque source that Cubelet cannot reflink from, that restore path clears
// this binding so this tier is skipped. Pause uses
// preparePauseMemoryArtifact: own vol, then ancestor only when it is
// the last restore, otherwise last-restore catalog or sparse-full.
//
// Tier 2b — incremental(pagemap_anon) + clone of a legacy own memory volume.
// A same-node Resume keeps the pause catalog (tier 1/2); 2b is the fallback
// when that catalog is later lost and an older release recorded an own memory
// disk. Only used when ImportedMemoryVol is still the last restore
// (restore-base binding equals the pause id). Rollback restamps restore-base
// and opaque resume clears it; both leave a stale import that must not become
// a pagemap_anon dest.
//
// Tier 3 — sparse-full + fresh empty volume. The last-resort fallback when
// even the last-restore base file is gone (e.g. fs-only cold boot, restart,
// or deleted source template). VMM skips unmapped and all-zero chunks when
// writing into the fresh empty volume, avoiding full-quota writes while
// producing the same logical memory image.
//
// Non-sentinel errors propagate unchanged so genuine infrastructure
// failures surface to the caller.
//
// The caller owns the returned cubecow object: any subsequent failure in
// CommitSandbox must delete it to avoid orphaned cubecow state.
func prepareCommitMemoryArtifact(
	ctx context.Context,
	stepLog *log.CubeWrapperLogEntry,
	cb *cubeboxstore.CubeBox,
	templateID string,
	memorySizeBytes uint64,
	backend string,
) (*storage.CowSnapshotObject, string, error) {
	if storage.DirtySnapshotsOn() && cow.IsReflinkBackend(backend) {
		// Dirty-page compression (Sabre, OSDI 2024) pairs pagemap_anon with a
		// reflink clone of the VM's last-restore base image: the clone stays
		// untouched and only the anonymous pages are compressed into
		// memory.stream. Without a base to clone the snapshot goes through the
		// tiers below, as with the setting off. A base is unusable by the same
		// rules as there: smaller than the VM's memory, or gone while cloning.
		restoreBase, restoreErr := resolveRestoreBaseMemoryObjectFn(ctx, cb, backend)
		if restoreErr == nil {
			if !canUseIncrementalMemoryBase(restoreBase, memorySizeBytes) {
				restoreErr = fmt.Errorf("%w: restore base size %d < %d", ErrNoBaseMemoryForIncremental, restoreBase.SizeBytes, memorySizeBytes)
			} else {
				memoryObject, err := commitMemoryFromBaseFor(ctx, backend, restoreBase, templateID, memorySizeBytes)
				if err == nil {
					stepLog.Infof("memory artifact: reflink-cloned last-restore base %s/%s -> %s as dirty base, snapshot type=%s",
						restoreBase.Name, restoreBase.Kind, memoryObject.Name, snapshotTypeCompressedDirty)
					return memoryObject, snapshotTypeCompressedDirty, nil
				}
				if !snapshotBaseFallbackError(err) {
					return nil, "", err
				}
				restoreErr = fmt.Errorf("%w: restore base unusable before clone: %v", ErrNoBaseMemoryForIncremental, err)
			}
		}
		if !errors.Is(restoreErr, ErrNoBaseMemoryForIncremental) {
			return nil, "", restoreErr
		}
		if live, liveErr := importedSandboxMemoryForCommit(ctx, cb, backend); liveErr != nil {
			stepLog.Warnf("memory artifact: own volume lookup failed (%v); the snapshot is not compressed", liveErr)
		} else if live != nil && canUseIncrementalMemoryBase(live, memorySizeBytes) {
			memoryObject, err := commitMemoryFromBaseFor(ctx, backend, live, templateID, memorySizeBytes)
			if err == nil {
				stepLog.Infof("memory artifact: reflink-cloned own volume %s/%s -> %s as dirty base, snapshot type=%s",
					live.Name, live.Kind, memoryObject.Name, snapshotTypeCompressedDirty)
				return memoryObject, snapshotTypeCompressedDirty, nil
			}
			stepLog.Warnf("memory artifact: own volume %s clone failed (%v); the snapshot is not compressed",
				live.Name, err)
		}
		stepLog.Warnf("memory artifact: last-restore base unavailable (%v); the snapshot is not compressed", restoreErr)
	}

	// ─── Tier 1: soft-dirty over previous-snapshot base ───────────────
	baseMemoryObject, baseErr := resolveBaseMemoryObjectFn(ctx, cb, backend)
	if baseErr == nil {
		if !canUseIncrementalMemoryBase(baseMemoryObject, memorySizeBytes) {
			baseErr = fmt.Errorf("%w: base size %d < %d", ErrNoBaseMemoryForIncremental, baseMemoryObject.SizeBytes, memorySizeBytes)
		} else {
			memoryObject, err := commitMemoryFromBaseFor(ctx, backend, baseMemoryObject, templateID, memorySizeBytes)
			if err == nil {
				stepLog.Infof("memory artifact: cloned previous snapshot %s -> %s", baseMemoryObject.Name, memoryObject.Name)
				return memoryObject, snapshotTypeSoftDirty, nil
			}
			if !snapshotBaseFallbackError(err) {
				return nil, "", err
			}
			baseErr = fmt.Errorf("%w: base unusable before clone: %v", ErrNoBaseMemoryForIncremental, err)
		}
	}
	if !errors.Is(baseErr, ErrNoBaseMemoryForIncremental) {
		return nil, "", baseErr
	}

	// ─── Tier 2: pagemap_anon over last-restore base ──────────────────
	// soft-dirty's bitmap was last reset at the previous commit, so its
	// state would not match the older last-restore file we're reflinking
	// from. pagemap_anon's "anon pages currently dirty" set, on the other
	// hand, was last reset at the VM's last restore — exactly the moment
	// captured by the snapshot id stored in the restore-base binding —
	// which makes its bitmap consistent with this base.
	restoreBase, restoreErr := resolveRestoreBaseMemoryObjectFn(ctx, cb, backend)
	if restoreErr == nil {
		if !canUseIncrementalMemoryBase(restoreBase, memorySizeBytes) {
			restoreErr = fmt.Errorf("%w: restore base size %d < %d", ErrNoBaseMemoryForIncremental, restoreBase.SizeBytes, memorySizeBytes)
		} else {
			memoryObject, err := commitMemoryFromBaseFor(ctx, backend, restoreBase, templateID, memorySizeBytes)
			if err == nil {
				stepLog.Warnf("memory artifact: using last-restore base %s -> %s", restoreBase.Name, memoryObject.Name)
				return memoryObject, snapshotTypeIncremental, nil
			}
			if !snapshotBaseFallbackError(err) {
				return nil, "", err
			}
			restoreErr = fmt.Errorf("%w: restore base unusable before clone: %v", ErrNoBaseMemoryForIncremental, err)
		}
	}
	if !errors.Is(restoreErr, ErrNoBaseMemoryForIncremental) {
		return nil, "", restoreErr
	}

	// ─── Tier 2b: own memory volume when the pause catalog is gone ────
	// A catalog miss may still leave a sandbox-private memory disk recorded by
	// an older release. It is used only while it is still the last restore (see
	// importedMemoryIsCurrentRestore).
	if live, liveErr := importedSandboxMemoryForCommit(ctx, cb, backend); liveErr != nil {
		stepLog.Warnf("memory artifact: own volume lookup failed (%v); falling back to sparse-full snapshot", liveErr)
	} else if live != nil && canUseIncrementalMemoryBase(live, memorySizeBytes) {
		memoryObject, err := commitMemoryFromBaseFor(ctx, backend, live, templateID, memorySizeBytes)
		if err == nil {
			stepLog.Warnf("memory artifact: catalog bases unavailable (%v; %v); "+
				"falling back to incremental(pagemap_anon) over own volume %s/%s -> %s",
				baseErr, restoreErr, live.Name, live.Kind, memoryObject.Name)
			return memoryObject, snapshotTypeIncremental, nil
		}
		stepLog.Warnf("memory artifact: own volume %s clone failed (%v); falling back to sparse-full snapshot",
			live.Name, err)
	}

	// ─── Tier 3: sparse-full + fresh empty volume ─────────────────────
	stepLog.Warnf("memory artifact: both previous-snapshot base (%v) and last-restore base (%v) "+
		"unavailable; falling back to sparse-full snapshot", baseErr, restoreErr)
	memoryObject, err := createMemoryVolumeFor(ctx, backend, templateID, memorySizeBytes)
	if err != nil {
		return nil, "", err
	}
	stepLog.Infof("memory artifact: created empty memory volume %s/%s, snapshot type=%s",
		memoryObject.Name, memoryObject.Kind, snapshotTypeSparseFull)
	return memoryObject, snapshotTypeSparseFull, nil
}

func snapshotBaseDisappeared(err error) bool {
	var cowErr *cubecow.CowError
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, storage.ErrCowObjectMissing) ||
		(errors.As(err, &cowErr) && cowErr.Code == cubecow.SemNotFound)
}

func importedSandboxMemoryForCommit(
	ctx context.Context,
	cb *cubeboxstore.CubeBox,
	backend string,
) (*storage.CowSnapshotObject, error) {
	sandboxID := ""
	if cb != nil {
		sandboxID = strings.TrimSpace(cb.ID)
		if sandboxID == "" {
			sandboxID = strings.TrimSpace(cb.SandboxID)
		}
	}
	live, err := getImportedSandboxMemoryFor(ctx, backend, sandboxID)
	if err != nil {
		return nil, err
	}
	if !shouldUseImportedMemoryForCommit(cb, live) {
		return nil, nil
	}
	return live, nil
}

// importedMemoryIsCurrentRestore is the Tier 2b gate. ImportedMemoryVol is
// recorded by an older release at Create/Resume.
// Rollback restamps the restore base onto the rollback target and
// leaves the import pointing at the pre-rollback disk. Opaque resume
// clears the restore base and also leaves the vol stale. Incremental
// onto that disk would drop pages that landed in the new restore image.
//
// Require the Cubelet-stamped pause binding, and require
// restore-base == pause id: that is the Resume path this fallback is for.
// FromSnap without a pause binding stays on catalog / full.
func importedMemoryIsCurrentRestore(cb *cubeboxstore.CubeBox) bool {
	if cb == nil {
		return false
	}
	restoreID := cb.RestoreBaseID()
	if restoreID == "" {
		return false
	}
	pauseID := cubeBoxLabel(cb, constants.MasterAnnotationPauseSnapshotID)
	if pauseID == "" {
		return false
	}
	return restoreID == pauseID
}

// importedMemoryWasLivePauseBase is the Pause-side gate. Pause stamps the new
// snapshot id before preparing the artifact, so comparing against the current
// pause binding would always fail. Instead it asks whether the imported/cloned
// disk is still the image this VM was restored from.
//
// Two shapes minted that disk in older releases:
//   - pause resume: the source is a pause package, and the live pause id is the
//     restore base until this Pause replaces it;
//   - FromSnap: the source is the customer snapshot itself and no pause package
//     exists yet, so the disk is the live base only while the VM still sits on
//     its launch ancestor (and has never been anywhere else).
//
// Restart and opaque resume leave the disk behind but replace guest memory;
// both have an empty restoreID, so every arm rejects them.
//
// The FromSnap arm additionally requires that no rollback followed the create.
// A rollback to the launch ancestor makes restoreID == ancestorID again, and
// the stale import is only released best-effort (releaseImportedMemoryAfterRollback
// returns nil on a metadata read error), so the ids alone cannot prove the disk
// still describes this guest. Refusing costs one full capture; getting it wrong
// would silently drop every page the rollback target brought in.
//
// Takes the ids the caller already resolved so the own-volume decision reads
// the lineage once, next to the ancestor lookup that uses the same values.
func importedMemoryWasLivePauseBase(restoreID, priorPauseID, ancestorID string, rolledBack bool) bool {
	restoreID = strings.TrimSpace(restoreID)
	if restoreID == "" {
		return false
	}
	// A rollback replaces guest memory from a different image, and the import is
	// only released best-effort. Nothing about the ids proves the disk survived
	// intact, so refuse both arms rather than reason about which one matched.
	if rolledBack {
		return false
	}
	if priorPauseID = strings.TrimSpace(priorPauseID); priorPauseID != "" {
		return restoreID == priorPauseID
	}
	return restoreID == strings.TrimSpace(ancestorID)
}

// sandboxRolledBackSinceCreate reports whether a rollback happened since this
// VM's current incarnation was created.
//
// Scope matters here. The guest metrics epoch is reset to fresh_create by every
// successful Create, and pause resume is a Create: it rebuilds the sandbox row
// and re-mints the memory restore binding from the pause package
// (prefetchRestoreMemoryVolURL), so the epoch's window and the restore binding's
// lifetime start together. Within that window the reason only ever moves away
// from rollback by another rollback.
//
// A missing epoch (non-cubecow, or a row predating the field) means "not known
// to be rolled back", which matches master's behaviour for the same rows.
func sandboxRolledBackSinceCreate(cb *cubeboxstore.CubeBox) bool {
	epoch := cb.GuestMetricsEpochCopy()
	return epoch != nil && epoch.Reason == cubeboxstore.GuestMetricsEpochRollback
}

// shouldUseImportedMemoryForCommit is the testable Tier 2b decision:
// a non-empty imported volume plus importedMemoryIsCurrentRestore.
func shouldUseImportedMemoryForCommit(cb *cubeboxstore.CubeBox, live *storage.CowSnapshotObject) bool {
	if live == nil || strings.TrimSpace(live.Name) == "" {
		return false
	}
	return importedMemoryIsCurrentRestore(cb)
}
