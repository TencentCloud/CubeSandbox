// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestPluginVolumeWireVolume_hasNoDefaultEmptyDir(t *testing.T) {
	t.Parallel()

	v := pluginVolumeWireVolume("max-data")
	if v.GetVolumeSource() == nil {
		t.Fatal("VolumeSource must be non-nil so the volume is still declared")
	}
	if v.GetVolumeSource().GetEmptyDir() != nil {
		t.Fatalf("plugin volumes must not use EmptyDir placeholders; old Cubelets "+
			"derive rootfs for StorageMediumDefault EmptyDir and collide with "+
			"cube_rootfs_rw: got %+v", v.GetVolumeSource().GetEmptyDir())
	}
}

func TestAppendPluginVolumeSourceAnnotation_includesPrivateData(t *testing.T) {
	t.Parallel()

	req := &types.CreateCubeSandboxReq{}
	if err := appendPluginVolumeSourceAnnotation(req, "vol-a", "cos", "volumes/vol-a/"); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := appendPluginVolumeSourceAnnotation(req, "vol-b", "cos-rpc", ""); err != nil {
		t.Fatalf("append empty private_data: %v", err)
	}

	raw := req.Annotations["plugin-volume-sources"]
	if raw == "" {
		t.Fatal("missing plugin-volume-sources annotation")
	}

	var entries []map[string]string
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		t.Fatalf("unmarshal annotation: %v\nraw=%s", err, raw)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 entries, got %d (%s)", len(entries), raw)
	}
	if entries[0]["name"] != "vol-a" || entries[0]["driver"] != "cos" || entries[0]["private_data"] != "volumes/vol-a/" {
		t.Fatalf("entry0=%v", entries[0])
	}
	if entries[1]["name"] != "vol-b" || entries[1]["driver"] != "cos-rpc" {
		t.Fatalf("entry1=%v", entries[1])
	}
	if _, ok := entries[1]["private_data"]; ok {
		t.Fatalf("empty private_data must be omitted from JSON: %s", raw)
	}
}

func TestAppendPluginVolumeSourceAnnotation_malformedExisting(t *testing.T) {
	t.Parallel()

	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			"plugin-volume-sources": "{not-json",
		},
	}
	if err := appendPluginVolumeSourceAnnotation(req, "vol-a", "cos", "x"); err == nil {
		t.Fatal("expected error for malformed existing annotation")
	}
}

func TestAppendPluginVolumeSourceAnnotationReplacesStaleEntry(t *testing.T) {
	t.Parallel()

	req := &types.CreateCubeSandboxReq{Annotations: map[string]string{
		AnnotationPluginVolumeSources: `[
			{"name":"vol-a","driver":"old","private_data":"stale"},
			{"name":"vol-a","driver":"duplicate","private_data":"duplicate"},
			{"name":"vol-b","driver":"cos"}
		]`,
	}}
	require.NoError(t, appendPluginVolumeSourceAnnotation(req, "vol-a", "s3", "fresh"))

	var entries []map[string]string
	require.NoError(t, json.Unmarshal([]byte(req.Annotations[AnnotationPluginVolumeSources]), &entries))
	require.Len(t, entries, 2)
	assert.Equal(t, map[string]string{
		"name": "vol-a", "driver": "s3", "private_data": "fresh",
	}, entries[0])
	assert.Equal(t, "vol-b", entries[1]["name"])
}

func TestSafePrintCreateCubeSandboxReqRedactsPrivateData(t *testing.T) {
	t.Parallel()

	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationPluginVolumeSources:          `[{"name":"vol-a","driver":"s3","private_data":"secret-pd"}]`,
			cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"vol-a","containerPath":"/data/vol","driver":"s3","privateData":"secret-hp"}`,
		},
	}

	got := SafePrintCreateCubeSandboxReq(req)
	assert.NotContains(t, got, "secret-pd")
	assert.NotContains(t, got, "secret-hp")
	assert.NotContains(t, got, "private_data")
	assert.NotContains(t, got, "privateData")
	assert.Contains(t, got, `\"driver\":\"s3\"`)
	assert.Contains(t, req.Annotations[AnnotationPluginVolumeSources], "secret-pd")
}

func TestSafePrintCreateCubeSandboxReqRedactsArtifactAndImageSecrets(t *testing.T) {
	t.Parallel()

	req := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			constants.CubeAnnotationsImageToken: "top-image-secret",
		},
		Containers: []*types.Container{{
			Name: "main",
			Image: &types.ImageSpec{
				Image: "rfs-1",
				Token: "registry-secret",
				Annotations: map[string]string{
					constants.CubeAnnotationRootfsArtifactID:        "rfs-1",
					constants.CubeAnnotationRootfsArtifactToken:     "download-secret",
					constants.CubeAnnotationRootfsArtifactURL:       "http://master:8089/cube/template/artifact/download?artifact_id=rfs-1&token=download-secret",
					constants.CubeAnnotationRootfsArtifactDirectURL: "https://s3/presigned?X-Amz-Signature=s3-sig",
					constants.CubeAnnotationsImageToken:             "image-ann-secret",
				},
			},
		}},
	}

	got := SafePrintCreateCubeSandboxReq(req)
	assert.Contains(t, got, "rfs-1")
	assert.NotContains(t, got, "top-image-secret")
	assert.NotContains(t, got, "registry-secret")
	assert.NotContains(t, got, "download-secret")
	assert.NotContains(t, got, "s3-sig")
	assert.NotContains(t, got, "image-ann-secret")
	assert.Equal(t, "download-secret", req.Containers[0].Image.Annotations[constants.CubeAnnotationRootfsArtifactToken])
}

func TestSafePrintDeleteCubeSandboxReqRedactsPrivateData(t *testing.T) {
	t.Parallel()

	req := &types.DeleteCubeSandboxReq{
		RequestID: "req-del-1",
		SandboxID: "sb-1",
		Annotations: map[string]string{
			AnnotationPluginVolumeSources:          `[{"name":"vol-a","driver":"s3","private_data":"secret-pd"}]`,
			cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"vol-a","driver":"s3","privateData":"secret-hp"}`,
		},
	}

	got := SafePrintDeleteCubeSandboxReq(req)
	assert.NotContains(t, got, "secret-pd")
	assert.NotContains(t, got, "secret-hp")
	assert.NotContains(t, got, "private_data")
	assert.NotContains(t, got, "privateData")
	assert.Contains(t, got, `\"driver\":\"s3\"`)
	assert.Contains(t, req.Annotations[AnnotationPluginVolumeSources], "secret-pd")
	assert.Equal(t, "null", SafePrintDeleteCubeSandboxReq(nil))
}
