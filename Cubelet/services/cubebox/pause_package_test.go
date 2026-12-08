// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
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

func TestS3PauseRestoreBindingSelectsCurrentRestoreFormat(t *testing.T) {
	for _, mode := range []string{"same-node", "cross-node"} {
		for _, version := range []string{"", "v1", "v2"} {
			t.Run(mode+"/packed version "+version, func(t *testing.T) {
				thin := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{
					constants.MasterAnnotationSnapshotRemoteUUIDs: `{"metadata":"meta1"}`,
				}}
				if mode == "cross-node" {
					thin.Annotations[constants.MasterAnnotationSnapshotCrossNode] = "true"
				}
				packed := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{
					constants.MasterAnnotationAppSnapshotVersion: version,
				}}
				pauseRestoreBindingFrom(thin, "snap-s3-format", cow.BackendS3).applyTo(packed)

				flow := &workflow.CreateContext{ReqInfo: packed}
				assert.True(t, flow.IsCubeboxV2())
				assert.Equal(t, thin.Annotations[constants.MasterAnnotationSnapshotCrossNode],
					packed.Annotations[constants.MasterAnnotationSnapshotCrossNode])
				assert.Equal(t, thin.Annotations[constants.MasterAnnotationSnapshotRemoteUUIDs],
					packed.Annotations[constants.MasterAnnotationSnapshotRemoteUUIDs])
			})
		}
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
// knows nothing about where this restore reads its storage from. Losing
// remote_uuids sends the rootfs path down the clone branch, and cross-node
// there is no snapshot on this node to clone from.
func TestPauseRestoreBindingSurvivesPackedSpecSwap(t *testing.T) {
	thin := &cubebox.RunCubeSandboxRequest{
		RequestID: "req-1",
		Backend:   "s3",
		Annotations: map[string]string{
			constants.MasterAnnotationDesiredSandboxID:    "sb-1",
			constants.MasterAnnotationSnapshotRemoteUUIDs: `{"rootfs":"r1","memory":"m1","metadata":"d1"}`,
			constants.MasterAnnotationSnapshotCrossNode:   "true",
		},
	}
	binding := pauseRestoreBindingFrom(thin, "snap-1", "s3")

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
	assert.Equal(t, "s3", req.Annotations[constants.MasterAnnotationStorageBackend])
	assert.Equal(t, "s3", req.Backend)
	assert.Equal(t, `{"rootfs":"r1","memory":"m1","metadata":"d1"}`,
		req.Annotations[constants.MasterAnnotationSnapshotRemoteUUIDs])
	assert.Equal(t, "true", req.Annotations[constants.MasterAnnotationSnapshotCrossNode])
	assert.Equal(t, "tpl-T", req.Annotations[constants.MasterAnnotationLaunchMemorySnapshotID])
	assert.NotEmpty(t, req.Annotations[constants.MasterAnnotationRuntimeSnapshotAttachedAt])
}

// A same-node Resume must not come out looking cross-node, or the rootfs
// path would attach the package instead of cloning it.
func TestPauseRestoreBindingKeepsSameNodeResumeLocal(t *testing.T) {
	thin := &cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.MasterAnnotationSnapshotRemoteUUIDs: `{"rootfs":"r1"}`,
		},
	}
	req := &cubebox.RunCubeSandboxRequest{}
	pauseRestoreBindingFrom(thin, "snap-1", "s3").applyTo(req)
	assert.Empty(t, req.Annotations[constants.MasterAnnotationSnapshotCrossNode])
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
