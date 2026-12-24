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
	for _, stage := range []string{"memory-prepare", "memory-validation"} {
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
			pausePrepareMetadata = func(l snapshotWorkLayout, _ context.Context) error { return os.MkdirAll(l.MetaWork, 0o755) }
			objectsCleaned := false
			pauseCleanupObjects = func(context.Context, *log.CubeWrapperLogEntry, string, *storage.CowSnapshotObject, *storage.CowSnapshotObject) bool {
				objectsCleaned = true
				return true
			}
			pauseSnapshotMemory = func(_ context.Context, _ *log.CubeWrapperLogEntry, _ *cubeboxstore.CubeBox, _, _ string, size uint64, _ string, _ bool) (*storage.CowSnapshotObject, pauseMemoryCapture, error) {
				if stage == "memory-prepare" {
					return nil, pauseMemoryCapture{}, errors.New("injected ENOSPC")
				}
				object := &storage.CowSnapshotObject{Name: "tpl-" + id + "-memory", Kind: "volume", DevPath: "/dev/fake-memory", SizeBytes: size}
				if stage == "memory-validation" {
					object.DevPath = ""
				}
				return object, pauseMemoryCapture{snapshotType: snapshotTypeFull}, nil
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
		})
	}
}
