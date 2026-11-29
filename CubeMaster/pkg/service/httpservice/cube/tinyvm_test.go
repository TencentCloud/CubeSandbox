// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func tinyvmCreateReq() *types.CreateCubeSandboxReq {
	return &types.CreateCubeSandboxReq{
		Request:        &types.Request{RequestID: "req"},
		InstanceType:   cubeboxv1.InstanceType_cubebox.String(),
		RuntimeHandler: constants.RuntimeHandlerTinyVM,
		Containers:     []*types.Container{{Name: "tinyvm"}},
	}
}

func TestUnsupportedTinyVMCreateParamRejectsVMCapabilities(t *testing.T) {
	cases := []struct {
		name  string
		apply func(*types.CreateCubeSandboxReq)
	}{
		{"auto pause", func(r *types.CreateCubeSandboxReq) { r.AutoPause = true }},
		{"auto resume", func(r *types.CreateCubeSandboxReq) { r.AutoResume = true }},
		{"volumes", func(r *types.CreateCubeSandboxReq) {
			r.Volumes = []*types.Volume{{Name: "v"}}
		}},
		{"container volume mounts", func(r *types.CreateCubeSandboxReq) {
			r.Containers[0].VolumeMounts = []*cubeboxv1.VolumeMounts{{Name: "v"}}
		}},
		{"network policy", func(r *types.CreateCubeSandboxReq) {
			r.CubeNetworkConfig = &types.CubeNetworkConfig{}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tinyvmCreateReq()
			tc.apply(req)
			if msg := unsupportedTinyVMCreateParam(req); msg == "" {
				t.Fatalf("expected %s to be refused for a tinyvm sandbox", tc.name)
			}
		})
	}
}

func TestUnsupportedTinyVMCreateParamAcceptsAPlainRequest(t *testing.T) {
	if msg := unsupportedTinyVMCreateParam(tinyvmCreateReq()); msg != "" {
		t.Fatalf("plain tinyvm request refused: %s", msg)
	}
}

func TestUnsupportedTinyVMCreateParamIgnoresTheCubeRuntime(t *testing.T) {
	req := tinyvmCreateReq()
	req.RuntimeHandler = ""
	req.AutoPause = true
	req.Volumes = []*types.Volume{{Name: "v"}}
	req.CubeNetworkConfig = &types.CubeNetworkConfig{}
	if msg := unsupportedTinyVMCreateParam(req); msg != "" {
		t.Fatalf("cube requests must not be gated by the tinyvm rules: %s", msg)
	}
}

func TestIsTinyVMTemplateReadsTheRuntimeHandler(t *testing.T) {
	req := tinyvmCreateReq()
	if !isTinyVMTemplate(req) {
		t.Fatal("a template naming the tinyvm runtime must take the tinyvm create path")
	}
	req.RuntimeHandler = ""
	if isTinyVMTemplate(req) {
		t.Fatal("a template without a runtime handler is a cube template")
	}
	if isTinyVMTemplate(nil) {
		t.Fatal("nil template is not a tinyvm template")
	}
}
