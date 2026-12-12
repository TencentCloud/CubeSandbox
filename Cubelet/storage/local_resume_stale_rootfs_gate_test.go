// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// Tests of the #1847 reclaim that need no cubecow engine; the ones against
// the real reflink engine are in local_resume_stale_rootfs_test.go.

const (
	staleResumeSandboxID  = "sb1847"
	staleResumeTemplateID = "snap-1847" // the pause snapshot's rootfs is tpl-snap-1847-rootfs
)

var staleRootfsData = []byte("written by the VM of a failed resume")

func resumeCreateContext(withPausedRow bool) *workflow.CreateContext {
	opts := pauseResumeCreateContext(staleResumeSandboxID, map[string]string{
		constants.MasterAnnotationPauseSnapshotID:  staleResumeTemplateID,
		constants.MasterAnnotationDesiredSandboxID: staleResumeSandboxID,
	})
	if withPausedRow {
		row := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: staleResumeSandboxID, SandboxID: staleResumeSandboxID}}
		opts.PausedTombstone = row
		opts.PausedTombstoneGuard = &workflow.PausedTombstoneGuard{Epoch: 1, OrigRow: row}
	}
	return opts
}

func noVolumes() *StorageInfo {
	return &StorageInfo{Volumes: map[string]*BackendFileInfo{}}
}

// The S3 store reuses its writable volume on a retry and is left alone: no
// in-use check, no delete.
func TestResumeRetryLeavesS3RootfsAlone(t *testing.T) {
	fake := &fakeCowVolumeManager{
		createSnapshotErr: fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, SandboxRootfsName(staleResumeSandboxID, 0)),
	}
	l := &local{s3CowManager: fake}
	opts := resumeCreateContext(true)
	opts.ReqInfo.Annotations[constants.MasterAnnotationStorageBackend] = cow.BackendS3

	_, err := l.allocateSnapshotRootfs(context.Background(), opts,
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.Empty(t, fake.resolveCalls)
	require.Empty(t, fake.deleteCalls)
	require.Len(t, fake.createSnapshotCalls, 1)
}

// Only the "already exists" collision leads to the reclaim; any other derive
// error is returned as is, without touching gen0.
func TestResumeRetryLeavesOtherDeriveErrorsAlone(t *testing.T) {
	cause := errors.New("no space left")
	fake := &fakeCowVolumeManager{createSnapshotErr: cause}
	l := &local{cowManager: fake}

	_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.Equal(t, cause, err)
	require.Empty(t, fake.resolveCalls)
	require.Empty(t, fake.deleteCalls)
	require.Len(t, fake.createSnapshotCalls, 1)
}

func TestStaleResumeRootfsReplaceable(t *testing.T) {
	otherSandbox := resumeCreateContext(true)
	otherSandbox.PausedTombstone = &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "other", SandboxID: "other"}}
	noGuard := resumeCreateContext(true)
	noGuard.PausedTombstoneGuard = nil
	cases := []struct {
		name    string
		backend string
		opts    *workflow.CreateContext
		want    bool
	}{
		{name: "local xfs", backend: cow.BackendXFS, opts: resumeCreateContext(true), want: true},
		// jfs is shared by every node: a VM on another node may hold gen0.
		{name: "jfs", backend: cow.BackendJFS, opts: resumeCreateContext(true)},
		{name: "s3", backend: cow.BackendS3, opts: resumeCreateContext(true)},
		{name: "unknown backend", backend: "nfs", opts: resumeCreateContext(true)},
		{name: "paused row of another sandbox", backend: cow.BackendXFS, opts: otherSandbox},
		{name: "paused row without guard", backend: cow.BackendXFS, opts: noGuard},
		{name: "no create context", backend: cow.BackendXFS},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, staleResumeRootfsReplaceable(tc.backend, tc.opts, staleResumeSandboxID, noVolumes()))
		})
	}
}

// staleGen0 writes a gen0 file the in-use check can open and returns its
// name and path.
func staleGen0(t *testing.T) (name, path string) {
	t.Helper()
	name = SandboxRootfsName(staleResumeSandboxID, 0)
	path = filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, staleRootfsData, 0o600))
	return name, path
}

// When resolving or deleting gen0 fails, the error keeps both the collision
// and the cause, so callers can match either, and gen0 is not derived again.
func TestResumeRetryReportsFailedRemoval(t *testing.T) {
	gen0, gen0Path := staleGen0(t)
	cause := errors.New("engine failure")
	cases := []struct {
		name        string
		fake        *fakeCowVolumeManager
		wantDeletes int
	}{
		{
			name: "resolve fails",
			fake: &fakeCowVolumeManager{resolveErrs: map[string]error{gen0: cause}},
		},
		{
			name:        "delete fails",
			fake:        &fakeCowVolumeManager{deleteErrs: map[string]error{gen0 + "|" + cowKindSnapshot: cause}},
			wantDeletes: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.fake.createSnapshotErr = fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0)
			tc.fake.resolvePaths = map[string]string{gen0: gen0Path}
			l := &local{cowManager: tc.fake}

			_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
				staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
			require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
			require.ErrorIs(t, err, cause)
			require.Len(t, tc.fake.deleteCalls, tc.wantDeletes)
			require.Len(t, tc.fake.createSnapshotCalls, 1)
		})
	}
}

