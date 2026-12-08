// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package utils

import (
	"testing"

	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestRedactPluginVolumeAnnotations(t *testing.T) {
	annotations := map[string]string{
		cubebox.AnnotationPluginVolumeSources:  `[{"name":"vol-1","driver":"s3","private_data":"secret-a"},{"name":"vol-2","driver":"cos"}]`,
		cubebox.AnnotationRuntimeVolumeHotplug: `{"volumeID":"vol-1","containerPath":"/data/vol","driver":"s3","privateData":"secret-b"}`,
		"other":                                "keep",
	}

	RedactPluginVolumeAnnotations(annotations)

	gotSources := annotations[cubebox.AnnotationPluginVolumeSources]
	wantSources := `[{"driver":"s3","name":"vol-1"},{"driver":"cos","name":"vol-2"}]`
	if gotSources != wantSources {
		t.Fatalf("sources = %s, want %s", gotSources, wantSources)
	}
	gotHotplug := annotations[cubebox.AnnotationRuntimeVolumeHotplug]
	wantHotplug := `{"containerPath":"/data/vol","driver":"s3","volumeID":"vol-1"}`
	if gotHotplug != wantHotplug {
		t.Fatalf("hotplug = %s, want %s", gotHotplug, wantHotplug)
	}
	if annotations["other"] != "keep" {
		t.Fatalf("unexpected change to unrelated annotation: %q", annotations["other"])
	}
}

func TestRedactPluginVolumeAnnotationsDropsMalformedAndNull(t *testing.T) {
	annotations := map[string]string{
		cubebox.AnnotationPluginVolumeSources:  `{not-json`,
		cubebox.AnnotationRuntimeVolumeHotplug: `null`,
	}

	RedactPluginVolumeAnnotations(annotations)

	if _, ok := annotations[cubebox.AnnotationPluginVolumeSources]; ok {
		t.Fatal("expected malformed plugin-volume-sources to be deleted")
	}
	if _, ok := annotations[cubebox.AnnotationRuntimeVolumeHotplug]; ok {
		t.Fatal("expected null cube.runtime.volume.hotplug to be deleted")
	}
}
