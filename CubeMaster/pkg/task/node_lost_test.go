// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package task

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestSpecVolumeIDsDedupesAnnotationsAndVolumes(t *testing.T) {
	spec := &sandboxtypes.CreateCubeSandboxReq{
		Request: &sandboxtypes.Request{},
		Annotations: map[string]string{
			AnnotationPluginVolumeMounts: `[{"name":"vol-b"},{"name":"vol-a"},{"name":""}]`,
		},
		Volumes: []*sandboxtypes.Volume{
			{Name: "vol-a"},
			{Name: "vol-c", VolumeSource: &sandboxtypes.VolumeSource{PluginVolume: &sandboxtypes.PluginVolumeSource{}}},
			{Name: "host-dir", VolumeSource: &sandboxtypes.VolumeSource{HostDirVolumeSources: &sandboxtypes.HostDirVolumeSources{}}},
			nil,
		},
	}
	got := specVolumeIDs(spec)
	want := []string{"vol-a", "vol-b", "vol-c"}
	if len(got) != len(want) {
		t.Fatalf("specVolumeIDs=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("specVolumeIDs=%v want %v", got, want)
		}
	}
	if got := specVolumeIDsJSON(spec); got != `["vol-a","vol-b","vol-c"]` {
		t.Fatalf("specVolumeIDsJSON=%q", got)
	}
}

func TestSpecVolumeIDsIgnoresMalformedAnnotations(t *testing.T) {
	spec := &sandboxtypes.CreateCubeSandboxReq{
		Request:     &sandboxtypes.Request{},
		Annotations: map[string]string{AnnotationPluginVolumeMounts: "{"},
	}
	if got := specVolumeIDs(spec); len(got) != 0 {
		t.Fatalf("malformed annotation should yield no ids, got %v", got)
	}
}

func TestSpecBackendPrefersFieldThenAnnotation(t *testing.T) {
	if got := specBackend(&sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}, Backend: "s3"}); got != "s3" {
		t.Fatalf("backend field: got %q", got)
	}
	spec := &sandboxtypes.CreateCubeSandboxReq{
		Request:     &sandboxtypes.Request{},
		Annotations: map[string]string{constants.CubeAnnotationStorageBackend: " jfs "},
	}
	if got := specBackend(spec); got != "jfs" {
		t.Fatalf("backend annotation: got %q", got)
	}
	if got := specBackend(nil); got != "" {
		t.Fatalf("nil spec backend: got %q", got)
	}
}
