// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/runtime"
	v2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networktypes "github.com/tencentcloud/CubeSandbox/Cubelet/network/types"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	volumeplugin "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"google.golang.org/protobuf/proto"
)

func TestBuildPauseSandboxSpecStampsRestoreVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
	}{
		{name: "no annotations"},
		{name: "legacy version", version: "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &cubeboxstore.CubeBox{}
			if tc.version != "" {
				sb.Annotations = map[string]string{constants.MasterAnnotationAppSnapshotVersion: tc.version}
			}

			packed := buildPauseSandboxSpec(sb, "req-pause")
			require.Equal(t, constants.AppSnapshotVersionV2, packed.GetAnnotations()[constants.MasterAnnotationAppSnapshotVersion])
			require.Equal(t, tc.version, sb.Annotations[constants.MasterAnnotationAppSnapshotVersion])
		})
	}
}

func TestExpandPausePackageSelectsCurrentRestoreFormat(t *testing.T) {
	for _, tc := range []struct {
		backend string
		version string
	}{
		{cow.BackendXFS, ""},
		{cow.BackendXFS, "v1"},
		{cow.BackendXFS, "v2"},
		{cow.BackendJFS, ""},
		{cow.BackendJFS, "v1"},
		{cow.BackendJFS, "v2"},
	} {
		backend, version := tc.backend, tc.version
		t.Run(backend+"/packed version "+version, func(t *testing.T) {
			entry := &storage.SnapshotCatalogEntry{
				SnapshotID:   "snap-pause-format-" + version,
				SnapshotPath: t.TempDir(),
				Kind:         storage.CatalogKindPauseSnapshot,
			}
			require.NoError(t, storage.WriteSnapshotCatalogFor(backend, entry))
			t.Cleanup(func() { storage.DeleteSnapshotCatalogFor(backend, entry.SnapshotID) })
			packed := &cubebox.RunCubeSandboxRequest{
				InstanceType: cubebox.InstanceType_cubebox.String(),
				Annotations: map[string]string{
					cubebox.AnnotationPluginVolumeSources: `[{"name":"dataset","driver":"test-driver","private_data":"packed-source"}]`,
				},
				Volumes: []*cubebox.Volume{{Name: "dataset", VolumeSource: &cubebox.VolumeSource{
					PluginVolume: &volumeplugin.PluginVolumeSource{Driver: "test-driver"},
				}}},
				Containers: []*cubebox.ContainerConfig{{Name: "main", Resources: &cubebox.Resource{Cpu: "1", Mem: "512Mi"},
					VolumeMounts: []*cubebox.VolumeMounts{{Name: "dataset", ContainerPath: "/data", Readonly: true}}}},
			}
			if version != "" {
				packed.Annotations[constants.MasterAnnotationAppSnapshotVersion] = version
			}
			require.NoError(t, writePauseSandboxSpec(entry.MetaDir, packed))
			specPath := filepath.Join(entry.MetaDir, pauseSandboxSpecFileName)
			before, err := os.ReadFile(specPath)
			require.NoError(t, err)
			const freshSources = `[{"name":"dataset","driver":"test-driver","private_data":"fresh-source"}]`
			req := &cubebox.RunCubeSandboxRequest{RequestID: "resume-format", Annotations: map[string]string{
				constants.MasterAnnotationPauseSnapshotID:  entry.SnapshotID,
				constants.MasterAnnotationDesiredSandboxID: "sandbox-format",
				constants.MasterAnnotationStorageBackend:   backend,
				cubebox.AnnotationPluginVolumeSources:      freshSources,
			}}
			require.NoError(t, expandPauseSnapshotPackage(req))
			flow := &workflow.CreateContext{ReqInfo: req}
			require.True(t, flow.IsCubeboxV2(), "a validated CoW pause package must use the catalog-aware restore path")
			require.True(t, flow.IsPauseResume())
			require.True(t, flow.WantsSnapshotRestore())
			snapshotID, ok := flow.GetSnapshotTemplateID()
			require.True(t, ok)
			require.Equal(t, entry.SnapshotID, snapshotID)
			require.Equal(t, "resume-format", req.GetRequestID())
			require.Equal(t, "sandbox-format", resumeFromPauseSandboxID(req))
			require.Equal(t, backend, req.GetBackend())
			require.Equal(t, freshSources, req.GetAnnotations()[cubebox.AnnotationPluginVolumeSources])
			require.Len(t, req.Volumes, 1)
			require.Equal(t, "dataset", req.Volumes[0].Name)
			require.Equal(t, packed.Containers[0].VolumeMounts, req.Containers[0].VolumeMounts)
			after, err := os.ReadFile(specPath)
			require.NoError(t, err)
			require.Equal(t, before, after, "normalizing the internal request must not rewrite the captured package")
		})
	}
}

