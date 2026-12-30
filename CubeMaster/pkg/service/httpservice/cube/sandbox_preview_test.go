// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagesv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func TestPreviewSandboxReturnsResolvedRequests(t *testing.T) {
	origDealFn := previewDealCubeboxCreateReqWithTemplateFn
	origConstructFn := previewConstructCubeletReqFn
	t.Cleanup(func() {
		previewDealCubeboxCreateReqWithTemplateFn = origDealFn
		previewConstructCubeletReqFn = origConstructFn
	})

	previewDealCubeboxCreateReqWithTemplateFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) error {
		req.Namespace = "resolved-ns"
		req.NetworkType = "tap"
		req.Annotations["plugin-volume-sources"] = `[{"name":"work","driver":"s3","private_data":"secret"}]`
		req.Containers = append(req.Containers, &types.Container{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Token: "registry-secret",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID:        "rfs-1",
					constants.CubeAnnotationRootfsArtifactToken:     "download-secret",
					constants.CubeAnnotationRootfsArtifactURL:       "http://master:8089/cube/template/artifact/download?artifact_id=rfs-1&token=download-secret",
					constants.CubeAnnotationRootfsArtifactDirectURL: "https://s3/presigned",
				},
			},
		})
		req.CubeNetworkConfig = &types.CubeNetworkConfig{
			Rules: []*types.EgressRule{{
				Name: "openai",
				Action: &types.EgressRuleAction{
					Allow: true,
					Inject: []*types.EgressRuleInject{{
						Header: "Authorization",
						Secret: "upstream-secret",
					}},
				},
			}},
		}
		req.Volumes = append(req.Volumes, &types.Volume{Name: "work"})
		req.Annotations[constants.CubeAnnotationsNetWork] = `{"Qos":{"BandWidth":{"Size":1250000,"RefillTime":100}}}`
		req.Annotations[constants.CubeAnnotationsFSQos] = `{"bandwidth":{"size":1024}}`
		return nil
	}
	previewConstructCubeletReqFn = func(ctx context.Context, req *types.CreateCubeSandboxReq) (*cubeboxv1.RunCubeSandboxRequest, error) {
		assert.Contains(t, req.Annotations, constants.CubeAnnotationsNetWork)
		assert.Equal(t, "download-secret", req.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactToken])
		assert.Equal(t, "upstream-secret", req.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
		return &cubeboxv1.RunCubeSandboxRequest{
			RequestID: req.RequestID,
			Namespace: req.Namespace,
			Annotations: map[string]string{
				"plugin-volume-sources":          req.Annotations["plugin-volume-sources"],
				constants.CubeAnnotationsNetWork: req.Annotations[constants.CubeAnnotationsNetWork],
				constants.CubeAnnotationsFSQos:   req.Annotations[constants.CubeAnnotationsFSQos],
			},
			Containers: []*cubeboxv1.ContainerConfig{
				{
					Name: "main",
					Image: &imagesv1.ImageSpec{
						Annotations: map[string]string{
							constants.CubeAnnotationRootfsArtifactID:    "rfs-1",
							constants.CubeAnnotationRootfsArtifactToken: "download-secret",
							constants.CubeAnnotationRootfsArtifactURL:   "http://master:8089/cube/template/artifact/download?artifact_id=rfs-1&token=download-secret",
						},
					},
				},
			},
			CubeNetworkConfig: &cubeboxv1.CubeNetworkConfig{
				Rules: []*cubeboxv1.EgressRule{{
					Name: "openai",
					Action: &cubeboxv1.EgressRuleAction{
						Allow: true,
						Inject: []*cubeboxv1.EgressRuleInject{{
							Header: "Authorization",
							Secret: "upstream-secret",
						}},
					},
				}},
			},
			Volumes: []*cubeboxv1.Volume{
				{Name: "work"},
			},
		}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/cube/sandbox/preview", strings.NewReader(`{
		"requestID":"req-1",
		"annotations":{
			"cube.master.appsnapshot.template.id":"tpl-1",
			"cube.master.appsnapshot.template.version":"v2"
		}
	}`))
	rt := &CubeLog.RequestTrace{}
	resp := previewSandbox(req, rt)

	got, ok := resp.(*sandboxPreviewResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	if assert.NotNil(t, got.APIRequest) {
		assert.Equal(t, "tpl-1", got.APIRequest.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	}
	if assert.NotNil(t, got.MergedRequest) {
		assert.Equal(t, "resolved-ns", got.MergedRequest.Namespace)
		assert.Len(t, got.MergedRequest.Containers, 1)
		assert.NotContains(t, got.MergedRequest.Annotations["plugin-volume-sources"], "private_data")
		assert.NotContains(t, got.MergedRequest.Annotations, constants.CubeAnnotationsNetWork)
		assert.Contains(t, got.MergedRequest.Annotations, constants.CubeAnnotationsFSQos)
		assert.Empty(t, got.MergedRequest.Containers[0].Image.Token)
		assert.Equal(t, "rfs-1", got.MergedRequest.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactID])
		assert.NotContains(t, got.MergedRequest.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactToken)
		assert.NotContains(t, got.MergedRequest.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactURL)
		assert.NotContains(t, got.MergedRequest.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactDirectURL)
		assert.Empty(t, got.MergedRequest.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
	}
	if assert.NotNil(t, got.CubeletRequest) {
		assert.Equal(t, "resolved-ns", got.CubeletRequest.Namespace)
		assert.Len(t, got.CubeletRequest.Containers, 1)
		assert.NotContains(t, got.CubeletRequest.Annotations["plugin-volume-sources"], "private_data")
		assert.NotContains(t, got.CubeletRequest.Annotations, constants.CubeAnnotationsNetWork)
		assert.Contains(t, got.CubeletRequest.Annotations, constants.CubeAnnotationsFSQos)
		assert.Equal(t, "rfs-1", got.CubeletRequest.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactID])
		assert.NotContains(t, got.CubeletRequest.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactToken)
		assert.NotContains(t, got.CubeletRequest.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactURL)
		assert.Empty(t, got.CubeletRequest.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
	}
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

func TestRedactPreviewCubeletRequestStripsInjectSecretsAndImageToken(t *testing.T) {
	req := &cubeboxv1.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.CubeAnnotationsImageToken: "registry-secret",
		},
		Containers: []*cubeboxv1.ContainerConfig{{
			Name: "main",
			Image: &imagesv1.ImageSpec{
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactToken: "download-secret",
					constants.CubeAnnotationsImageToken:         "registry-secret",
				},
			},
		}},
		CubeNetworkConfig: &cubeboxv1.CubeNetworkConfig{
			Rules: []*cubeboxv1.EgressRule{{
				Action: &cubeboxv1.EgressRuleAction{
					Allow: true,
					Inject: []*cubeboxv1.EgressRuleInject{{
						Header: "Authorization",
						Secret: "upstream-secret",
					}},
				},
			}},
		},
	}
	redacted := redactPreviewPluginVolumeSources(req)
	require.NotNil(t, redacted)
	assert.NotContains(t, redacted.Annotations, constants.CubeAnnotationsImageToken)
	assert.NotContains(t, redacted.Containers[0].Image.Annotations, constants.CubeAnnotationRootfsArtifactToken)
	assert.NotContains(t, redacted.Containers[0].Image.Annotations, constants.CubeAnnotationsImageToken)
	assert.Empty(t, redacted.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
	assert.Equal(t, "upstream-secret", req.CubeNetworkConfig.Rules[0].Action.Inject[0].Secret)
}

func TestRedactPreviewPluginVolumeSources(t *testing.T) {
	req := &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
		cubeboxv1.AnnotationPluginVolumeSources:  `[{"name":"data","driver":"s3","private_data":"secret-pd"}]`,
		cubeboxv1.AnnotationRuntimeVolumeHotplug: `{"volumeID":"data","driver":"s3","privateData":"secret-hp"}`,
	}}
	redacted := redactPreviewPluginVolumeSources(req)
	require.NotNil(t, redacted)
	assert.NotContains(t, redacted.Annotations[cubeboxv1.AnnotationPluginVolumeSources], "private_data")
	assert.NotContains(t, redacted.Annotations[cubeboxv1.AnnotationPluginVolumeSources], "secret-pd")
	assert.Contains(t, redacted.Annotations[cubeboxv1.AnnotationPluginVolumeSources], `"driver":"s3"`)
	assert.NotContains(t, redacted.Annotations[cubeboxv1.AnnotationRuntimeVolumeHotplug], "privateData")
	assert.NotContains(t, redacted.Annotations[cubeboxv1.AnnotationRuntimeVolumeHotplug], "secret-hp")
	assert.Contains(t, redacted.Annotations[cubeboxv1.AnnotationRuntimeVolumeHotplug], `"driver":"s3"`)
	assert.Contains(t, req.Annotations[cubeboxv1.AnnotationPluginVolumeSources], "secret-pd", "input must not be mutated")
	assert.Contains(t, req.Annotations[cubeboxv1.AnnotationRuntimeVolumeHotplug], "secret-hp", "input must not be mutated")
}

func TestRedactPreviewRequestsDropMalformedAndNullAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "malformed", value: "{bad-json"},
		{name: "null", value: "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged := sanitizeTemplateCreateRequest(&types.CreateCubeSandboxReq{
				Annotations: map[string]string{
					cubeboxv1.AnnotationPluginVolumeSources:  tc.value,
					cubeboxv1.AnnotationRuntimeVolumeHotplug: tc.value,
					"keep":                                   "ok",
				},
			})
			require.NotNil(t, merged)
			assert.NotContains(t, merged.Annotations, cubeboxv1.AnnotationPluginVolumeSources)
			assert.NotContains(t, merged.Annotations, cubeboxv1.AnnotationRuntimeVolumeHotplug)
			assert.Equal(t, "ok", merged.Annotations["keep"])

			cubelet := redactPreviewPluginVolumeSources(&cubeboxv1.RunCubeSandboxRequest{
				Annotations: map[string]string{
					cubeboxv1.AnnotationPluginVolumeSources:  tc.value,
					cubeboxv1.AnnotationRuntimeVolumeHotplug: tc.value,
					"keep":                                   "ok",
				},
			})
			require.NotNil(t, cubelet)
			assert.NotContains(t, cubelet.Annotations, cubeboxv1.AnnotationPluginVolumeSources)
			assert.NotContains(t, cubelet.Annotations, cubeboxv1.AnnotationRuntimeVolumeHotplug)
			assert.Equal(t, "ok", cubelet.Annotations["keep"])
		})
	}
}

func TestPreviewSandboxRejectsCallerSuppliedNetworkQos(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/cube/sandbox/preview", strings.NewReader(`{
		"requestID":"req-qos",
		"annotations":{"cube.master.net":"{}"}
	}`))
	rt := &CubeLog.RequestTrace{}
	resp := previewSandbox(req, rt)

	got, ok := resp.(*sandboxPreviewResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Contains(t, got.Ret.RetMsg, "template-managed")
}

func TestHandleSandboxPreviewRejectsGet(t *testing.T) {
	rt := &CubeLog.RequestTrace{}
	ctx := CubeLog.WithRequestTrace(context.Background(), rt)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/cube/sandbox/preview", nil).WithContext(ctx)
	handleSandboxPreviewAction(c)

	var got types.Res
	require.NoError(t, common.FastestJsoniter.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
}
