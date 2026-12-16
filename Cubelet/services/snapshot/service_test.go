// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package snapshot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	api "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStatusXFSHasNoRemoteUpload(t *testing.T) {
	t.Parallel()
	s := &service{}
	rsp, err := s.Status(context.Background(), &api.StatusRequest{
		RequestId:  "r1",
		SnapshotId: "snap-1",
		Backend:    "xfs",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetRemoteReady() {
		t.Fatal("xfs must not be remote_ready")
	}
	if rsp.GetState() != cow.RemoteStatePending {
		t.Fatalf("state=%q", rsp.GetState())
	}
	if rsp.GetBackend() != cow.BackendXFS {
		t.Fatalf("backend=%q", rsp.GetBackend())
	}
}

func TestBatchStatusPreservesOrderAndSkipsNil(t *testing.T) {
	t.Parallel()
	s := &service{}
	rsp, err := s.BatchStatus(context.Background(), &api.BatchStatusRequest{
		RequestId: "r-batch",
		Items: []*api.StatusQuery{
			{SnapshotId: "snap-a", Backend: "xfs"},
			nil,
			{SnapshotId: "snap-b", Backend: "xfs"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetRequestId() != "r-batch" {
		t.Fatalf("request_id=%q", rsp.GetRequestId())
	}
	if len(rsp.GetItems()) != 2 {
		t.Fatalf("items=%d", len(rsp.GetItems()))
	}
	if rsp.GetItems()[0].GetSnapshotId() != "snap-a" || rsp.GetItems()[1].GetSnapshotId() != "snap-b" {
		t.Fatalf("items=%v", rsp.GetItems())
	}
}

func TestStatusCubestorWithoutStoreLeavesStateUnset(t *testing.T) {
	t.Parallel()
	s := &service{}
	rsp, err := s.Status(context.Background(), &api.StatusRequest{
		RequestId:  "r1",
		SnapshotId: "snap-1",
		Backend:    "cubestor",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetBackend() != cow.BackendCubestor {
		t.Fatalf("backend=%q", rsp.GetBackend())
	}
	if rsp.GetRemoteReady() {
		t.Fatal("cubestor without store must not be remote_ready")
	}
	if rsp.GetState() != "" {
		t.Fatalf("store error must leave state unset, got %q", rsp.GetState())
	}
	if rsp.GetMessage() == "" {
		t.Fatal("expected an error message")
	}
}

func TestStatusUnsupportedBackendLeavesStateUnset(t *testing.T) {
	t.Parallel()
	s := &service{}
	rsp, err := s.Status(context.Background(), &api.StatusRequest{
		RequestId:  "r1",
		SnapshotId: "snap-1",
		Backend:    "bogus",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetState() != "" {
		t.Fatalf("unsupported backend must leave state unset, got %q", rsp.GetState())
	}
	if rsp.GetRemoteReady() {
		t.Fatal("unsupported backend must not be remote_ready")
	}
}

func fakeUploadStatus(t *testing.T, states ...string) *int {
	t.Helper()
	calls := 0
	prev := snapshotUploadStatus
	snapshotUploadStatus = func(_ context.Context, _, id string) (*cow.RemoteStatus, error) {
		st := states[min(calls, len(states)-1)]
		calls++
		return &cow.RemoteStatus{SnapshotID: id, State: st}, nil
	}
	t.Cleanup(func() { snapshotUploadStatus = prev })
	return &calls
}

func TestStatusWaitReadyReturnsOnceSettled(t *testing.T) {
	calls := fakeUploadStatus(t, cow.RemoteStateRunning, cow.RemoteStateRunning, cow.RemoteStateReady)
	start := time.Now()
	rsp, err := (&service{}).Status(context.Background(), &api.StatusRequest{
		SnapshotId: "snap-1", Backend: "jfs", WaitReadyMs: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetState() != cow.RemoteStateReady || !rsp.GetRemoteReady() {
		t.Fatalf("state=%q remote_ready=%v", rsp.GetState(), rsp.GetRemoteReady())
	}
	if *calls != 3 {
		t.Fatalf("calls=%d", *calls)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("held for %s after the upload settled", d)
	}
}

func TestStatusWaitReadyGivesUpAtDeadline(t *testing.T) {
	fakeUploadStatus(t, cow.RemoteStateRunning)
	rsp, err := (&service{}).Status(context.Background(), &api.StatusRequest{
		SnapshotId: "snap-1", Backend: "jfs", WaitReadyMs: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetState() != cow.RemoteStateRunning {
		t.Fatalf("state=%q", rsp.GetState())
	}
}

func TestStatusWithoutWaitAnswersAtOnce(t *testing.T) {
	calls := fakeUploadStatus(t, cow.RemoteStateRunning)
	rsp, err := (&service{}).Status(context.Background(), &api.StatusRequest{SnapshotId: "snap-1", Backend: "jfs"})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetState() != cow.RemoteStateRunning || *calls != 1 {
		t.Fatalf("state=%q calls=%d", rsp.GetState(), *calls)
	}
	rsp, err = (&service{}).Status(context.Background(), &api.StatusRequest{SnapshotId: "snap-1", Backend: "xfs", WaitReadyMs: 10000})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetState() != cow.RemoteStatePending || *calls != 1 {
		t.Fatalf("xfs state=%q calls=%d", rsp.GetState(), *calls)
	}
}

func TestConvertEnsuresSharedImageVolumeDuringConvert(t *testing.T) {
	origConvert := convertPackage
	origEnsure := convertEnsureSharedImage
	t.Cleanup(func() {
		convertPackage = origConvert
		convertEnsureSharedImage = origEnsure
	})

	var steps []string
	convertPackage = func(_ context.Context, srcBackend, srcID, dstBackend, dstID string) (*storage.SnapshotCatalogEntry, error) {
		steps = append(steps, "package:"+srcBackend+":"+srcID+"->"+dstBackend+":"+dstID)
		return &storage.SnapshotCatalogEntry{
			SnapshotID:      dstID,
			Backend:         dstBackend,
			RootfsSizeBytes: 4096,
			RootfsVol:       "tpl-" + dstID + "-rootfs",
		}, nil
	}
	var gotVol string
	var gotURL string
	convertEnsureSharedImage = func(_ context.Context, volName string, ann map[string]string) error {
		steps = append(steps, "image:"+volName)
		gotVol = volName
		gotURL = ann["cube.master.rootfs.artifact.url"]
		return nil
	}

	s := &service{}
	rsp, err := s.Convert(context.Background(), &api.ConvertRequest{
		RequestId:              "req-1",
		SourceId:               "tpl-src",
		SourceBackend:          "xfs",
		TargetId:               "tpl-dst",
		TargetBackend:          "cubestor",
		SharedImageVolume:      "img-rfs-1",
		SharedImageAnnotations: map[string]string{"cube.master.rootfs.artifact.url": "http://master/rfs-1"},
	})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if rsp.GetTargetId() != "tpl-dst" || gotVol != "img-rfs-1" || gotURL != "http://master/rfs-1" {
		t.Fatalf("unexpected result rsp=%+v gotVol=%q gotURL=%q", rsp, gotVol, gotURL)
	}
	if len(steps) != 2 || steps[0] != "package:xfs:tpl-src->cubestor:tpl-dst" || steps[1] != "image:img-rfs-1" {
		t.Fatalf("unexpected call order: %v", steps)
	}

	convertEnsureSharedImage = func(context.Context, string, map[string]string) error {
		return errors.New("download failed")
	}
	_, err = s.Convert(context.Background(), &api.ConvertRequest{
		SourceId:          "tpl-src",
		SourceBackend:     "xfs",
		TargetId:          "tpl-dst",
		TargetBackend:     "cubestor",
		SharedImageVolume: "img-rfs-1",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err=%v, want FailedPrecondition", err)
	}
}