func TestExpandPausePackageRejectsInvalidPackageWithoutMutation(t *testing.T) {
	for _, failure := range []string{"missing catalog", "wrong kind", "missing spec", "invalid spec", "empty containers"} {
		t.Run(failure, func(t *testing.T) {
			snapshotID := "snap-pause-invalid-" + strings.ReplaceAll(failure, " ", "-")
			if failure != "missing catalog" {
				entry := &storage.SnapshotCatalogEntry{SnapshotID: snapshotID, Kind: storage.CatalogKindPauseSnapshot}
				if failure == "wrong kind" {
					entry.Kind = storage.CatalogKindRuntimeSnapshot
				}
				seedCatalogForTest(t, entry)
				if failure != "missing spec" {
					body := []byte(`{"containers":[{"name":"main"}]}`)
					if failure == "invalid spec" {
						body = []byte(`{invalid`)
					} else if failure == "empty containers" {
						body = []byte(`{}`)
					}
					require.NoError(t, os.WriteFile(filepath.Join(entry.MetaDir, pauseSandboxSpecFileName), body, 0o644))
				}
			}
			req := &cubebox.RunCubeSandboxRequest{RequestID: "resume-invalid", Annotations: map[string]string{
				constants.MasterAnnotationPauseSnapshotID: snapshotID,
				constants.MasterAnnotationStorageBackend:  cow.BackendXFS,
			}}
			before := proto.Clone(req)
			require.Error(t, expandPauseSnapshotPackage(req))
			require.True(t, proto.Equal(before, req), "failed expansion changed the thin request")
		})
	}
}

func TestExpandPausePackageLeavesOrdinaryCreateUnchanged(t *testing.T) {
	req := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{constants.MasterAnnotationAppSnapshotVersion: "v1"}}
	before := proto.Clone(req)
	require.NoError(t, expandPauseSnapshotPackage(req))
	require.True(t, proto.Equal(before, req), "ordinary Create must keep its original format")
}

func TestPauseRestoreBindingSelectsCurrentRestoreFormat(t *testing.T) {
	for _, version := range []string{"", "v1", "v2"} {
		t.Run("packed version "+version, func(t *testing.T) {
			thin := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{
				constants.MasterAnnotationDesiredSandboxID: "sb-1",
			}}
			packed := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotVersion: version,
			}}
			pauseRestoreBindingFrom(thin, "snap-format", cow.BackendXFS).applyTo(packed)

			flow := &workflow.CreateContext{ReqInfo: packed}
			assert.True(t, flow.IsCubeboxV2())
			assert.Equal(t, "sb-1", packed.Annotations[constants.MasterAnnotationDesiredSandboxID])
			assert.Equal(t, cow.BackendXFS, packed.Annotations[constants.MasterAnnotationStorageBackend])
		})
	}
}

func TestResumeFromPauseSandboxID(t *testing.T) {
	assert.Empty(t, resumeFromPauseSandboxID(nil))
	assert.Empty(t, resumeFromPauseSandboxID(&cubebox.RunCubeSandboxRequest{}))
	assert.Empty(t, resumeFromPauseSandboxID(&cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.MasterAnnotationDesiredSandboxID: "sb-1",
		},
	}))
	assert.Equal(t, "sb-1", resumeFromPauseSandboxID(&cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.MasterAnnotationPauseSnapshotID:  "snap-pause-1",
			constants.MasterAnnotationDesiredSandboxID: "sb-1",
		},
	}))
}

