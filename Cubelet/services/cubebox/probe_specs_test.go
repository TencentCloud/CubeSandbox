// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestProbeSpecsDefaultOff(t *testing.T) {
	withPort := &cubeboxv1.RunCubeSandboxRequest{ExposedPorts: []int64{envdProbePort}}
	if specs := probeSpecsWithDefault(withPort, false); len(specs) != 0 {
		t.Fatalf("default envd probe must be off, got %+v", specs)
	}
	withAnn := &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.MasterAnnotationComponentEnvdVersion: "0.1.0",
	}}
	if specs := probeSpecsWithDefault(withAnn, false); len(specs) != 0 {
		t.Fatalf("default envd probe must be off, got %+v", specs)
	}
}

func TestProbeSpecsImplicitOnlyWhenOptedIn(t *testing.T) {
	if specs := probeSpecsWithDefault(&cubeboxv1.RunCubeSandboxRequest{}, true); len(specs) != 0 {
		t.Fatalf("image without envd got %d probes", len(specs))
	}
	withPort := &cubeboxv1.RunCubeSandboxRequest{ExposedPorts: []int64{envdProbePort}}
	specs := probeSpecsWithDefault(withPort, true)
	if len(specs) != 1 || specs[0].GetProbeHandler().GetHttpGet().GetPort() != int32(envdProbePort) {
		t.Fatalf("envd port probe = %+v", specs)
	}
	withAnn := &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.MasterAnnotationComponentEnvdVersion: "0.1.0",
	}}
	if specs := probeSpecsWithDefault(withAnn, true); len(specs) != 1 {
		t.Fatalf("envd annotation probe count %d", len(specs))
	}
	path := "/ready"
	user := &cubeboxv1.RunCubeSandboxRequest{
		ExposedPorts: []int64{envdProbePort},
		Containers: []*cubeboxv1.ContainerConfig{{
			LivenessProbe: &cubeboxv1.LivenessProbe{
				ProbeHandler: &cubeboxv1.ProbeHandler{
					HttpGet: &cubeboxv1.HTTPGetAction{Port: 8080, Path: &path},
				},
			},
		}},
	}
	specs = probeSpecsWithDefault(user, true)
	if len(specs) != 1 || specs[0].GetProbeHandler().GetHttpGet().GetPort() != 8080 {
		t.Fatalf("user probe replaced: %+v", specs)
	}
	path = "/mutated"
	if specs[0].GetProbeHandler().GetHttpGet().GetPath() != "/ready" {
		t.Fatal("restart probes must not alias the create request")
	}
}

func TestProbeSpecsUserProbeWithoutOptIn(t *testing.T) {
	path := "/ready"
	user := &cubeboxv1.RunCubeSandboxRequest{
		Containers: []*cubeboxv1.ContainerConfig{{
			LivenessProbe: &cubeboxv1.LivenessProbe{
				ProbeHandler: &cubeboxv1.ProbeHandler{
					HttpGet: &cubeboxv1.HTTPGetAction{Port: 8080, Path: &path},
				},
			},
		}},
	}
	specs := probeSpecsWithDefault(user, false)
	if len(specs) != 1 || specs[0].GetProbeHandler().GetHttpGet().GetPort() != 8080 {
		t.Fatalf("explicit probe must still run: %+v", specs)
	}
}