// failingRederive fails the first derive with exists, as the stale gen0
// does, and every later one with cause.
type failingRederive struct {
	*fakeCowVolumeManager
	exists, cause error
	derives       int
}

func (m *failingRederive) CreateSandboxRootfsFromTemplate(_ context.Context, _, _ string, _ uint32, _ uint64) (*cowVolume, error) {
	m.derives++
	if m.derives == 1 {
		return nil, m.exists
	}
	return nil, m.cause
}

// nameKeptUntilDelete keeps the gen0 name taken until it is deleted, as the
// xfs (ficlone) engine's in-memory index does after the file is removed from
// disk by someone else: every derive collides until DeleteByKind.
type nameKeptUntilDelete struct {
	*fakeCowVolumeManager
	exists  error
	deleted bool
	derives int
}

func (m *nameKeptUntilDelete) CreateSandboxRootfsFromTemplate(ctx context.Context, sandboxID, templateID string, gen uint32, desiredSizeBytes uint64) (*cowVolume, error) {
	m.derives++
	if !m.deleted {
		return nil, m.exists
	}
	return m.fakeCowVolumeManager.CreateSandboxRootfsFromTemplate(ctx, sandboxID, templateID, gen, desiredSizeBytes)
}

func (m *nameKeptUntilDelete) DeleteByKind(ctx context.Context, name, kind string) error {
	m.deleted = true
	return m.fakeCowVolumeManager.DeleteByKind(ctx, name, kind)
}

// When gen0 is gone from disk by the time it is checked (removed by someone
// else after the collision), it is still deleted, which frees the name, and
// derived again instead of failing the resume.
func TestResumeRetryRederivesWhenStaleRootfsIsGone(t *testing.T) {
	gen0 := SandboxRootfsName(staleResumeSandboxID, 0)
	cases := []struct {
		name string
		fake *fakeCowVolumeManager
	}{
		{
			name: "engine no longer finds it",
			fake: &fakeCowVolumeManager{resolveErrs: map[string]error{
				gen0: &cubecow.CowError{Code: cubecow.SemNotFound, RawRC: int32(cubecow.SemNotFound)},
			}},
		},
		{
			name: "file gone before the check",
			fake: &fakeCowVolumeManager{resolvePaths: map[string]string{gen0: filepath.Join(t.TempDir(), gen0)}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &nameKeptUntilDelete{
				fakeCowVolumeManager: tc.fake,
				exists:               fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0),
			}
			l := &local{cowManager: store}

			volume, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
				staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
			require.NoError(t, err)
			require.Equal(t, gen0, volume.VolumeName)
			require.Equal(t, []fakeCowDeleteCall{{name: gen0, kind: cowKindSnapshot}}, tc.fake.deleteCalls)
			require.Equal(t, 2, store.derives)
		})
	}
}

// When gen0 is gone but deleting its name fails, the error says so and gen0
// is not derived again.
func TestResumeRetryReportsFailedRemovalOfGoneRootfs(t *testing.T) {
	gen0 := SandboxRootfsName(staleResumeSandboxID, 0)
	cause := errors.New("engine failure")
	fake := &fakeCowVolumeManager{
		resolveErrs: map[string]error{gen0: &cubecow.CowError{Code: cubecow.SemNotFound, RawRC: int32(cubecow.SemNotFound)}},
		deleteErrs:  map[string]error{gen0 + "|" + cowKindSnapshot: cause},
	}
	store := &nameKeptUntilDelete{
		fakeCowVolumeManager: fake,
		exists:               fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0),
	}
	l := &local{cowManager: store}

	_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.ErrorIs(t, err, cause)
	require.ErrorContains(t, err, "removing the stale copy failed")
	require.Equal(t, 1, store.derives)
}

// When the derive after the removal fails, the error says gen0 was removed
// and carries the cause of that derive.
func TestResumeRetryReportsFailedRederive(t *testing.T) {
	gen0, gen0Path := staleGen0(t)
	store := &failingRederive{
		fakeCowVolumeManager: &fakeCowVolumeManager{resolvePaths: map[string]string{gen0: gen0Path}},
		exists:               fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0),
		cause:                errors.New("clone failed"),
	}
	l := &local{cowManager: store}

	_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, store.cause)
	require.ErrorContains(t, err, "replacing "+gen0)
	require.Len(t, store.deleteCalls, 1)
	require.Equal(t, 2, store.derives)
}