func TestBuildPauseSandboxSpecIncludesNetworkRecreateFields(t *testing.T) {
	allow := false
	sb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID:           "sb-1",
			SandboxID:    "sb-1",
			InstanceType: cubebox.InstanceType_cubebox.String(),
			Annotations:  map[string]string{"k": "v"},
			Labels:       map[string]string{"l": "1"},
		},
		Namespace:      "default",
		NetworkType:    cubebox.NetworkType_tap.String(),
		RuntimeHandler: "cube",
		ExposedPorts:   []int64{8080, 443},
		CubeNetworkConfig: &cubebox.CubeNetworkConfig{
			AllowInternetAccess: &allow,
			AllowOut:            []string{"10.0.0.0/8"},
			DenyOut:             []string{"0.0.0.0/0"},
			Rules: []*cubebox.EgressRule{{
				Name: "deny-evil",
			}},
		},
		FirstContainerName: "c1",
		ContainersMap: &cubeboxstore.ContainersMap{
			ContainerMap: map[string]*cubeboxstore.Container{
				"c1": {
					Metadata: cubeboxstore.Metadata{
						ID:   "c1",
						Name: "main",
						Config: &cubebox.ContainerConfig{
							Id:   "c1",
							Name: "main",
						},
					},
				},
			},
		},
	}

	got := buildPauseSandboxSpec(sb, "req-1")
	require.NotNil(t, got)
	assert.Equal(t, "req-1", got.RequestID)
	assert.Equal(t, cubebox.NetworkType_tap.String(), got.NetworkType)
	assert.Equal(t, "cube", got.RuntimeHandler)
	assert.Equal(t, []int64{8080, 443}, got.ExposedPorts)
	require.NotNil(t, got.CubeNetworkConfig)
	require.NotNil(t, got.CubeNetworkConfig.AllowInternetAccess)
	assert.False(t, *got.CubeNetworkConfig.AllowInternetAccess)
	assert.Equal(t, []string{"10.0.0.0/8"}, got.CubeNetworkConfig.AllowOut)
	assert.Equal(t, []string{"0.0.0.0/0"}, got.CubeNetworkConfig.DenyOut)
	require.Len(t, got.CubeNetworkConfig.Rules, 1)
	assert.Equal(t, "deny-evil", got.CubeNetworkConfig.Rules[0].Name)
	// Packed config must be a clone.
	got.CubeNetworkConfig.AllowOut[0] = "mutated"
	assert.Equal(t, "10.0.0.0/8", sb.CubeNetworkConfig.AllowOut[0])
}

// Expanding a Resume replaces the whole request with the packed spec, which
// knows nothing about where this restore reads its storage from.
func TestPauseRestoreBindingSurvivesPackedSpecSwap(t *testing.T) {
	thin := &cubebox.RunCubeSandboxRequest{
		RequestID: "req-1",
		Backend:   cow.BackendJFS,
		Annotations: map[string]string{
			constants.MasterAnnotationDesiredSandboxID: "sb-1",
		},
	}
	binding := pauseRestoreBindingFrom(thin, "snap-1", cow.BackendJFS)

	packed := &cubebox.RunCubeSandboxRequest{
		Containers: []*cubebox.ContainerConfig{{Id: "c1", Name: "main"}},
		Annotations: map[string]string{
			"kept": "yes",
			constants.MasterAnnotationLaunchMemorySnapshotID: "tpl-T",
		},
	}
	req := &cubebox.RunCubeSandboxRequest{}
	*req = *packed
	binding.applyTo(req)

	assert.Equal(t, "yes", req.Annotations["kept"])
	assert.Equal(t, "req-1", req.RequestID)
	assert.Equal(t, "sb-1", req.Annotations[constants.MasterAnnotationDesiredSandboxID])
	assert.Equal(t, "snap-1", req.Annotations[constants.MasterAnnotationPauseSnapshotID])
	assert.Equal(t, "snap-1", req.Annotations[constants.MasterAnnotationRuntimeSnapshotID])
	assert.Equal(t, cow.BackendJFS, req.Annotations[constants.MasterAnnotationStorageBackend])
	assert.Equal(t, cow.BackendJFS, req.Backend)
	assert.Equal(t, "tpl-T", req.Annotations[constants.MasterAnnotationLaunchMemorySnapshotID])
	assert.NotEmpty(t, req.Annotations[constants.MasterAnnotationRuntimeSnapshotAttachedAt])
}

