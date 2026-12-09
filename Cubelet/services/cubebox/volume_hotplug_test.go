// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestHotplugBindingConcurrentOriginalRequestRead(t *testing.T) {
	sb := newCubeboxWithStatusForTest("sb-hotplug-race", cubeboxstore.Status{StartedAt: 1})
	initial := resumeReplaceRequest(sb.ID)
	sb.FirstContainer().Config = initial.Containers[0]
	require.NoError(t, sb.SetOriginalRequest(initial))
	stop, done, ready := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(ready)
		for {
			select {
			case <-stop:
				return
			default:
				if _, err := sb.CopyOriginalRequest(); err != nil {
					t.Errorf("read original request during hotplug: %v", err)
					return
				}
			}
		}
	}()
	defer func() { close(stop); <-done }()
	<-ready
	for i := 0; i < 32; i++ {
		payload := hotplugVolumePayload{VolumeID: fmt.Sprintf("data-%d", i), ContainerPath: fmt.Sprintf("/data/%d", i), Driver: "cos"}
		changed, err := mergeHotplugBinding(sb, payload)
		require.NoError(t, err)
		require.True(t, changed)
		require.NoError(t, hotplugBindingConflict(sb, payload))
		changed, err = mergeHotplugBinding(sb, payload)
		require.NoError(t, err)
		require.False(t, changed)
	}
	latest, err := sb.CopyOriginalRequest()
	require.NoError(t, err)
	require.Len(t, latest.GetVolumes(), 32)
	require.Len(t, requestMounts(latest), 32)
}

func TestHotplugBindingConcurrentSnapshots(t *testing.T) {
	sb := newCubeboxWithStatusForTest("sb-hotplug-snapshot", cubeboxstore.Status{StartedAt: 1})
	initial := resumeReplaceRequest(sb.ID)
	ctr := sb.FirstContainer()
	ctr.Config = initial.Containers[0]
	config := ctr.Config
	sb.AddAnnotations(map[string]string{"unrelated": "kept"})
	require.NoError(t, sb.SetOriginalRequest(initial))
	db, err := utils.NewCubeStoreExt(t.TempDir(), "hotplug.db", 1, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := cubeboxstore.NewStore(db)
	store.Add(sb)
	require.NoError(t, store.Sync(sb.ID))

	checkSnapshot := func(snapshot *cubeboxstore.CubeBox) {
		t.Helper()
		original, err := snapshot.CopyOriginalRequest()
		require.NoError(t, err)
		require.NotNil(t, original)
		mounts := snapshot.FirstContainer().Config.GetVolumeMounts()
		require.Len(t, mounts, len(snapshot.Volumes))
		require.Len(t, original.GetVolumes(), len(snapshot.Volumes))
		require.Len(t, requestMounts(original), len(mounts))
		for i, volume := range snapshot.Volumes {
			require.True(t, proto.Equal(volume, original.Volumes[i]))
			require.True(t, proto.Equal(mounts[i], requestMounts(original)[i]))
			require.Equal(t, volume.GetName(), mounts[i].GetName())
		}
		for _, key := range []string{cubebox.AnnotationPluginVolumeSources, annotationPluginVolumeMounts} {
			require.Equal(t, original.GetAnnotations()[key], snapshot.Annotations[key])
		}
		sources, err := decodePluginSources(snapshot.Annotations)
		require.NoError(t, err)
		require.Len(t, sources, len(snapshot.Volumes))
		bindings, err := decodePluginMounts(snapshot.Annotations)
		require.NoError(t, err)
		require.Len(t, bindings, len(mounts))
		require.Equal(t, "kept", snapshot.Annotations["unrelated"])
	}

	var attachErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 32; i++ {
			payload := hotplugVolumePayload{
				VolumeID: fmt.Sprintf("data-%d", i), ContainerPath: fmt.Sprintf("/data/%d", i),
				Driver: "cos", PrivateData: "snapshot-secret", ReadOnly: i%2 == 0,
			}
			if _, attachErr = mergeHotplugBinding(sb, payload); attachErr != nil {
				return
			}
			if _, attachErr = mergeHotplugBinding(sb, payload); attachErr != nil {
				return
			}
		}
	}()
	defer func() {
		<-done
		require.NoError(t, attachErr)
	}()

	for i := 0; i < 32; i++ {
		require.NoError(t, store.Sync(sb.ID))
		raw, err := db.Get(cubeboxstore.DBBucketSandbox, sb.ID)
		require.NoError(t, err)
		var saved cubeboxstore.CubeBox
		require.NoError(t, json.Unmarshal(raw, &saved))
		checkSnapshot(&saved)
		checkSnapshot(sb.DeepCopy())
		original, err := sb.CopyOriginalRequest()
		require.NoError(t, err)
		require.Len(t, requestMounts(original), len(original.GetVolumes()))
		logged := sb.RedactForLog()
		raw, err = json.Marshal(logged)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "snapshot-secret")
		require.Empty(t, logged.OriginalRequest)
		require.Equal(t, "1", ctr.Config.GetResources().GetCpu())
		require.Same(t, config, ctr.Config)
	}
}

