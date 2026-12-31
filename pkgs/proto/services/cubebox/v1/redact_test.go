// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import "testing"

func TestRedactPluginVolumeAnnotations(t *testing.T) {
	annotations := map[string]string{
		AnnotationPluginVolumeSources:  `[{"name":"vol-1","driver":"s3","private_data":"secret-a"},{"name":"vol-2","driver":"cos","privateData":"secret-c"}]`,
		AnnotationRuntimeVolumeHotplug: `{"volumeID":"vol-1","containerPath":"/data/vol","driver":"s3","privateData":"secret-b","private_data":"secret-d"}`,
		"other":                        "keep",
	}

	RedactPluginVolumeAnnotations(annotations)

	gotSources := annotations[AnnotationPluginVolumeSources]
	wantSources := `[{"driver":"s3","name":"vol-1"},{"driver":"cos","name":"vol-2"}]`
	if gotSources != wantSources {
		t.Fatalf("sources = %s, want %s", gotSources, wantSources)
	}
	gotHotplug := annotations[AnnotationRuntimeVolumeHotplug]
	wantHotplug := `{"containerPath":"/data/vol","driver":"s3","volumeID":"vol-1"}`
	if gotHotplug != wantHotplug {
		t.Fatalf("hotplug = %s, want %s", gotHotplug, wantHotplug)
	}
	if annotations["other"] != "keep" {
		t.Fatalf("unexpected change to unrelated annotation: %q", annotations["other"])
	}
}

func TestRedactPluginVolumeAnnotationsDeletesMalformedAndNull(t *testing.T) {
	malformed := map[string]string{
		AnnotationPluginVolumeSources:  `{not-json`,
		AnnotationRuntimeVolumeHotplug: `[1,2,3]`,
	}
	RedactPluginVolumeAnnotations(malformed)
	if _, ok := malformed[AnnotationPluginVolumeSources]; ok {
		t.Fatal("expected malformed plugin-volume-sources to be deleted")
	}
	if _, ok := malformed[AnnotationRuntimeVolumeHotplug]; ok {
		t.Fatal("expected non-object cube.runtime.volume.hotplug to be deleted")
	}

	nulls := map[string]string{
		AnnotationPluginVolumeSources:  `null`,
		AnnotationRuntimeVolumeHotplug: `null`,
	}
	RedactPluginVolumeAnnotations(nulls)
	if _, ok := nulls[AnnotationPluginVolumeSources]; ok {
		t.Fatal("expected null plugin-volume-sources to be deleted")
	}
	if _, ok := nulls[AnnotationRuntimeVolumeHotplug]; ok {
		t.Fatal("expected null cube.runtime.volume.hotplug to be deleted")
	}
}

func TestRedactPluginVolumeAnnotationsHandlesNilAndEmpty(t *testing.T) {
	RedactPluginVolumeAnnotations(nil)
	empty := map[string]string{}
	RedactPluginVolumeAnnotations(empty)
	if len(empty) != 0 {
		t.Fatalf("expected empty map to stay empty, got %v", empty)
	}
}

func TestRedactCubeNetworkConfig(t *testing.T) {
	RedactCubeNetworkConfig(nil)
	RedactCubeNetworkConfig(&CubeNetworkConfig{})

	host, audit, bearerFmt := "api.example.com", "metadata", "Bearer ${SECRET}"
	cfg := &CubeNetworkConfig{
		Rules: []*EgressRule{
			nil,
			{Name: "no-action", Match: &EgressRuleMatch{Host: &host}},
			{
				Name:  "allow-api",
				Match: &EgressRuleMatch{Host: &host},
				Action: &EgressRuleAction{
					Allow: true,
					Audit: &audit,
					Inject: []*EgressRuleInject{
						nil,
						{Header: "Authorization", Secret: "sk-live-secret-123", Format: &bearerFmt},
						{Header: "X-Empty", Secret: ""},
					},
				},
			},
		},
	}

	RedactCubeNetworkConfig(cfg)
	inj := cfg.Rules[2].Action.Inject
	if inj[1].Secret != "***REDACTED***" || inj[1].Header != "Authorization" || inj[1].GetFormat() != bearerFmt || inj[2].Secret != "" {
		t.Fatalf("unexpected redacted inject slice: %+v", inj)
	}
}