func TestPauseRestoreRequiresFreshSourcesForAllPluginVolumes(t *testing.T) {
	const sources = cubebox.AnnotationPluginVolumeSources
	packed := &cubebox.RunCubeSandboxRequest{
		Volumes: []*cubebox.Volume{
			{Name: "shared"},
			{Name: "native", VolumeSource: &cubebox.VolumeSource{
				PluginVolume: &volumeplugin.PluginVolumeSource{Driver: "s3"},
			}},
		},
		Annotations: map[string]string{
			sources: `[{"name":"shared","driver":"s3","private_data":"old"}]`,
		},
	}
	volumes, err := pausePackagePluginVolumes(packed)
	require.NoError(t, err)
	require.Len(t, volumes, 2)
	require.Error(t, applyPausePluginVolumes(packed, nil))
	require.Error(t, applyPausePluginVolumes(packed, map[string]string{
		sources: `[{"name":"shared","driver":"s3"},{"name":"other","driver":"s3"}]`,
	}))

	fresh := `[{"name":"shared","driver":"s3","private_data":"current"},{"name":"native","driver":"s3"}]`
	require.NoError(t, applyPausePluginVolumes(packed, map[string]string{sources: fresh}))
	require.Equal(t, fresh, packed.GetAnnotations()[sources])
	require.NoError(t, applyPausePluginVolumes(&cubebox.RunCubeSandboxRequest{}, nil))
}

func TestMergeThinNetworkFieldsOntoPackedPauseSpec(t *testing.T) {
	allow := false
	thin := &cubebox.RunCubeSandboxRequest{
		CubeNetworkConfig: &cubebox.CubeNetworkConfig{
			AllowInternetAccess: &allow,
			DenyOut:             []string{"0.0.0.0/0"},
		},
		NetworkType:    "tap",
		RuntimeHandler: "cube",
		ExposedPorts:   []int64{8080},
	}
	packed := &cubebox.RunCubeSandboxRequest{
		Containers: []*cubebox.ContainerConfig{{Id: "c1", Name: "main"}},
		Annotations: map[string]string{
			"kept": "yes",
		},
	}

	// Simulate expandPauseSnapshotPackage merge logic for legacy packages.
	if packed.GetCubeNetworkConfig() == nil {
		packed.CubeNetworkConfig = thin.CubeNetworkConfig
	}
	if packed.GetNetworkType() == "" {
		packed.NetworkType = thin.NetworkType
	}
	if packed.GetRuntimeHandler() == "" {
		packed.RuntimeHandler = thin.RuntimeHandler
	}
	if len(packed.GetExposedPorts()) == 0 {
		packed.ExposedPorts = append([]int64(nil), thin.ExposedPorts...)
	}

	require.NotNil(t, packed.CubeNetworkConfig)
	assert.Equal(t, []string{"0.0.0.0/0"}, packed.CubeNetworkConfig.DenyOut)
	assert.Equal(t, "tap", packed.NetworkType)
	assert.Equal(t, "cube", packed.RuntimeHandler)
	assert.Equal(t, []int64{8080}, packed.ExposedPorts)
}

// Resume rebuilds a sandbox from the packed spec alone, so a restart policy
// missing from the package silently disarms the restart manager. The CubeBox
// row keeps the policy only in OriginalRequest; the package must copy it.
func TestBuildPauseSandboxSpecPacksRestartPolicy(t *testing.T) {
	sb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID:        "sb-1",
			SandboxID: "sb-1",
		},
	}
	require.NoError(t, sb.SetOriginalRequest(&cubebox.RunCubeSandboxRequest{
		RequestID:     "req-original",
		RestartPolicy: restartpolicy.OnFailure,
		RestartBackoff: &cubebox.RestartBackoffConfig{
			InitialIntervalSecond: 1,
			Multiplier:            1,
			MaxRestarts:           2,
		},
	}))

	got := buildPauseSandboxSpec(sb, "req-pause")
	require.NotNil(t, got)
	assert.Equal(t, restartpolicy.OnFailure, got.GetRestartPolicy())
	require.NotNil(t, got.GetRestartBackoff())
	assert.Equal(t, int32(1), got.GetRestartBackoff().GetInitialIntervalSecond())
	assert.Equal(t, int32(2), got.GetRestartBackoff().GetMaxRestarts())

	// The package is serialized to sandbox_spec.json; both fields must survive
	// that round trip, not just the in-memory struct.
	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	var decoded cubebox.RunCubeSandboxRequest
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, restartpolicy.OnFailure, decoded.GetRestartPolicy())
	require.NotNil(t, decoded.GetRestartBackoff())
	assert.Equal(t, int32(2), decoded.GetRestartBackoff().GetMaxRestarts())
}

