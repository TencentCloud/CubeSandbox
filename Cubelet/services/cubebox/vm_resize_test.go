// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestBuildContainerLinuxResources(t *testing.T) {
	res2G := &cubebox.Resource{Cpu: "4000m", Mem: "2048Mi"}
	res1G := &cubebox.Resource{Cpu: "4000m", Mem: "1024Mi"}
	resizeAnnos := map[string]string{
		constants.MasterAnnotationVMSnapshotCPU:      "2",
		constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
	}

	// Ordinary sandboxes only update CPU and never set Memory.Limit.
	ordinary, err := buildContainerLinuxResources(res2G)
	if err != nil {
		t.Fatalf("unexpected error for ordinary sandbox: %v", err)
	}
	if ordinary == nil || ordinary.CPU == nil || ordinary.CPU.Quota == nil || *ordinary.CPU.Quota != 400000 {
		t.Fatalf("unexpected ordinary cpu resources: %+v", ordinary)
	}
	if ordinary.Memory != nil {
		t.Fatalf("ordinary sandbox update must not set Memory.Limit: %+v", ordinary.Memory)
	}

	// Unresized templates (max_memory only) and CPU-only resizes omit Memory.Limit.
	unresized, err := buildResizedContainerLinuxResources(res2G, map[string]string{
		constants.MasterAnnotationVMMaxMemoryMB: "4096",
	})
	if err != nil || unresized == nil || unresized.Memory != nil {
		t.Fatalf("expected unresized template to omit Memory.Limit, got %+v err=%v", unresized, err)
	}
	cpuOnly, err := buildResizedContainerLinuxResources(res1G, resizeAnnos)
	if err != nil || cpuOnly == nil || cpuOnly.Memory != nil {
		t.Fatalf("expected CPU-only resize to omit Memory.Limit, got %+v err=%v", cpuOnly, err)
	}

	// Memory resize above snapshot boot memory includes Memory.Limit.
	withMem, err := buildResizedContainerLinuxResources(res2G, resizeAnnos)
	if err != nil {
		t.Fatalf("unexpected error for cpu+mem resize: %v", err)
	}
	if withMem == nil || withMem.CPU == nil || withMem.CPU.Quota == nil || *withMem.CPU.Quota != 400000 {
		t.Fatalf("unexpected cpu resources: %+v", withMem)
	}
	if withMem.Memory == nil || withMem.Memory.Limit == nil || *withMem.Memory.Limit != 2048*1024*1024 {
		t.Fatalf("unexpected memory resources: %+v", withMem)
	}
}

type fakeCgroupUpdateTask struct {
	templateHookTestTask
	updateCalls []*specs.LinuxResources
	updateErr   error
	updatePanic any
	events      *[]string
}

func (t *fakeCgroupUpdateTask) Update(_ context.Context, opts ...containerd.UpdateTaskOpts) error {
	if t.events != nil {
		*t.events = append(*t.events, "update")
	}
	if t.updatePanic != nil {
		panic(t.updatePanic)
	}
	info := &containerd.UpdateTaskInfo{}
	for _, opt := range opts {
		if err := opt(context.Background(), nil, info); err != nil {
			return err
		}
	}
	if res, ok := info.Resources.(*specs.LinuxResources); ok {
		t.updateCalls = append(t.updateCalls, res)
	}
	return t.updateErr
}

func (t *fakeCgroupUpdateTask) Exec(ctx context.Context, id string, spec *specs.Process, creator cio.Creator) (containerd.Process, error) {
	if t.events != nil {
		*t.events = append(*t.events, "postStart")
	}
	return t.templateHookTestTask.Exec(ctx, id, spec, creator)
}

type fakeCgroupUpdateContainer struct {
	templateHookTestContainer
	id string
}

func (c *fakeCgroupUpdateContainer) ID() string {
	return c.id
}