func TestHotplugBindingRejectsInvalidOriginalRequestBeforePublishing(t *testing.T) {
	for _, name := range []string{"corrupt", "conflicting"} {
		t.Run(name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb-hotplug-invalid", cubeboxstore.Status{StartedAt: 1})
			initial := resumeReplaceRequest(sb.ID)
			sb.FirstContainer().Config = initial.Containers[0]
			sb.AddAnnotations(map[string]string{"unrelated": "kept"})
			payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos"}
			if name == "corrupt" {
				sb.OriginalRequest = []byte{0xff}
			} else {
				initial.Volumes = []*cubebox.Volume{{Name: "data"}}
				initial.Containers[0].VolumeMounts = []*cubebox.VolumeMounts{{Name: "data", ContainerPath: "/elsewhere"}}
				require.NoError(t, sb.SetOriginalRequest(initial))
				sb.FirstContainer().Config = resumeReplaceRequest(sb.ID).Containers[0]
			}
			before := append([]byte(nil), sb.OriginalRequest...)
			changed, err := mergeHotplugBinding(sb, payload)
			require.Error(t, err)
			require.False(t, changed)
			require.Equal(t, before, sb.OriginalRequest)
			require.Empty(t, sb.Volumes)
			require.Empty(t, sb.FirstContainer().Config.GetVolumeMounts())
			require.Equal(t, map[string]string{"unrelated": "kept"}, sb.Annotations)
		})
	}
}

func TestApplyVolumeBindingRecordsColdStart(t *testing.T) {
	var volumes []*cubebox.Volume
	var mounts []*cubebox.VolumeMounts
	annotations := map[string]string{}
	payload := hotplugVolumePayload{
		VolumeID:      "data",
		ContainerPath: "/data/vol",
		Driver:        "cos",
		PrivateData:   "secret",
	}
	changed, err := applyVolumeBinding(&volumes, &mounts, &annotations, payload)
	require.NoError(t, err)
	require.True(t, changed)
	complete, err := describeVolumeBinding(volumes, mounts, annotations, payload)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, "data", volumes[0].GetName())
	require.Equal(t, "/data/vol", mounts[0].GetContainerPath())
	require.Contains(t, annotations[cubebox.AnnotationPluginVolumeSources], `"driver":"cos"`)
	require.NotContains(t, annotations, "cube.virtiofs")

	changed, err = applyVolumeBinding(&volumes, &mounts, &annotations, payload)
	require.NoError(t, err)
	require.False(t, changed)
	require.Len(t, volumes, 1)
	require.Len(t, mounts, 1)

	conflict := payload
	conflict.ContainerPath = "/elsewhere"
	_, err = applyVolumeBinding(&volumes, &mounts, &annotations, conflict)
	require.Error(t, err)
	conflict = payload
	conflict.ReadOnly = true
	_, err = applyVolumeBinding(&volumes, &mounts, &annotations, conflict)
	require.Error(t, err)
}

func TestShimHotplugFailureKeepsTheShimCode(t *testing.T) {
	code, msg := shimHotplugFailure(fmt.Errorf("rpc error: %s: shared_dir is empty", capability.ErrCodeHotplugInvalidArgument))
	require.Equal(t, errorcode.ErrorCode_InvalidParamFormat, code)
	require.Contains(t, msg, capability.ErrCodeHotplugInvalidArgument)

	code, msg = shimHotplugFailure(fmt.Errorf("%s: sandbox not running", capability.ErrCodeHotplugNotRunning))
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, code)
	require.Contains(t, msg, "sandbox not running")

	code, _ = shimHotplugFailure(fmt.Errorf("%s: tag already shares", capability.ErrCodeHotplugConflict))
	require.Equal(t, errorcode.ErrorCode_Conflict, code)

	code, msg = shimHotplugFailure(fmt.Errorf("%s: agent mount virtiofs vol failed: busy", capability.ErrCodeHotplugMountFailed))
	require.Equal(t, errorcode.ErrorCode_GrpcError, code)
	require.Contains(t, msg, capability.ErrCodeHotplugMountFailed)

	code, _ = shimHotplugFailure(fmt.Errorf("dial unix /run/vc/vm/sb/shim-ext.sock: connection refused"))
	require.Equal(t, errorcode.ErrorCode_GrpcError, code)
}

