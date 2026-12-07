// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/createid"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func admissionOpts(id string, resume bool) *workflow.CreateContext {
	req := resumeReplaceRequest(id)
	req.Containers[0].Resources.Mem = "2Gi"
	if resume {
		req = resumeCreateRequest(id)
		req.Containers[0].Resources.Mem = "2Gi"
	}
	return &workflow.CreateContext{BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: id}, ReqInfo: req}
}

func TestAdmissionSharesCreateAndResumeCapacity(t *testing.T) {
	for _, resumeFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "create first", true: "resume first"}[resumeFirst], func(t *testing.T) {
			paused := resumableForCreateTest("paused", "1", "2Gi")
			s, _ := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{runningForCreateTest("running"), paused}, &fakeCreateFlow{}, 1, 2000, "4Gi")
			first, second := admissionOpts("new", false), admissionOpts("paused", true)
			if resumeFirst {
				first, second = second, first
			}
			release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), first)
			require.Nil(t, rejected)
			_, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), second)
			require.NotNil(t, rejected)
			want := errorcode.ErrorCode_Conflict
			if resumeFirst {
				want = errorcode.ErrorCode_HostResourcesNotEnough
			}
			require.Equal(t, want, rejected.RetCode)
			release()
			release, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), second)
			require.Nil(t, rejected)
			release()
		})
	}
}

func TestAdmissionConcurrentCreatesAndResumes(t *testing.T) {
	paused := resumableForCreateTest("paused", "1", "2Gi")
	s, _ := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{paused}, &fakeCreateFlow{}, 1, 1000, "2Gi")
	start := make(chan struct{})
	type result struct {
		release  func()
		rejected *errorcode.Ret
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, opts := range []*workflow.CreateContext{admissionOpts("new", false), admissionOpts("paused", true)} {
		wg.Add(1)
		go func(opts *workflow.CreateContext) {
			defer wg.Done()
			<-start
			release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), opts)
			results <- result{release, rejected}
		}(opts)
	}
	close(start)
	wg.Wait()
	close(results)
	admitted := 0
	for r := range results {
		if r.rejected == nil {
			admitted++
		}
		r.release()
	}
	require.Equal(t, 1, admitted)
}

func TestAdmissionLeaseFollowsStorePublicationAndDeletion(t *testing.T) {
	paused := resumableForCreateTest("paused", "1", "2Gi")
	s, store := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{paused}, &fakeCreateFlow{}, .5, 2000, "4Gi")
	opts := admissionOpts("paused", true)
	release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), opts)
	require.Nil(t, rejected)
	defer release()
	// The other create fits while the PAUSED row still counts half, while
	// the row is absent, and after CREATED publishes its full demand.
	for _, state := range []string{"paused", "deleted", "created"} {
		if state == "deleted" {
			store.dropRow(paused.ID)
		}
		if state == "created" {
			row := sandboxWithResourceForTest(paused.ID, cubeboxstore.Status{CreatedAt: time.Now().UnixNano()}, "1", "2Gi", 1, 0, 0)
			row.SandboxID = row.ID
			store.mu.Lock()
			store.byID[row.ID] = row
			store.list = []*cubeboxstore.CubeBox{row}
			store.mu.Unlock()
		}
		otherRelease, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("other", false))
		require.Nil(t, rejected, state)
		_, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("excess", false))
		require.NotNil(t, rejected, state)
		otherRelease()
	}
}

func TestAdmissionRefinesDemandAndOwnsRelease(t *testing.T) {
	s, _ := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 2000, "4Gi")
	opts := admissionOpts("new", false)
	release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), opts)
	require.Nil(t, rejected)
	_, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("new", false))
	require.Equal(t, errorcode.ErrorCode_TaskStateInvalid, rejected.RetCode)
	err := opts.ReserveResources(&cubeboxstore.ResourceWithOverHead{HostCpuQ: resource.MustParse("1"), HostMemQ: resource.MustParse("5Gi")})
	rerr, _ := ret.FromError(err)
	require.Equal(t, errorcode.ErrorCode_HostResourcesNotEnough, rerr.Code())
	require.Equal(t, int64(2<<30), s.cubeboxMgr.reserved["new"].memBytes, "failed refinement retains the previous lease")
	require.NoError(t, opts.ReserveResources(&cubeboxstore.ResourceWithOverHead{HostCpuQ: resource.MustParse("1"), HostMemQ: resource.MustParse("3Gi")}))
	_, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("other", false))
	require.Equal(t, errorcode.ErrorCode_HostResourcesNotEnough, rejected.RetCode)
	release()
	retryRelease, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("new", false))
	require.Nil(t, rejected)
	release()
	require.Len(t, s.cubeboxMgr.reserved, 1, "old release must not delete a retry's lease")
	require.Error(t, opts.ReserveResources(&cubeboxstore.ResourceWithOverHead{HostCpuQ: resource.MustParse("1"), HostMemQ: resource.MustParse("2Gi")}))
	retryRelease()
}