// Stop at the first save, after local.Create has built the row but before
// containerd starts the guest.
type restartCaptureStore struct {
	*storeViewCubeboxAPI
	row *cubeboxstore.CubeBox
}

func (s *restartCaptureStore) Save(_ context.Context, row *cubeboxstore.CubeBox, _ ...cubes.UpdateCubeboxOpt) error {
	s.row = row
	return errors.New("stop at first save")
}

func restartCaptureService(t *testing.T) (*service, *restartCaptureStore) {
	t.Helper()
	restoreNumaQueries(t, 0, 1)
	flow := &localCreateFlow{}
	s, view := resumeCreateService(t, nil, nil, flow, 1, 16000, "8Gi")
	s.expandPauseSnapshotPackageFn = nil
	store := &restartCaptureStore{storeViewCubeboxAPI: view}
	flow.l = s.cubeboxMgr
	flow.l.cubeboxManger = store
	flow.l.cbriManager = &stubSharedImageCbriManager{}
	return s, store
}

func captureRestartRow(t *testing.T, req *cubebox.RunCubeSandboxRequest) (*cubeboxstore.CubeBox, *cubebox.RunCubeSandboxRequest) {
	t.Helper()
	s, store := restartCaptureService(t)
	rsp, err := s.Create(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rsp.Ret.RetCode, "%s", rsp.Ret.RetMsg)
	require.Contains(t, rsp.Ret.RetMsg, "stop at first save")
	require.NotNil(t, store.row)
	require.NotContains(t, store.row.Annotations, pauseRestartCountKey)
	original, err := store.row.CopyOriginalRequest()
	require.NoError(t, err)
	require.NotNil(t, original)
	require.NotContains(t, original.Annotations, pauseRestartCountKey)
	return store.row, original
}

func restartCreateRequest(id string) *cubebox.RunCubeSandboxRequest {
	req := resumeReplaceRequest(id)
	req.RestartPolicy = restartpolicy.OnFailure
	req.RestartBackoff = &cubebox.RestartBackoffConfig{MaxRestarts: 1, StableDurationSecond: 1}
	req.Containers[0].Image = &cubeimages.ImageSpec{Image: "rootfs", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}
	return req
}

func TestCreateStripsPauseRestartCount(t *testing.T) {
	req := restartCreateRequest("sb-ordinary")
	req.Annotations[pauseRestartCountKey] = "3"
	row, _ := captureRestartRow(t, req)
	require.Zero(t, row.RestartCount)
}

func restartPauseSpec(t *testing.T, create *cubebox.RunCubeSandboxRequest) *cubebox.RunCubeSandboxRequest {
	t.Helper()
	source := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{RestartCount: 1}}
	source.AddContainer(&cubeboxstore.Container{Metadata: cubeboxstore.Metadata{Config: create.Containers[0]}})
	require.NoError(t, source.SetOriginalRequest(create))
	return buildPauseSandboxSpec(source, "pause")
}

func restartResumeRequest(t *testing.T, id string, spec *cubebox.RunCubeSandboxRequest) *cubebox.RunCubeSandboxRequest {
	t.Helper()
	entry := &storage.SnapshotCatalogEntry{SnapshotID: "snap-" + id, Kind: storage.CatalogKindPauseSnapshot}
	seedCatalogForTest(t, entry)
	require.NoError(t, writePauseSandboxSpec(entry.MetaDir, spec))

	return &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.MasterAnnotationDesiredSandboxID: id,
		constants.MasterAnnotationPauseSnapshotID:  entry.SnapshotID,
		constants.MasterAnnotationStorageBackend:   cow.BackendXFS,
	}}
}

