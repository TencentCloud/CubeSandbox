// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type pauseFailureContainer struct {
	fakeDestroyContainer
}

func (*pauseFailureContainer) Spec(context.Context) (*oci.Spec, error) { return nil, nil }

type pauseFailureTask struct {
	containerd.Task
	metaWork         string
	writeSnapshotDir bool
}

func (p *pauseFailureTask) Update(context.Context, ...containerd.UpdateTaskOpts) error {
	if !p.writeSnapshotDir || p.metaWork == "" {
		return nil
	}
	if err := os.WriteFile(filepath.Join(p.metaWork, "metadata.json"), []byte(`{}`), 0o644); err != nil {
		return err
	}
	snapDir := filepath.Join(p.metaWork, "snapshot")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"config.json", "state.json"} {
		if err := os.WriteFile(filepath.Join(snapDir, name), []byte(`{}`), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func TestPauseFailureCleansPackage(t *testing.T) {
	for _, stage := range []string{"memory-prepare", "memory-validation", "layout-prepare"} {
		t.Run(stage, func(t *testing.T) {
			installCleanupTemplateTestHooks(t)
			origSpec, origLayout, origRootfs := pauseSnapshotSpec, pauseSnapshotLayout, pauseSnapshotRootfs
			origMemory, origPrepare := pauseSnapshotMemory, pausePrepareMetadata
			origCleanup, origCommit, origDeactivate := pauseCleanupObjects, pauseCommitRootfs, pauseDeactivateObjects
			t.Cleanup(func() {
				pauseSnapshotSpec, pauseSnapshotLayout, pauseSnapshotRootfs = origSpec, origLayout, origRootfs
				pauseSnapshotMemory, pausePrepareMetadata = origMemory, origPrepare
				pauseCleanupObjects, pauseCommitRootfs, pauseDeactivateObjects = origCleanup, origCommit, origDeactivate
			})
			id := "snap-failure-" + stage
			home := filepath.Join(t.TempDir(), id)
			tmpHome := home + ".tmp"
			layout := snapshotWorkLayout{
				Backend: cow.BackendXFS, Kind: storage.SnapshotKindPause, SnapshotID: id,
				Home: home, TmpHome: tmpHome,
				MetaDir:  filepath.Join(home, "metadata"),
				MetaWork: filepath.Join(tmpHome, "metadata"),
			}
			t.Cleanup(func() { storage.DeleteSnapshotCatalogFor(cow.BackendXFS, id) })
			sb := newCubeboxWithStatusForTest("sb-pause-failure", cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
			sb.FirstContainer().Config = &cubebox.ContainerConfig{
				VolumeMounts: []*cubebox.VolumeMounts{{Name: "root", ContainerPath: "/"}},
			}
			prev := "snap-prev000000000000000000000001"
			stampPauseSnapshotID(sb, prev)
			sb.FirstContainer().Container = &pauseFailureContainer{fakeDestroyContainer{task: &pauseFailureTask{
				metaWork:         layout.MetaWork,
				writeSnapshotDir: true,
			}}}
			s := &service{cubeboxMgr: &local{cubeboxManger: &fakeCubeboxAPI{cb: sb}}}
			pauseSnapshotSpec = func(*service, context.Context, string) (*CubeboxSnapshotSpec, error) {
				return &CubeboxSnapshotSpec{Resource: []byte(`{"cpu":1,"memory":128}`)}, nil
			}
			pauseSnapshotLayout = func(string, string, string, string, string) (snapshotWorkLayout, error) { return layout, nil }
			pauseSnapshotRootfs = func(context.Context, string, string, string) (*storage.CowSnapshotObject, error) {
				return &storage.CowSnapshotObject{Name: "live-rootfs", Kind: "volume"}, nil
			}
			pausePrepareMetadata = func(l snapshotWorkLayout, _ context.Context) error {
				if stage == "layout-prepare" {
					return errors.New("injected EROFS")
				}
				return os.MkdirAll(l.MetaWork, 0o755)
			}
			objectsCleaned := false
			pauseCleanupObjects = func(context.Context, *log.CubeWrapperLogEntry, string, *storage.CowSnapshotObject, *storage.CowSnapshotObject) bool {
				objectsCleaned = true
				return true
			}
			pauseSnapshotMemory = func(_ context.Context, _ *log.CubeWrapperLogEntry, _ *cubeboxstore.CubeBox, _, _ string, size uint64, _ string) (*storage.CowSnapshotObject, string, error) {
				if stage == "memory-prepare" {
					return nil, "", errors.New("injected ENOSPC")
				}
				object := &storage.CowSnapshotObject{Name: "tpl-" + id + "-memory", Kind: "volume", DevPath: "/dev/fake-memory", SizeBytes: size}
				if stage == "memory-validation" {
					object.DevPath = ""
				}
				return object, "full", nil
			}
			pauseCommitRootfs = func(context.Context, string, *storage.CowSnapshotObject, string) (*storage.CowSnapshotObject, error) {
				return &storage.CowSnapshotObject{Name: "tpl-" + id + "-rootfs", Kind: "snapshot"}, nil
			}
			pauseDeactivateObjects = func(context.Context, *log.CubeWrapperLogEntry, string, *storage.CowSnapshotObject, *storage.CowSnapshotObject) error {
				return nil
			}
			getLocalSnapshotForFn = storage.GetLocalSnapshotFor
			listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return nil }
			cleanupIsCowBackend = func() bool { return true }
			localCleaned := false
			cleanupObjectsFor = func(_ context.Context, _ string, _ []storage.CowObjectRef) error {
				return nil
			}
			cleanupTemplateLocalDataFn = func(context.Context, string, string) error {
				localCleaned = true
				return os.RemoveAll(home)
			}
			rsp, err := s.updateWithPauseCow(context.Background(), &cubebox.UpdateCubeSandboxRequest{
				SandboxID: sb.ID, RequestID: "pause-failure",
				Annotations: map[string]string{
					constants.MasterAnnotationPauseSnapshotID: id,
					constants.MasterAnnotationStorageBackend:  cow.BackendXFS,
				},
			}, sb)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Unknown, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())

			if stage == "memory-validation" {
				require.True(t, objectsCleaned, "pause failure must sweep package objects")
			}
			require.True(t, localCleaned)
			require.NoDirExists(t, home)
			require.NoDirExists(t, tmpHome)
			_, err = storage.GetLocalSnapshotFor(context.Background(), cow.BackendXFS, id)
			require.ErrorIs(t, err, storage.ErrSnapshotCatalogNotFound)

			// The guest was never frozen: the sandbox is as it was, and Master
			// is told that the pause can be tried again.
			require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtPauseRolledBack]))
			require.Equal(t, prev, stampedPauseSnapshotID(sb))
			require.Empty(t, abortedPauseSnapshotID(sb))
			st := sb.GetStatus().Get()
			require.False(t, st.Unknown)
			require.NotEqual(t, pauseFailedReason, st.Reason)
		})
	}
}

