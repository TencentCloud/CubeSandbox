// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestInferSnapshotResDirFromRequest_UsesSnapshotOverrideAnnotations(t *testing.T) {
	req := &cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.MasterAnnotationVMSnapshotCPU:      "2",
			constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
		},
		Containers: []*cubebox.ContainerConfig{
			{
				Resources: &cubebox.Resource{
					Cpu: "4000m",
					Mem: "2048Mi",
				},
			},
		},
	}

	got, err := inferSnapshotResDirFromRequest(req)
	if err != nil {
		t.Fatalf("inferSnapshotResDirFromRequest() unexpected error: %v", err)
	}
	if got != "2C1024M" {
		t.Fatalf("inferSnapshotResDirFromRequest() = %q, want 2C1024M", got)
	}
}