func restartProbe(t *testing.T, probedAt *atomic.Int64) (net.IP, *cubebox.Probe) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probedAt.Store(time.Now().UnixNano())
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().(*net.TCPAddr)
	return addr.IP, &cubebox.Probe{
		TimeoutMs:    5000,
		ProbeHandler: &cubebox.ProbeHandler{HttpGet: &cubebox.HTTPGetAction{Port: int32(addr.Port)}},
	}
}

func TestCrossNodeResumeKeepsRestartCount(t *testing.T) {
	const id = "sb-restart-count"
	create := restartCreateRequest(id)
	req := restartResumeRequest(t, id, restartPauseSpec(t, create))
	target, original := captureRestartRow(t, req)
	require.Equal(t, int32(1), target.RestartCount)
	require.Equal(t, restartpolicy.StateRunning, target.RestartState)
	require.Zero(t, target.StableSince)

	// A restore longer than the stability window must not earn another retry.
	backoff := restartpolicy.FromProto(original.RestartBackoff)
	mgr := newRestartMgr(&memBoxes{cb: target})
	pod, err := target.Get(id)
	require.NoError(t, err)
	pod.Status = cubeboxstore.StoreStatus(cubeboxstore.Status{StartedAt: time.Now().Add(-2 * time.Second).UnixNano()})
	mgr.stabilizeOne(id, backoff, time.Now())
	require.Equal(t, int32(1), target.RestartCount)

	var probedAt atomic.Int64
	ip, probe := restartProbe(t, &probedAt)
	pod.IP = ip.String()
	pod.Config.Probe = probe
	param := createContainerParam{ci: pod, ctxTmp: t.Context(), cntrReq: pod.Config}
	opts := &workflow.CreateContext{ReqInfo: original}
	require.NoError(t, (&local{}).finishStartedContainer(t.Context(), param, opts, target, false, nil))
	require.NotZero(t, probedAt.Load())
	require.GreaterOrEqual(t, target.StableSince, probedAt.Load())
	require.LessOrEqual(t, target.StableSince, time.Now().UnixNano())
	now := time.Unix(0, target.StableSince).Add(time.Second - time.Nanosecond)
	mgr.stabilizeOne(id, backoff, now)
	require.Equal(t, int32(1), target.RestartCount)
	_, count, allowed, err := mgr.setBackoff(id, backoff, now)
	require.NoError(t, err)
	require.Equal(t, int32(1), count)
	require.False(t, allowed)
	require.Equal(t, restartpolicy.StateGaveUp, target.RestartState)
}

type resumeProbeFlow struct {
	localCreateFlow
	ip            net.IP
	packagedCount *string
}

func (f *resumeProbeFlow) Create(ctx context.Context, opts *workflow.CreateContext) error {
	f.packagedCount = opts.PauseRestartCount
	opts.NetworkInfo = &networktypes.ShimNetReq{Interfaces: []*networktypes.Interface{{IPAddr: f.ip}}}
	return f.localCreateFlow.Create(constants.WithDisableVMCgroup(ctx, true), opts)
}

type resumeProbeContainer struct{ intentSaveContainer }

func (resumeProbeContainer) NewTask(context.Context, cio.Creator, ...containerd.NewTaskOpts) (containerd.Task, error) {
	return resumeProbeTask{}, nil
}

type resumeProbeTask struct{ containerd.Task }

func (resumeProbeTask) Pid() uint32                 { return uint32(os.Getpid()) }
func (resumeProbeTask) Start(context.Context) error { return nil }
func (resumeProbeTask) Wait(context.Context) (<-chan containerd.ExitStatus, error) {
	return make(chan containerd.ExitStatus), nil
}

type resumeProbeShim struct {
	v2.ShimInstance
	id string
}

func (s resumeProbeShim) ID() string            { return s.id }
func (resumeProbeShim) Endpoint() (string, int) { return "test-shim", 2 }

type resumeProbeCBRI struct{ stubSharedImageCbriManager }

func (*resumeProbeCBRI) PostCreateContainer(context.Context, *cubeboxstore.CubeBox, *cubeboxstore.Container) error {
	return nil
}