func TestAdmissionErrorsAreNotAllCapacity(t *testing.T) {
	for _, kind := range []string{"invalid request", "store read", "missing metadata", "existing ID", "stale created"} {
		t.Run(kind, func(t *testing.T) {
			s, store := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 1000, "2Gi")
			opts := admissionOpts("new", false)
			want := errorcode.ErrorCode_UpdateLocalMetaDataFailed
			switch kind {
			case "invalid request":
				opts.ReqInfo.Containers[0].Resources.Cpu = "invalid"
				want = errorcode.ErrorCode_InvalidParamFormat
			case "store read":
				store.getErr = errors.New("unavailable")
			case "missing metadata":
				row := runningForCreateTest("old")
				row.ResourceWithOverHead = nil
				store.list = []*cubeboxstore.CubeBox{row}
			case "existing ID":
				store.byID["new"] = runningForCreateTest("new")
				want = errorcode.ErrorCode_PreConditionFailed
			case "stale created":
				row := sandboxWithResourceForTest("stale", cubeboxstore.Status{CreatedAt: time.Now().Add(-time.Hour).UnixNano()}, "1", "2Gi", 1, 0, 0)
				store.list = []*cubeboxstore.CubeBox{row}
				want = errorcode.ErrorCode_HostResourcesNotEnough
			}
			_, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), opts)
			require.NotNil(t, rejected)
			require.Equal(t, want, rejected.RetCode)
		})
	}
}

func TestAdmissionCountAndFractionalMemory(t *testing.T) {
	s, _ := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 10000, "4Gi")
	q := &config.GetHostConf().Quota
	oldLimit := q.MvmLimit
	q.MvmLimit = 1
	defer func() { q.MvmLimit = oldLimit }()
	release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("one", false))
	require.Nil(t, rejected)
	_, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("two", false))
	require.Contains(t, rejected.RetMsg, "sandbox count")
	release()
	q.MvmLimit = 0
	opts := admissionOpts("fraction", false)
	opts.ReqInfo.Containers[0].Resources.Mem = "4294967297"
	_, rejected = s.cubeboxMgr.admitAndReserve(context.Background(), opts)
	require.Equal(t, errorcode.ErrorCode_HostResourcesNotEnough, rejected.RetCode, "one byte above quota must not round down")
}

func TestAdmissionResumeWithNoReleasedResources(t *testing.T) {
	paused := resumableForCreateTest("paused", "1", "2Gi")
	s, _ := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{paused}, &fakeCreateFlow{}, 0, 500, "1Gi")
	release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("paused", true))
	require.Nil(t, rejected, "unchanged resume does not increase already reserved resources even after quota reduction")
	release()
}

type admissionSnapshotStore struct {
	*storeViewCubeboxAPI
	reads int
}

func (s *admissionSnapshotStore) List() []*cubeboxstore.CubeBox {
	s.reads++
	return s.storeViewCubeboxAPI.List()
}

func TestAdmissionSamplesStoreOnce(t *testing.T) {
	s, store := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 1000, "2Gi")
	counted := &admissionSnapshotStore{storeViewCubeboxAPI: store}
	s.cubeboxMgr.cubeboxManger = counted
	release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("new", false))
	require.Nil(t, rejected)
	require.Equal(t, 1, counted.reads)
	release()
}

func TestAdmissionMixedRuntimes(t *testing.T) {
	for _, resume := range []bool{false, true} {
		for _, runtimeType := range []string{"io.containerd.runc.v2", "io.containerd.cube.v2.task"} {
			t.Run(fmt.Sprintf("resume=%t/%s", resume, runtimeType), func(t *testing.T) {
				other := runningForCreateTest("other")
				other.OciRuntime.Type = runtimeType
				other.ResourceWithOverHead = nil
				paused := resumableForCreateTest("paused", "1", "2Gi")
				s, _ := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{other, paused}, &fakeCreateFlow{}, 1, 2000, "4Gi")
				id := "new"
				if resume {
					id = "paused"
				}
				release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts(id, resume))
				defer release()
				if runtimeType == "io.containerd.runc.v2" {
					require.Nil(t, rejected, "OCI rows do not have microVM resource metadata")
				} else {
					require.NotNil(t, rejected)
					require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rejected.RetCode)
				}
			})
		}
	}
}