func TestResizedContainerCgroupUpdatesBeforePostStartHook(t *testing.T) {
	var events []string
	proc := &templateHookTestProcess{exitCode: 0}
	task := &fakeCgroupUpdateTask{
		templateHookTestTask: templateHookTestTask{process: proc},
		events:               &events,
	}
	ci := &cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{
			ID: "ctr-resized",
			Config: &cubebox.ContainerConfig{
				Resources: &cubebox.Resource{Cpu: "4000m", Mem: "2048Mi"},
				Lifecycle: &cubebox.TemplateLifecycleCommands{
					PostStart: []string{"/bin/sh", "-c", "alloc-1200mb"},
				},
			},
		},
		Container: &fakeCgroupUpdateContainer{
			templateHookTestContainer: templateHookTestContainer{task: task},
			id:                        "ctr-resized",
		},
	}
	sb := &cubeboxstore.CubeBox{
		Metadata: cubeboxstore.Metadata{
			ID: "sb-resized",
			Annotations: map[string]string{
				constants.MasterAnnotationVMSnapshotCPU:      "2",
				constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
			},
		},
	}
	ctx := namespaces.WithNamespace(context.Background(), "default")
	opts := &workflow.CreateContext{ReqInfo: &cubebox.RunCubeSandboxRequest{
		InstanceType: cubebox.InstanceType_cubebox.String(),
		Annotations:  map[string]string{constants.MasterAnnotationAppSnapshotTemplateID: "tpl-resize"},
	}}
	budget := templatePostStartTimeout

	l := &local{}
	param := createContainerParam{ci: ci, ctxTmp: ctx, cntrReq: ci.Config}
	if err := l.finishStartedContainer(ctx, param, opts, sb, true, &budget); err != nil {
		t.Fatalf("finishStartedContainer failed: %v", err)
	}
	if len(events) != 2 || events[0] != "update" || events[1] != "postStart" {
		t.Fatalf("expected cgroup update before postStart hook, got order %v", events)
	}
	if len(task.updateCalls) != 1 || task.updateCalls[0].Memory == nil || task.updateCalls[0].Memory.Limit == nil ||
		*task.updateCalls[0].Memory.Limit != 2048*1024*1024 {
		t.Fatalf("expected memory limit update to 2048Mi before postStart, got %+v", task.updateCalls)
	}
	if task.updateCalls[0].CPU == nil || task.updateCalls[0].CPU.Quota == nil || *task.updateCalls[0].CPU.Quota != 400000 {
		t.Fatalf("expected cpu quota update to 400000 before postStart, got %+v", task.updateCalls)
	}
}

func TestContainerCgroupUpdateFailuresAreSandboxScoped(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "default")
	memResizeAnnos := map[string]string{
		constants.MasterAnnotationVMSnapshotCPU:      "2",
		constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
	}
	newContainer := func(task containerd.Task, taskErr error) *cubeboxstore.Container {
		return &cubeboxstore.Container{
			Metadata: cubeboxstore.Metadata{
				ID:     "ctr-1",
				Config: &cubebox.ContainerConfig{Resources: &cubebox.Resource{Cpu: "4000m", Mem: "2048Mi"}},
			},
			Container: &fakeCgroupUpdateContainer{
				templateHookTestContainer: templateHookTestContainer{task: task, taskErr: taskErr},
				id:                        "ctr-1",
			},
		}
	}

	// Sync path fails on missing task or update error (sandbox-scoped error).
	if err := updateCgroupSync(ctx, newContainer(nil, errdefs.ErrNotFound), memResizeAnnos); err == nil {
		t.Fatalf("expected updateCgroupSync to fail on missing task")
	}
	failingTask := &fakeCgroupUpdateTask{updateErr: errors.New("cgroup write EPERM")}
	if err := updateCgroupSync(ctx, newContainer(failingTask, nil), memResizeAnnos); err == nil {
		t.Fatalf("expected updateCgroupSync to return update error")
	}

	// CPU-only resize keeps Memory nil on sync update.
	cpuOnlyTask := &fakeCgroupUpdateTask{}
	cpuOnlyCtr := newContainer(cpuOnlyTask, nil)
	cpuOnlyCtr.Config.Resources.Mem = "1024Mi"
	if err := updateCgroupSync(ctx, cpuOnlyCtr, memResizeAnnos); err != nil {
		t.Fatalf("unexpected cpu-only sync update error: %v", err)
	}
	if len(cpuOnlyTask.updateCalls) != 1 || cpuOnlyTask.updateCalls[0].Memory != nil {
		t.Fatalf("expected cpu-only resize to omit Memory.Limit, got %+v", cpuOnlyTask.updateCalls)
	}

	// Async path for ordinary sandboxes omits Memory.Limit and never terminates
	// the daemon on NotFound, Update error, or panic.
	ordinaryRes, err := buildContainerLinuxResources(newContainer(nil, nil).Config.GetResources())
	if err != nil || ordinaryRes == nil || ordinaryRes.Memory != nil {
		t.Fatalf("expected CPU-only resources for ordinary sandbox, got %+v err=%v", ordinaryRes, err)
	}
	runAsyncContainerCgroupUpdate(ctx, newContainer(nil, errdefs.ErrNotFound), ordinaryRes)
	runAsyncContainerCgroupUpdate(ctx, newContainer(&fakeCgroupUpdateTask{updateErr: errors.New("boom")}, nil), ordinaryRes)
	runAsyncContainerCgroupUpdate(ctx, newContainer(&fakeCgroupUpdateTask{updatePanic: "unexpected panic"}, nil), ordinaryRes)
}