func TestSameNodeResumeKeepsLocalRestartCount(t *testing.T) {
	for _, raw := range []string{"1", "bad"} {
		t.Run(raw, func(t *testing.T) {
			checkLocalRestartCount(t, raw)
		})
	}
}

func checkLocalRestartCount(t *testing.T, raw string) {
	t.Helper()
	restoreNumaQueries(t, 0, 1)
	var probedAt atomic.Int64
	ip, probe := restartProbe(t, &probedAt)

	const id = "sb-local-restart-count"
	create := restartCreateRequest(id)
	create.RestartBackoff.MaxRestarts = 2
	create.Containers[0].SecurityContext = &cubebox.ContainerSecurityContext{ReadonlyRootfs: true}
	create.Containers[0].Probe = probe
	spec := restartPauseSpec(t, create)
	spec.Annotations[pauseRestartCountKey] = raw
	req := restartResumeRequest(t, id, spec)
	paused := resumableForCreateTest(id, "1", "512Mi")
	paused.RestartCount = 2
	require.NoError(t, paused.SetOriginalRequest(create))

	flow := &resumeProbeFlow{ip: ip}
	s, view := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{paused}, flow, 1, 16000, "8Gi")
	s.expandPauseSnapshotPackageFn = nil
	store := &tombstoneStore{storeViewCubeboxAPI: view}
	flow.l = s.cubeboxMgr
	flow.l.cubeboxManger = store
	flow.l.cbriManager = &resumeProbeCBRI{}
	shims := runtime.NewNSMap[v2.ShimInstance]()
	flow.l.shims = shims
	flow.l.newContainerFn = func(ctx context.Context, id string, _ ...containerd.NewContainerOpts) (containerd.Container, error) {
		return resumeProbeContainer{}, shims.Add(ctx, resumeProbeShim{id: id})
	}

	rsp, err := s.Create(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode, "%s", rsp.Ret.RetMsg)
	require.Equal(t, &raw, flow.packagedCount)
	require.NotContains(t, req.Annotations, pauseRestartCountKey)
	row, err := store.Get(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, int32(2), row.RestartCount)
	require.NotZero(t, probedAt.Load())
	require.GreaterOrEqual(t, row.StableSince, probedAt.Load())
	require.LessOrEqual(t, row.StableSince, time.Now().UnixNano())

	backoff := restartpolicy.FromProto(create.RestartBackoff)
	stableAt := time.Unix(0, row.StableSince).Add(backoff.StableDuration)
	newRestartMgr(store).stabilizeOne(id, backoff, stableAt)
	require.Zero(t, row.RestartCount)
}

func TestCrossNodeResumeWithoutRestartCount(t *testing.T) {
	const id = "sb-legacy-count"
	spec := restartPauseSpec(t, restartCreateRequest(id))
	delete(spec.Annotations, pauseRestartCountKey)
	row, _ := captureRestartRow(t, restartResumeRequest(t, id, spec))
	require.Zero(t, row.RestartCount)
}

func TestCrossNodeResumeRejectsInvalidRestartCount(t *testing.T) {
	for _, raw := range []string{"", "-1", "bad", "2147483648"} {
		t.Run(raw, func(t *testing.T) {
			const id = "sb-invalid-count"
			spec := restartPauseSpec(t, restartCreateRequest(id))
			spec.Annotations[pauseRestartCountKey] = raw
			req := restartResumeRequest(t, id, spec)
			s, store := restartCaptureService(t)
			rsp, err := s.Create(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_InvalidParamFormat, rsp.Ret.RetCode, "%s", rsp.Ret.RetMsg)
			require.Contains(t, rsp.Ret.RetMsg, "invalid pause restart count")
			require.Nil(t, store.row)
		})
	}
}

func TestBuildPauseSandboxSpecWithoutRestartPolicy(t *testing.T) {
	sb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-2"}}
	got := buildPauseSandboxSpec(sb, "req-pause")
	require.NotNil(t, got)
	assert.Empty(t, got.GetRestartPolicy())
	assert.Nil(t, got.GetRestartBackoff())
}

