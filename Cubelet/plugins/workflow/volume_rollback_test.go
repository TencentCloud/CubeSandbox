// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

type volumeRollbackFlow struct {
	stubFlow
	createErr error
	receipts  chan<- *CreateContext
}

func (f volumeRollbackFlow) Create(_ context.Context, opts *CreateContext) error {
	opts.PluginVolumeIDs = []string{"vol-a"}
	return f.createErr
}

func (f volumeRollbackFlow) Destroy(_ context.Context, opts *DestroyContext) error {
	if opts.CreateVolumeRollback != nil {
		opts.CreateVolumeRollback.PluginVolumeRollback = []VolumeRefEvent{}
	}
	f.receipts <- opts.CreateVolumeRollback
	return nil
}

func TestCreateVolumeRollbackCompletesBeforeFailureReply(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	failure := errors.New("create failed after attaching the volume")
	receipts := make(chan *CreateContext, 1)
	e := newScopeEngine(flow_create)
	e.workflows[flow_create].AppendStep(&Step{Name: "attach", Actions: []Flow{
		volumeRollbackFlow{stubFlow: stubFlow{id: "attach"}, createErr: failure},
	}})
	destroy := newScopeEngine(flow_destroy).workflows[flow_destroy]
	destroy.AppendStep(&Step{Name: "detach", Actions: []Flow{
		volumeRollbackFlow{stubFlow: stubFlow{id: "detach"}, receipts: receipts},
	}})
	e.AddFlow(flow_destroy, destroy)

	opts := &CreateContext{BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "failed"}, Failover: true}
	err = e.Create(namespaces.WithNamespace(tracedCtx(), "default"), opts)
	require.ErrorIs(t, err, failure)
	select {
	case got := <-receipts:
		require.Same(t, opts, got)
		require.NotNil(t, opts.PluginVolumeRollback)
	default:
		t.Fatal("create returned before volume rollback completed")
	}
}

type envdFailureFlow struct {
	stubFlow
	receipts chan *DestroyContext
}

func (f envdFailureFlow) Create(_ context.Context, opts *CreateContext) error {
	opts.ForceSynchronousRollback = true
	return errors.New("envd init failed")
}
func (f envdFailureFlow) Destroy(_ context.Context, opts *DestroyContext) error {
	f.receipts <- opts
	return nil
}

func TestEnvdFailureUsesCompleteCreateRollback(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	for _, tc := range []struct {
		name                         string
		failover, restart, tombstone bool
	}{
		{"normal", true, false, false}, {"disabled failover", false, false, false},
		{"restart", false, true, false}, {"same node resume", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipts := make(chan *DestroyContext, 1)
			e := newScopeEngine(flow_create)
			e.workflows[flow_create].AppendStep(&Step{Name: "envd-init", Actions: []Flow{envdFailureFlow{stubFlow: stubFlow{id: "envd-init"}}}})
			destroy := newScopeEngine(flow_destroy).workflows[flow_destroy]
			destroy.AppendStep(&Step{Name: "rollback", Actions: []Flow{envdFailureFlow{stubFlow: stubFlow{id: "rollback"}, receipts: receipts}}})
			e.AddFlow(flow_destroy, destroy)
			opts := &CreateContext{BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "failed-envd"}, Failover: tc.failover, IsRestart: tc.restart}
			if tc.tombstone {
				opts.PausedTombstone = &cubeboxstore.CubeBox{}
				opts.PausedTombstoneGuard = &PausedTombstoneGuard{}
			}
			err = e.Create(namespaces.WithNamespace(tracedCtx(), "default"), opts)
			require.ErrorContains(t, err, "envd init failed")
			select {
			case got := <-receipts:
				require.True(t, got.IsRollBack)
				require.Equal(t, tc.restart, got.IsRestartDestroy)
				require.Same(t, opts.PausedTombstone, got.RestorePausedTombstone)
				require.Same(t, opts.PausedTombstoneGuard, got.PausedTombstoneGuard)
			default:
				t.Fatal("failure reply preceded rollback")
			}
		})
	}
}

type blockedResumeRollbackFlow struct {
	stubFlow
	entered, release, finished chan struct{}
}

func (f blockedResumeRollbackFlow) Create(context.Context, *CreateContext) error {
	return errors.New("cross node restore failed")
}
func (f blockedResumeRollbackFlow) Destroy(context.Context, *DestroyContext) error {
	close(f.entered)
	<-f.release
	close(f.finished)
	return nil
}
func TestCrossNodePauseRollbackFinishesBeforeReply(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	f := blockedResumeRollbackFlow{stubFlow: stubFlow{id: "resume"}, entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
	release := sync.OnceFunc(func() { close(f.release) })
	t.Cleanup(release)
	e := newScopeEngine(flow_create)
	e.workflows[flow_create].AppendStep(&Step{Name: "restore", Actions: []Flow{f}})
	destroy := newScopeEngine(flow_destroy).workflows[flow_destroy]
	destroy.AppendStep(&Step{Name: "cleanup", Actions: []Flow{f}})
	e.AddFlow(flow_destroy, destroy)
	opts := &CreateContext{BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "cross-node"}, Failover: true, ReqInfo: &pb.RunCubeSandboxRequest{Annotations: map[string]string{constants.MasterAnnotationPauseSnapshotID: "pause-cross"}}}
	done := make(chan error, 1)
	go func() { done <- e.Create(namespaces.WithNamespace(tracedCtx(), "default"), opts) }()
	select {
	case <-f.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("rollback not entered")
	}
	select {
	case <-done:
		release()
		t.Fatal("failure returned while rollback was still running")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "cross node restore failed")
	case <-time.After(5 * time.Second):
		t.Fatal("create did not return after rollback")
	}
	select {
	case <-f.finished:
	default:
		t.Fatal("rollback unfinished")
	}
}
