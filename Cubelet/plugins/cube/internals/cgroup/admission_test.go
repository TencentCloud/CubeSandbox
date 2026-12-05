// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cgroup

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestCreateRefinesAdmissionBeforeCgroupAllocation(t *testing.T) {
	// A nil pool would fail if allocation ran before the admission callback.
	p := &CgPlugin{config: &Config{}, overhead: &OverheadConfig{}}
	rejected := errors.New("resolved host demand does not fit")
	called := false
	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "rejected"},
		ReqInfo: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String(),
			Containers: []*cubebox.ContainerConfig{{Name: "main", Resources: &cubebox.Resource{Cpu: "1", Mem: "2Gi"}}}},
		ReserveResources: func(r *cubeboxstore.ResourceWithOverHead) error {
			called = true
			require.Equal(t, int64(1000), r.HostCpuQ.MilliValue())
			require.Equal(t, int64(2<<30), r.HostMemQ.Value())
			return rejected
		},
	}
	require.ErrorIs(t, p.Create(context.Background(), opts), rejected)
	require.True(t, called)
	require.Nil(t, opts.CgroupInfo)
}