// While gen0 is still open or mapped, it is kept and the error names it.
func TestResumeRetryKeepsRootfsWhileInUse(t *testing.T) {
	gen0, gen0Path := staleGen0(t)
	f, err := os.Open(gen0Path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	fake := &fakeCowVolumeManager{
		createSnapshotErr: fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0),
		resolvePaths:      map[string]string{gen0: gen0Path},
	}
	l := &local{cowManager: fake}

	_, err = l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.ErrorContains(t, err, gen0Path+" is still open or mapped")
	require.Empty(t, fake.deleteCalls)
}

// When gen0 cannot be checked, it is kept and the error says the check
// failed, apart from the "still open" case, since it may not clear up by
// itself.
func TestResumeRetryKeepsRootfsWhenUseCannotBeChecked(t *testing.T) {
	gen0 := SandboxRootfsName(staleResumeSandboxID, 0)
	fake := &fakeCowVolumeManager{
		createSnapshotErr: fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0),
		resolvePaths:      map[string]string{gen0: t.TempDir()}, // a directory takes no lease
	}
	l := &local{cowManager: fake}

	_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.ErrorIs(t, err, syscall.EINVAL)
	require.ErrorContains(t, err, "cannot check whether a process still uses it")
	require.Empty(t, fake.deleteCalls)
}

// When the snapshot to derive gen0 from cannot be resolved, gen0 is kept:
// removing it would lose the last copy without a way to derive it again.
func TestResumeRetryKeepsRootfsWhenSourceIsGone(t *testing.T) {
	gen0, gen0Path := staleGen0(t)
	source := cowTemplateRootfsName(staleResumeTemplateID)
	notFound := &cubecow.CowError{Code: cubecow.SemNotFound, RawRC: int32(cubecow.SemNotFound)}
	fake := &fakeCowVolumeManager{
		createSnapshotErr: fmt.Errorf("%w: name=%s", ErrCowObjectAlreadyExists, gen0),
		resolvePaths:      map[string]string{gen0: gen0Path},
		resolveErrs:       map[string]error{source: notFound},
	}
	l := &local{cowManager: fake}

	_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.ErrorIs(t, err, notFound)
	require.ErrorContains(t, err, "resolving "+source)
	require.Empty(t, fake.deleteCalls)
}

func TestStaleResumeRootfsKindUsesStructuredAlreadyExistsError(t *testing.T) {
	require.Equal(t, cowKindVolume, staleResumeRootfsKind(&CowObjectAlreadyExistsError{
		VolumeName: "sb-1-rootfs-gen0",
		Kind:       cowKindVolume,
	}))
	require.Equal(t, cowKindSnapshot, staleResumeRootfsKind(&CowObjectAlreadyExistsError{
		VolumeName: "sb-1-rootfs-gen0",
		Kind:       cowKindSnapshot,
	}))
	// Unstructured errors default to snapshot kind rather than substring-matching text.
	require.Equal(t, cowKindSnapshot, staleResumeRootfsKind(fmt.Errorf("%w: kind=volume", ErrCowObjectAlreadyExists)))

	// End-to-end replaceStaleResumeRootfs deletes using the structured volume kind.
	gen0, gen0Path := staleGen0(t)
	fake := &fakeCowVolumeManager{
		resolvePaths: map[string]string{
			gen0: gen0Path,
		},
	}
	store := &nameKeptUntilDelete{
		fakeCowVolumeManager: fake,
		exists: &CowObjectAlreadyExistsError{
			VolumeName: gen0,
			Kind:       cowKindVolume,
		},
	}
	l := &local{cowManager: store}
	_, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.NoError(t, err)
	require.Equal(t, []fakeCowDeleteCall{{name: gen0, kind: cowKindVolume}}, fake.deleteCalls)
	require.Equal(t, 2, store.derives)
}

func TestAllocateSnapshotRootfsPreflightRejectsBeforeVolumeAllocation(t *testing.T) {
	fake := &fakeCowVolumeManager{
		sizeBytes: map[string]uint64{
			cowTemplateRootfsName("tpl-old"): 2 << 30,
		},
	}
	l := &local{cowManager: fake}
	refusalErr := ret.Err(errorcode.ErrorCode_PreConditionFailed, "rootfs resize requires a resize-capable cube-shim")
	l.SetRootfsResizePreflight(func(_ context.Context, _ *workflow.CreateContext, needsResize func() bool) error {
		if needsResize() {
			return refusalErr
		}
		return nil
	})

	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb-preflight"},
		ReqInfo:          &cubebox.RunCubeSandboxRequest{},
	}

	// Growing beyond source size must be rejected before creating any volume.
	_, err := l.allocateSnapshotRootfs(context.Background(), opts, "sb-preflight", "tpl-old", 4<<30, noVolumes())
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_PreConditionFailed))
	require.Empty(t, fake.createSnapshotCalls)

	// Equal-size create does not trigger resize refusal and proceeds to clone.
	vol, err := l.allocateSnapshotRootfs(context.Background(), opts, "sb-preflight", "tpl-old", 2<<30, noVolumes())
	require.NoError(t, err)
	require.NotNil(t, vol)
	require.Len(t, fake.createSnapshotCalls, 1)
}