func TestParseHotplugVolumePayload(t *testing.T) {
	payload, err := parseHotplugVolumePayload(map[string]string{
		cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"data","containerPath":"/data/vol","driver":"cos","privateData":"secret"}`,
	})
	require.NoError(t, err)
	require.Equal(t, "data", payload.VolumeID)
	require.Equal(t, "/data/vol", payload.ContainerPath)
	require.Equal(t, "cos", payload.Driver)

	_, err = parseHotplugVolumePayload(map[string]string{
		cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"a/b","containerPath":"/data","driver":"cos"}`,
	})
	require.Error(t, err)
	_, err = parseHotplugVolumePayload(nil)
	require.Error(t, err)
}

func newHotplugStatusTestSandbox(id, ns, volID, path string, readOnly bool) *cubeboxstore.CubeBox {
	sb := &cubeboxstore.CubeBox{
		Metadata:      cubeboxstore.Metadata{ID: id, SandboxID: id},
		Namespace:     ns,
		ContainersMap: &cubeboxstore.ContainersMap{},
	}
	ctr := &cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{
			ID:     id + "-ctr",
			Config: &cubebox.ContainerConfig{},
		},
	}
	if volID != "" {
		sb.Volumes = []*cubebox.Volume{{Name: volID, VolumeSource: &cubebox.VolumeSource{}}}
		ctr.Config.VolumeMounts = []*cubebox.VolumeMounts{{Name: volID, ContainerPath: path, Readonly: readOnly}}
	}
	sb.ContainersMap.AddContainer(ctr)
	return sb
}

