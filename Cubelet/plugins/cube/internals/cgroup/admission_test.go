// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cgroup

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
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

type latePreconditionFlow struct {
	*CgPlugin
	t *testing.T
}

func (f *latePreconditionFlow) ID() string { return "late-precondition" }
func (f *latePreconditionFlow) Create(ctx context.Context, opts *workflow.CreateContext) error {
	require.NotNil(f.t, opts.CgroupInfo, "the earlier step must allocate a cgroup")
	_, err := f.db.Get(bucket, opts.SandboxID)
	require.NoError(f.t, err)
	return ret.Err(errorcode.ErrorCode_PreConditionFailed, "injected failure after cgroup allocation")
}
func (f *latePreconditionFlow) Destroy(context.Context, *workflow.DestroyContext) error { return nil }

func TestAdmittedCreatePreconditionReleasesCgroupBeforeReturning(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	db, err := utils.NewCubeStoreExt(filepath.Join(t.TempDir(), "db"), "meta.db", 4, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	p := &CgPlugin{config: &Config{}, overhead: &OverheadConfig{}, db: db,
		pool: newBaselineTestPool(t, 1, &baselineTestHandle{created: true})}
	e := &workflow.Engine{}
	e.AddFlow("create", &workflow.Workflow{Name: "create", Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{
			{Name: "allocate", Actions: []workflow.Flow{p}},
			{Name: "fail", Actions: []workflow.Flow{&latePreconditionFlow{p, t}}},
		}})
	e.AddFlow("destroy", &workflow.Workflow{Name: "destroy", Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{{Name: "release", Actions: []workflow.Flow{p}}}})
	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "failed"}, Failover: true,
		ReqInfo: &cubebox.RunCubeSandboxRequest{InstanceType: cubebox.InstanceType_cubebox.String(),
			Containers: []*cubebox.ContainerConfig{{Name: "main", Resources: &cubebox.Resource{Cpu: "1", Mem: "2Gi"}}}},
		ReserveResources: func(*cubeboxstore.ResourceWithOverHead) error { return nil },
	}
	ctx := CubeLog.WithRequestTrace(namespaces.WithNamespace(context.Background(), "default"), &CubeLog.RequestTrace{RequestID: "admitted-failure"})
	err = e.Create(ctx, opts)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_PreConditionFailed), "%v", err)
	_, err = db.Get(bucket, opts.SandboxID)
	require.ErrorIs(t, err, utils.ErrorKeyNotFound)
	require.Len(t, p.pool.pendingSet, 1, "the allocated cgroup must be returned before the admission lease can be released")
}

func TestAdmittedCreateRequiresRollbackBeforeAllocation(t *testing.T) {
	e := &workflow.Engine{}
	opts := &workflow.CreateContext{ReserveResources: func(*cubeboxstore.ResourceWithOverHead) error { return nil }}
	err := e.Create(context.Background(), opts)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_InvalidParamFormat))
	require.Nil(t, opts.CgroupInfo)
}