// The pause package is assembled from the saved ContainerConfig, so a probe
// that makeContainerConfigToSave keeps must reach sandbox_spec.json unchanged.
func TestBuildPauseSandboxSpecKeepsContainerLivenessProbe(t *testing.T) {
	probe := &cubebox.LivenessProbe{
		ProbeHandler: &cubebox.ProbeHandler{
			HttpGet: &cubebox.HTTPGetAction{Port: 8080},
		},
		InitialDelaySecond: 30,
		PeriodSecond:       10,
		ProbeTimeoutSecond: 1,
		FailureThreshold:   3,
	}
	sb := &cubeboxstore.CubeBox{
		Metadata:           cubeboxstore.Metadata{ID: "sb-1", SandboxID: "sb-1"},
		FirstContainerName: "c1",
		ContainersMap: &cubeboxstore.ContainersMap{
			ContainerMap: map[string]*cubeboxstore.Container{
				"c1": {
					Metadata: cubeboxstore.Metadata{
						ID:   "c1",
						Name: "main",
						Config: &cubebox.ContainerConfig{
							Id:            "c1",
							Name:          "main",
							LivenessProbe: probe,
						},
					},
				},
			},
		},
	}

	got := buildPauseSandboxSpec(sb, "req-pause")
	require.Len(t, got.GetContainers(), 1)
	saved := got.GetContainers()[0].GetLivenessProbe()
	require.NotNil(t, saved)
	assert.Equal(t, int32(8080), saved.GetProbeHandler().GetHttpGet().GetPort())
	assert.Equal(t, int32(30), saved.GetInitialDelaySecond())
	assert.Equal(t, int32(3), saved.GetFailureThreshold())
}

func TestPauseRestoreBindingPreservesAndStripsIdleAnnotations(t *testing.T) {
	t.Parallel()

	// 1. Incoming Resume idle annotations replace stale pre-pause values packed in sandbox_spec.json.
	incoming := &cubebox.RunCubeSandboxRequest{
		RequestID: "req-resume-1",
		Annotations: map[string]string{
			constants.MasterAnnotationDesiredSandboxID: "sb-1",
			idlePolicyKey:         "pol-new",
			idleTimeoutSecondsKey: "8",
		},
	}
	b := pauseRestoreBindingFrom(incoming, "snap-1", "xfs")
	packed := &cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			idlePolicyKey:         "pol-old",
			idleTimeoutSecondsKey: "-1",
		},
	}
	b.applyTo(packed)
	assert.Equal(t, "pol-new", packed.Annotations[idlePolicyKey])
	assert.Equal(t, "8", packed.Annotations[idleTimeoutSecondsKey])

	// 2. When Resume omits idle annotations (e.g. rolling upgrade), stale packed values are removed.
	incomingNoIdle := &cubebox.RunCubeSandboxRequest{
		RequestID: "req-resume-2",
		Annotations: map[string]string{
			constants.MasterAnnotationDesiredSandboxID: "sb-1",
		},
	}
	b2 := pauseRestoreBindingFrom(incomingNoIdle, "snap-1", "xfs")
	packed2 := &cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			idlePolicyKey:         "pol-old",
			idleTimeoutSecondsKey: "-1",
		},
	}
	b2.applyTo(packed2)
	_, hasPol := packed2.Annotations[idlePolicyKey]
	_, hasTimeout := packed2.Annotations[idleTimeoutSecondsKey]
	assert.False(t, hasPol, "stale packed policy_id must be stripped when absent from Resume")
	assert.False(t, hasTimeout, "stale packed timeout_seconds must be stripped when absent from Resume")
}

func TestBuildPauseSandboxSpecStripsIdleAnnotations(t *testing.T) {
	sb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID:        "sb-idle",
			SandboxID: "sb-idle",
			Annotations: map[string]string{
				"kept":                "v",
				idlePolicyKey:         "pol-old",
				idleTimeoutSecondsKey: "-1",
				idleNodeKey:           "node-old",
			},
		},
	}
	got := buildPauseSandboxSpec(sb, "req-pause")
	assert.Equal(t, "v", got.Annotations["kept"])
	assert.NotContains(t, got.Annotations, idlePolicyKey)
	assert.NotContains(t, got.Annotations, idleTimeoutSecondsKey)
	assert.NotContains(t, got.Annotations, idleNodeKey)
}