func TestAttachVolumeStatusValidationAndRefEvents(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "rc.db"), 0600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	rcStore, err := refcount.New(db)
	require.NoError(t, err)
	prevStore := volume.Global().RefCountStore()
	volume.SetRefCountStore(rcStore)
	t.Cleanup(func() { volume.SetRefCountStore(prevStore) })

	prevAttached := hotplugPluginVolumeAttached
	t.Cleanup(func() { hotplugPluginVolumeAttached = prevAttached })

	storageAttached := true
	hotplugPluginVolumeAttached = func(context.Context, string, string) (bool, error) {
		return storageAttached, nil
	}

	_, err = rcStore.Acquire("default", "data", "sb-1", "s3")
	require.NoError(t, err)

	sb := newHotplugStatusTestSandbox("sb-1", "default", "data", "/data", false)
	api := &fakeCubeboxAPI{cb: sb}
	svc := &service{
		cubeboxMgr:            &local{cubeboxManger: api},
		engine:                &workflow.Engine{},
		sandboxLifecycleLocks: utils.NewResourceLocks(),
	}

	makeReq := func(reqID, action, path string, readOnly bool) *cubebox.UpdateCubeSandboxRequest {
		raw, mErr := json.Marshal(hotplugVolumePayload{
			VolumeID:      "data",
			ContainerPath: path,
			ReadOnly:      readOnly,
			Driver:        "s3",
		})
		require.NoError(t, mErr)
		return &cubebox.UpdateCubeSandboxRequest{
			RequestID: reqID,
			SandboxID: "sb-1",
			Annotations: map[string]string{
				constants.MasterAnnotationsUpdateAction: action,
				cubebox.AnnotationRuntimeVolumeHotplug:  string(raw),
			},
		}
	}

	// 1. Matched binding + storageAttached claims ReportPending and emits referenced=1.
	rsp := &cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
	rsp, err = svc.attachVolumeStatus(context.Background(), makeReq("req-1", constants.UpdateActionAttachVolumeStatus, "/data", false), sb, rsp)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	require.Equal(t, cubebox.VolumeAttachStatusAttached, string(rsp.ExtInfo[cubebox.ExtVolumeAttachStatus]))
	require.JSONEq(t, `[{"volume_id":"data","referenced":1}]`, string(rsp.ExtInfo[constants.CubeExtVolumeRefEvents]))

	// 2. Same RequestID replays referenced=1; a new RequestID emits no ref event.
	rsp = &cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
	rsp, err = svc.attachVolumeStatus(context.Background(), makeReq("req-1", constants.UpdateActionAttachVolumeStatus, "/data", false), sb, rsp)
	require.NoError(t, err)
	require.Equal(t, cubebox.VolumeAttachStatusAttached, string(rsp.ExtInfo[cubebox.ExtVolumeAttachStatus]))
	require.JSONEq(t, `[{"volume_id":"data","referenced":1}]`, string(rsp.ExtInfo[constants.CubeExtVolumeRefEvents]))

	rsp = &cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
	rsp, err = svc.attachVolumeStatus(context.Background(), makeReq("req-2", constants.UpdateActionAttachVolumeStatus, "/data", false), sb, rsp)
	require.NoError(t, err)
	require.Equal(t, cubebox.VolumeAttachStatusAttached, string(rsp.ExtInfo[cubebox.ExtVolumeAttachStatus]))
	require.Empty(t, rsp.ExtInfo[constants.CubeExtVolumeRefEvents])

	// 3. Save failure must not claim attached.
	api.saveErr = errors.New("disk full")
	rsp = &cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
	rsp, err = svc.attachVolumeStatus(context.Background(), makeReq("req-2", constants.UpdateActionAttachVolumeStatus, "/data", false), sb, rsp)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rsp.Ret.RetCode)
	require.Empty(t, rsp.ExtInfo[cubebox.ExtVolumeAttachStatus])
	api.saveErr = nil

	// 4. Mismatched containerPath or readOnly returns absent.
	for _, tc := range []struct {
		path string
		ro   bool
	}{{"/other", false}, {"/data", true}} {
		rsp = &cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
		rsp, err = svc.attachVolumeStatus(context.Background(), makeReq("req-3", constants.UpdateActionAttachVolumeStatus, tc.path, tc.ro), sb, rsp)
		require.NoError(t, err)
		require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
		require.Equal(t, cubebox.VolumeAttachStatusAbsent, string(rsp.ExtInfo[cubebox.ExtVolumeAttachStatus]))
	}

	// 5. StorageInfo without sandbox binding is an incomplete attach (error, not attached/absent).
	unmounted := newHotplugStatusTestSandbox("sb-1", "default", "", "", false)
	rsp = &cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
	rsp, err = svc.attachVolumeStatus(context.Background(), makeReq("req-4", constants.UpdateActionAttachVolumeStatus, "/data", false), unmounted, rsp)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rsp.Ret.RetCode)
	require.Empty(t, rsp.ExtInfo[cubebox.ExtVolumeAttachStatus])

	// 6. Gone sandbox via Update: status probe returns absent; attach marks NotStarted.
	storageAttached = false
	api.getErr = utils.ErrorKeyNotFound
	rsp, err = svc.Update(context.Background(), makeReq("req-5", constants.UpdateActionAttachVolumeStatus, "/data", false))
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	require.Equal(t, cubebox.VolumeAttachStatusAbsent, string(rsp.ExtInfo[cubebox.ExtVolumeAttachStatus]))

	rsp, err = svc.Update(context.Background(), makeReq("req-6", constants.UpdateActionAttachVolume, "/data", false))
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_InvalidParamFormat, rsp.Ret.RetCode)
	require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtVolumeAttachNotStarted]))
}

func TestRedactUpdateRequestOmitsPrivateData(t *testing.T) {
	req := &cubebox.UpdateCubeSandboxRequest{
		SandboxID: "sb-1",
		Annotations: map[string]string{
			cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"data","containerPath":"/data/vol","driver":"s3","privateData":"secret-hp"}`,
			cubebox.AnnotationPluginVolumeSources:  `[{"name":"data","driver":"s3","private_data":"secret-pd"}]`,
		},
	}

	got := redactUpdateRequest(req)
	require.NotContains(t, got, "secret-hp")
	require.NotContains(t, got, "secret-pd")
	require.NotContains(t, got, "privateData")
	require.NotContains(t, got, "private_data")
	require.Contains(t, got, `\"driver\":\"s3\"`)
	require.Contains(t, req.Annotations[cubebox.AnnotationRuntimeVolumeHotplug], "secret-hp")
	require.Contains(t, req.Annotations[cubebox.AnnotationPluginVolumeSources], "secret-pd")
}