func TestCanUseIncrementalMemoryBase(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "base-mem")
	if err := os.WriteFile(tmp, make([]byte, 4096), 0600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	base := &storage.CowSnapshotObject{DevPath: tmp}
	if canUseIncrementalMemoryBase(base, 8192) {
		t.Fatalf("expected smaller base file to be rejected for incremental snapshot")
	}
	if base.SizeBytes != 4096 {
		t.Fatalf("expected SizeBytes to be populated via stat, got %d", base.SizeBytes)
	}
	if !canUseIncrementalMemoryBase(&storage.CowSnapshotObject{DevPath: tmp}, 4096) {
		t.Fatalf("expected matching base file size to be accepted for incremental snapshot")
	}
	if !canUseIncrementalMemoryBase(&storage.CowSnapshotObject{SizeBytes: 8192}, 4096) {
		t.Fatalf("expected aligned larger base size to be accepted for incremental snapshot")
	}
	if canUseIncrementalMemoryBase(&storage.CowSnapshotObject{SizeBytes: 1024}, 2048) {
		t.Fatalf("expected smaller SizeBytes to be rejected")
	}
}

func TestNeedsSyncCgroupUpdate(t *testing.T) {
	if needsSyncCgroupUpdate(nil) {
		t.Fatalf("expected nil annotations to return false")
	}
	if needsSyncCgroupUpdate(map[string]string{
		constants.MasterAnnotationVMMaxCPU:      "8",
		constants.MasterAnnotationVMMaxMemoryMB: "4096",
	}) {
		t.Fatalf("expected unresized template max limits alone to return false")
	}
	if !needsSyncCgroupUpdate(map[string]string{constants.MasterAnnotationVMSnapshotCPU: "2"}) {
		t.Fatalf("expected snapshot_cpu annotation to return true")
	}
	if !needsSyncCgroupUpdate(map[string]string{constants.MasterAnnotationVMSnapshotMemoryMB: "1024"}) {
		t.Fatalf("expected snapshot_memory_mb annotation to return true")
	}
}

func TestStripRestartVMSnapshotAnnotations(t *testing.T) {
	req := &cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{
			constants.MasterAnnotationVMMaxCPU:           "8",
			constants.MasterAnnotationVMMaxMemoryMB:      "4096",
			constants.MasterAnnotationVMSnapshotCPU:      "2",
			constants.MasterAnnotationVMSnapshotMemoryMB: "1024",
		},
	}
	stripRestartVMSnapshotAnnotations(req)
	if _, ok := req.Annotations[constants.MasterAnnotationVMSnapshotCPU]; ok {
		t.Fatalf("expected snapshot_cpu to be cleared on restart")
	}
	if _, ok := req.Annotations[constants.MasterAnnotationVMSnapshotMemoryMB]; ok {
		t.Fatalf("expected snapshot_memory_mb to be cleared on restart")
	}
	if req.Annotations[constants.MasterAnnotationVMMaxCPU] != "8" ||
		req.Annotations[constants.MasterAnnotationVMMaxMemoryMB] != "4096" {
		t.Fatalf("expected max hotplug limits to be preserved: %+v", req.Annotations)
	}
}