func TestAdmissionQuotaCacheFollowsConfiguration(t *testing.T) {
	s, _ := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 1000, "2Gi")
	first := s.cubeboxMgr.admissionLimits()
	require.Same(t, first, s.cubeboxMgr.admissionLimits())
	config.GetHostConf().Quota.Mem = "3Gi"
	next := s.cubeboxMgr.admissionLimits()
	require.NotSame(t, first, next)
	require.Equal(t, int64(3072), next.memMB)
	require.Equal(t, int64(2048), first.memMB, "a request retains one immutable quota snapshot")
}

func TestAdmissionMetadataErrorHidesStoreDetails(t *testing.T) {
	s, store := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 1000, "2Gi")
	store.getErr = errors.New("open /private/host/metadata.db: permission denied")
	_, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("new", false))
	require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rejected.RetCode)
	require.Equal(t, "resource admission unavailable: sandbox metadata could not be read or validated", rejected.RetMsg)
}

func TestAdmissionMissingPausedMetadataIsNotCapacity(t *testing.T) {
	for _, ratio := range []float64{0, 1} {
		paused := resumableForCreateTest("paused", "1", "2Gi")
		paused.ResourceWithOverHead = nil
		s, _ := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{paused}, &fakeCreateFlow{}, ratio, 2000, "4Gi")
		_, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("paused", true))
		require.NotNil(t, rejected)
		require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rejected.RetCode)
		require.Empty(t, s.cubeboxMgr.reserved)
	}
}

func TestCreateRejectsBeforeDestroyingExistingSandbox(t *testing.T) {
	flow := &fakeCreateFlow{}
	existing := runningForCreateTest("existing")
	s, store := resumeCreateService(t, existing, []*cubeboxstore.CubeBox{existing}, flow, 0, 4000, "8Gi")
	rsp, err := s.Create(context.Background(), admissionOpts("existing", false).ReqInfo)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Zero(t, flow.createCalls)
	require.Zero(t, flow.destroyCalls, "rejecting a duplicate must not destroy the existing owner")
	got, err := store.Get(context.Background(), existing.ID)
	require.NoError(t, err)
	require.Same(t, existing, got)
}

func TestAdmissionAndParameterValidationAgree(t *testing.T) {
	for _, value := range []string{"0", "1", "-1", "invalid", "999999999999999999999999"} {
		t.Run(value, func(t *testing.T) {
			opts := admissionOpts("new", false)
			c := opts.ReqInfo.Containers[0]
			c.Resources.Cpu, c.Resources.Mem = value, value
			_, admissionErr := requestDemand(opts.ReqInfo)
			paramErr := checkResource(context.Background(), c)
			if value == "0" || value == "1" {
				require.NoError(t, paramErr)
				require.NoError(t, admissionErr)
			} else {
				require.Error(t, paramErr)
				require.Error(t, admissionErr)
			}
		})
	}
}

func TestCreateRejectsBeforeWorkflowAllocation(t *testing.T) {
	flow := &fakeCreateFlow{}
	s, _ := resumeCreateService(t, nil, []*cubeboxstore.CubeBox{runningForCreateTest("full")}, flow, 0, 1000, "2Gi")
	rsp, err := s.Create(context.Background(), admissionOpts("new", false).ReqInfo)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_HostResourcesNotEnough, rsp.Ret.RetCode)
	require.Zero(t, flow.createCalls)
	require.Zero(t, flow.destroyCalls)
}

func TestCreateKeepsAssignedIDThroughWorkflow(t *testing.T) {
	flow := &fakeCreateFlow{}
	s, _ := resumeCreateService(t, nil, nil, flow, 0, 1000, "2Gi")
	var admittedID string
	flow.onCreate = func(opts *workflow.CreateContext) error {
		admittedID = opts.SandboxID
		require.NotEmpty(t, admittedID)
		require.Contains(t, s.cubeboxMgr.reserved, admittedID)
		require.NoError(t, createid.Assign(opts))
		require.Equal(t, admittedID, opts.SandboxID)
		return nil
	}
	req := resumeReplaceRequest("")
	rsp, err := s.Create(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	require.Equal(t, admittedID, rsp.SandboxID)
	require.Empty(t, s.cubeboxMgr.reserved)
}

type admissionRollbackFlow struct {
	fakeCreateFlow
	entered chan struct{}
	finish  chan struct{}
}

func (f *admissionRollbackFlow) Destroy(context.Context, *workflow.DestroyContext) error {
	close(f.entered)
	<-f.finish
	return nil
}

func TestCreateHoldsAdmissionUntilRollbackCompletes(t *testing.T) {
	for _, failure := range []error{errors.New("create failed"), ret.Err(errorcode.ErrorCode_PreConditionFailed, "late precondition failure")} {
		t.Run(failure.Error(), func(t *testing.T) {
			flow := &admissionRollbackFlow{
				fakeCreateFlow: fakeCreateFlow{createErr: failure},
				entered:        make(chan struct{}), finish: make(chan struct{}),
			}
			s, _ := resumeCreateService(t, nil, nil, flow, 0, 1000, "2Gi")
			s.engine.AddFlow("destroy", &workflow.Workflow{Name: "destroy", Limiter: semaphore.NewLimiter(1),
				Steps: []*workflow.Step{{Name: "cleanup", Actions: []workflow.Flow{flow}}}})
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = s.Create(context.Background(), admissionOpts("new", false).ReqInfo)
			}()
			select {
			case <-flow.entered:
			case <-time.After(5 * time.Second):
				close(flow.finish)
				t.Fatal("rollback was not reached")
			}
			_, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("other", false))
			select {
			case <-done:
				t.Error("Create returned before rollback finished")
			default:
			}
			close(flow.finish)
			<-done
			require.NotNil(t, rejected)
			require.Equal(t, errorcode.ErrorCode_HostResourcesNotEnough, rejected.RetCode)
			release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("new", false))
			require.Nil(t, rejected, "the failed ID can be retried after rollback")
			release()
		})
	}
}