func TestPauseFailureBeforeFreezeIsRetryable(t *testing.T) {
	const (
		prev    = "snap-prev000000000000000000000001"
		attempt = "snap-early0000000000000000000001"
	)
	for _, tc := range []struct {
		stage                    string
		msg                      string
		objectsLeft, catalogLeft bool // a cleanup of the attempt fails
		noPrev                   bool // the sandbox has no earlier pause snapshot
	}{
		{stage: "snapshot-id", msg: "snap- prefix"},
		{stage: "backend", msg: "unsupported cow backend"},
		{stage: "target", msg: "is not running"},
		{stage: "spec", msg: "failed to get cubebox spec"},
		{stage: "resource-parse", msg: "failed to parse resource spec"},
		{stage: "resource-invalid", msg: "invalid resource spec"},
		{stage: "layout-path", msg: "invalid pause snapshot path"},
		{stage: "rootfs", msg: "failed to resolve sandbox rootfs"},
		{stage: "memory-exists", msg: "pause memory object already exists"},
		{stage: "memory-prepare", msg: "failed to prepare pause memory artifact", catalogLeft: true},
		{stage: "memory-validation", msg: "empty dev path", objectsLeft: true},
		{stage: "memory-validation", msg: "empty dev path", catalogLeft: true},
		{stage: "layout-prepare", msg: "failed to create pause snapshot dir", objectsLeft: true},
		{stage: "memory-prepare", msg: "failed to prepare pause memory artifact", noPrev: true},
		{stage: "memory-prepare", msg: "failed to prepare pause memory artifact", noPrev: true, catalogLeft: true},
	} {
		name := tc.stage
		if tc.objectsLeft {
			name += "-objects-left"
		}
		if tc.catalogLeft {
			name += "-catalog-left"
		}
		if tc.noPrev {
			name += "-no-prev"
		}
		t.Run(name, func(t *testing.T) {
			installCleanupTemplateTestHooks(t)
			origSpec, origLayout, origRootfs := pauseSnapshotSpec, pauseSnapshotLayout, pauseSnapshotRootfs
			origMemory, origPrepare, origCleanup := pauseSnapshotMemory, pausePrepareMetadata, pauseCleanupObjects
			t.Cleanup(func() {
				pauseSnapshotSpec, pauseSnapshotLayout, pauseSnapshotRootfs = origSpec, origLayout, origRootfs
				pauseSnapshotMemory, pausePrepareMetadata, pauseCleanupObjects = origMemory, origPrepare, origCleanup
			})
			t.Cleanup(func() { storage.DeleteSnapshotCatalogFor(cow.BackendXFS, attempt) })

			status := cubeboxstore.Status{StartedAt: time.Now().UnixNano()}
			if tc.stage == "target" {
				status = cubeboxstore.Status{} // not running
			}
			sb := newCubeboxWithStatusForTest("sb-pause-early", status)
			sb.FirstContainer().Config = &cubebox.ContainerConfig{
				VolumeMounts: []*cubebox.VolumeMounts{{Name: "root", ContainerPath: "/"}},
			}
			sb.FirstContainer().Container = &pauseFailureContainer{fakeDestroyContainer{task: &pauseFailureTask{}}}
			if !tc.noPrev {
				stampPauseSnapshotID(sb, prev)
			}
			api := &fakeCubeboxAPI{cb: sb}
			s := &service{cubeboxMgr: &local{cubeboxManger: api}}

			home := filepath.Join(t.TempDir(), attempt)
			pauseSnapshotSpec = func(*service, context.Context, string) (*CubeboxSnapshotSpec, error) {
				switch tc.stage {
				case "spec":
					return nil, errors.New("injected spec failure")
				case "resource-parse":
					return &CubeboxSnapshotSpec{Resource: []byte(`{`)}, nil
				case "resource-invalid":
					return &CubeboxSnapshotSpec{Resource: []byte(`{"cpu":0,"memory":128}`)}, nil
				}
				return &CubeboxSnapshotSpec{Resource: []byte(`{"cpu":1,"memory":128}`)}, nil
			}
			pauseSnapshotLayout = func(string, string, string, string, string) (snapshotWorkLayout, error) {
				if tc.stage == "layout-path" {
					return snapshotWorkLayout{}, errors.New("injected path failure")
				}
				return snapshotWorkLayout{
					Backend: cow.BackendXFS, Kind: storage.SnapshotKindPause, SnapshotID: attempt,
					Home: home, TmpHome: home + ".tmp",
					MetaDir:  filepath.Join(home, "metadata"),
					MetaWork: filepath.Join(home+".tmp", "metadata"),
				}, nil
			}
			pauseSnapshotRootfs = func(context.Context, string, string, string) (*storage.CowSnapshotObject, error) {
				if tc.stage == "rootfs" {
					return nil, errors.New("injected rootfs failure")
				}
				return &storage.CowSnapshotObject{Name: "live-rootfs", Kind: "volume"}, nil
			}
			pausePrepareMetadata = func(l snapshotWorkLayout, _ context.Context) error {
				if tc.stage == "layout-prepare" {
					return errors.New("injected EROFS")
				}
				return os.MkdirAll(l.MetaWork, 0o755)
			}
			pauseCleanupObjects = func(context.Context, *log.CubeWrapperLogEntry, string, *storage.CowSnapshotObject, *storage.CowSnapshotObject) bool {
				return !tc.objectsLeft
			}
			pauseSnapshotMemory = func(_ context.Context, _ *log.CubeWrapperLogEntry, _ *cubeboxstore.CubeBox, _, _ string, size uint64, _ string) (*storage.CowSnapshotObject, string, error) {
				switch tc.stage {
				case "memory-exists":
					return nil, "", storage.ErrCowObjectAlreadyExists
				case "memory-prepare":
					return nil, "", errors.New("injected ENOSPC")
				}
				object := &storage.CowSnapshotObject{Name: "tpl-" + attempt + "-memory", Kind: "volume", DevPath: "/dev/fake-memory", SizeBytes: size}
				if tc.stage == "memory-validation" {
					object.DevPath = ""
				}
				return object, "full", nil
			}
			getLocalSnapshotForFn = storage.GetLocalSnapshotFor
			listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return nil }
			cleanupIsCowBackend = func() bool { return true }
			cleanupTemplateLocalDataFn = func(context.Context, string, string) error {
				if tc.catalogLeft {
					return errors.New("injected cleanup failure")
				}
				return os.RemoveAll(home)
			}

			ann := map[string]string{
				constants.MasterAnnotationPauseSnapshotID: attempt,
				constants.MasterAnnotationStorageBackend:  cow.BackendXFS,
			}
			switch tc.stage {
			case "snapshot-id":
				ann[constants.MasterAnnotationPauseSnapshotID] = "not-a-snap-id"
			case "backend":
				ann[constants.MasterAnnotationStorageBackend] = "tape"
			}
			rsp, err := s.updateWithPauseCow(context.Background(), &cubebox.UpdateCubeSandboxRequest{
				SandboxID: sb.ID, RequestID: "pause-early", Annotations: ann,
			}, sb)
			require.NoError(t, err)
			require.NotEqual(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
			require.Contains(t, rsp.GetRet().GetRetMsg(), tc.msg)

			// The sandbox is as it was, and Master is told that the pause can
			// be tried again.
			require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtPauseRolledBack]))
			wantStamp := prev
			if tc.noPrev {
				wantStamp = "" // rolled back to no stamp
			}
			require.Equal(t, wantStamp, stampedPauseSnapshotID(sb))
			wantAborted, wantSyncs := "", []string{sb.ID, sb.ID} // the stamp, then its rollback
			if tc.stage == "memory-exists" || tc.objectsLeft || tc.catalogLeft {
				wantAborted = attempt // kept for Destroy GC
			}
			if tc.stage == "snapshot-id" || tc.stage == "backend" {
				wantSyncs = nil // nothing was stamped
			}
			require.Equal(t, wantAborted, abortedPauseSnapshotID(sb))
			require.Equal(t, wantSyncs, api.syncIDs)
			st := sb.GetStatus().Get()
			require.False(t, st.Unknown)
			require.NotEqual(t, pauseFailedReason, st.Reason)
			require.Zero(t, st.PausingAt)
		})
	}
}