func TestCreateAndResumeShareProductionAdmission(t *testing.T) {
	paused := resumableForCreateTest("paused", "1", "2Gi")
	entered, finish := make(chan struct{}), make(chan struct{})
	flow := &fakeCreateFlow{onCreate: func(*workflow.CreateContext) error {
		close(entered)
		<-finish
		return nil
	}}
	s, _ := resumeCreateService(t, paused, []*cubeboxstore.CubeBox{paused}, flow, 1, 1000, "2Gi")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.Create(context.Background(), admissionOpts("new", false).ReqInfo)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(finish)
		t.Fatal("create did not reach the workflow")
	}
	rsp, err := s.Create(context.Background(), resumeCreateRequest(paused.ID))
	close(finish)
	<-done
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Conflict, rsp.Ret.RetCode)
	require.Equal(t, 1, flow.createCalls, "resume must fail before allocating workflow resources")
}

func TestAdmissionCrossNodeResumeWithoutLocalRow(t *testing.T) {
	s, _ := resumeCreateService(t, nil, []*cubeboxstore.CubeBox{runningForCreateTest("full")}, &fakeCreateFlow{}, 1, 1000, "2Gi")
	_, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("remote", true))
	require.NotNil(t, rejected)
	require.Equal(t, errorcode.ErrorCode_Conflict, rejected.RetCode)
	require.Contains(t, rejected.RetMsg, "paused_resource_release_ratio")
}

func TestAdmissionOCIRowConsumesSandboxSlotOnly(t *testing.T) {
	oci := runningForCreateTest("oci")
	oci.OciRuntime.Type = "io.containerd.runc.v2"
	oci.ResourceWithOverHead = nil
	s, _ := resumeCreateService(t, nil, []*cubeboxstore.CubeBox{oci, runningForCreateTest("micro")}, &fakeCreateFlow{}, 0, 4000, "8Gi")
	q := &config.GetHostConf().Quota
	old := q.MvmLimit
	q.MvmLimit = 2
	t.Cleanup(func() { q.MvmLimit = old })
	_, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts("new", false))
	require.NotNil(t, rejected)
	require.Contains(t, rejected.RetMsg, "sandbox count")
	require.NotContains(t, rejected.RetMsg, "paused_resource_release_ratio")
}

func TestAdmissionUsesResolvedQuotaWhenUnset(t *testing.T) {
	s, _ := resumeCreateService(t, nil, nil, &fakeCreateFlow{}, 0, 0, "0")
	q := s.cubeboxMgr.admissionLimits()
	require.Positive(t, q.cpuMilli)
	require.Positive(t, q.memMB)
}

func TestCreateMarksResumeCapacityRejection(t *testing.T) {
	s, _ := resumeCreateService(t, nil, []*cubeboxstore.CubeBox{runningForCreateTest("full")}, &fakeCreateFlow{}, 1, 1000, "2Gi")
	rsp, err := s.Create(context.Background(), admissionOpts("remote", true).ReqInfo)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Conflict, rsp.Ret.RetCode)
	require.Equal(t, "true", string(rsp.ExtInfo[cubeboxpb.ExtResumeCapacityRejected]))
}

func TestAdmissionScanDoesNotRaceStoreCopy(t *testing.T) {
	row := runningForCreateTest("run")
	s, _ := resumeCreateService(t, nil, []*cubeboxstore.CubeBox{row}, &fakeCreateFlow{}, 0, 8000, "16Gi")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				release, rejected := s.cubeboxMgr.admitAndReserve(context.Background(), admissionOpts(fmt.Sprintf("n-%d-%d", i, j), false))
				if rejected == nil {
					release()
				}
				_ = row.DeepCopy()
				_ = s.cubeboxMgr.CollectAllocated()
			}
		}()
	}
	wg.Wait()
}
