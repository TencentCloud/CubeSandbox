// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package cubelet provides the interface for the cube-master to interact with the cube-node.
package cubelet

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagesv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
)

func Destroy(ctx context.Context, calleeEp string,
	req *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
	return DestroyWithTimeout(ctx, calleeEp, req,
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
}

// DestroyWithTimeout is Destroy with an explicit RPC deadline. Pause post-
// snapshot cleanup uses a longer budget under concurrent load.
func DestroyWithTimeout(ctx context.Context, calleeEp string,
	req *cubebox.DestroyCubeSandboxRequest, timeout time.Duration) (*cubebox.DestroyCubeSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	if timeout <= 0 {
		timeout = time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec) * time.Second
	}
	rpcCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.Destroy(telemetry.InjectGRPC(telemetry.DetachTrace(rpcCtx, ctx)), req)
}

func Create(ctx context.Context, calleeEp string,
	req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	return CreatePrepared(ctx, calleeEp, req, nil)
}

// CreatePrepared runs admission after connection acquisition but before the
// RPC, so a local connection failure never strands a reservation.
func CreatePrepared(ctx context.Context, calleeEp string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	if admit != nil {
		if err := admit(); err != nil {
			return nil, err
		}
	}
	c := cubebox.NewCubeboxMgrClient(conn.Value())

	return c.Create(telemetry.InjectGRPC(ctx), req)
}

func AppSnapshot(ctx context.Context, calleeEp string,
	req *cubebox.AppSnapshotRequest) (*cubebox.AppSnapshotResponse, error) {

	rpcCtx, cancel := appSnapshotContext(ctx,
		config.GetConfig().CubeletConf.AppSnapshotTimeoutInSec)
	defer cancel()

	conn, err := grpcconn.GetWorkerConn(rpcCtx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.AppSnapshot(telemetry.InjectGRPC(rpcCtx), req)
}

func appSnapshotContext(ctx context.Context, timeoutInSec int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(timeoutInSec)*time.Second)
}

func CommitSandbox(ctx context.Context, calleeEp string,
	req *cubebox.CommitSandboxRequest) (*cubebox.CommitSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.CommitSandbox(telemetry.InjectGRPC(ctx), req)
}

func RollbackSandbox(ctx context.Context, calleeEp string,
	req *cubebox.RollbackSandboxRequest) (*cubebox.RollbackSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.RollbackSandbox(telemetry.InjectGRPC(ctx), req)
}

func CleanupTemplate(ctx context.Context, calleeEp string,
	req *cubebox.CleanupTemplateRequest) (*cubebox.CleanupTemplateResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.CleanupTemplate(ctx, req)
}

func ListSandboxSnapshots(ctx context.Context, calleeEp string,
	req *cubebox.ListSandboxSnapshotsRequest) (*cubebox.ListSandboxSnapshotsResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.ListSandboxSnapshots(ctx, req)
}

func ListLocalSnapshots(ctx context.Context, calleeEp string,
	req *cubebox.ListLocalSnapshotsRequest) (*cubebox.ListLocalSnapshotsResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.ListLocalSnapshots(ctx, req)
}

func GetLocalSnapshot(ctx context.Context, calleeEp string,
	req *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.GetLocalSnapshot(ctx, req)
}

// SnapshotStatus is Cubelet's upload query. CubeMaster calls this from the
// background inprogress reconciler, not on the Pause／Commit hot path.
func SnapshotStatus(ctx context.Context, calleeEp string,
	req *snapshotv1.StatusRequest) (*snapshotv1.StatusResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := snapshotv1.NewSnapshotClient(conn.Value())
	return c.Status(ctx, req)
}

func GetStorageMetrics(ctx context.Context, calleeEp string,
	req *cubebox.GetStorageMetricsRequest) (*cubebox.GetStorageMetricsResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.GetStorageMetrics(ctx, req)
}

// GetSandboxEvents fetches events from the Cubelet owning the sandbox.
func GetSandboxEvents(ctx context.Context, calleeEp string,
	req *cubebox.GetSandboxEventsRequest) (*cubebox.GetSandboxEventsResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	ctx, cancel := context.WithTimeout(ctx,
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
	defer cancel()

	return c.GetSandboxEvents(ctx, req)
}

func listContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec) * time.Second
	}
	return context.WithTimeout(ctx, timeout)
}

// ListWithTimeout queries Cubelet with an RPC deadline derived from ctx and
// bounded by timeout so bounded probes (such as stale-pause and reroute
// checks) honor caller cancellation and deadlines without altering List's
// detached timeout behavior for other callers.
func ListWithTimeout(ctx context.Context, calleeEp string,
	req *cubebox.ListCubeSandboxRequest, timeout time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
	rpcCtx, cancel := listContext(ctx, timeout)
	defer cancel()
	conn, err := grpcconn.GetWorkerConn(rpcCtx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	return c.List(rpcCtx, req)
}

func List(ctx context.Context, calleeEp string,
	req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	// Keep existing List callers detached from parent cancellation/deadline while preserving trace/metadata.
	return ListWithTimeout(context.WithoutCancel(ctx), calleeEp, req,
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
}

func CreateImage(ctx context.Context, calleeEp string,
	req *imagesv1.CreateImageRequest) (*imagesv1.CreateImageRequestResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := imagesv1.NewImagesClient(conn.Value())
	// Node RPCs keep an independent deadline so caller cancellation does not interrupt a pull.
	rpcCtx, cancel := context.WithTimeout(context.Background(),
		time.Duration(config.GetConfig().CubeletConf.CreateImageTimeoutInSec)*time.Second)
	defer cancel()

	return c.CreateImage(telemetry.InjectGRPC(telemetry.DetachTrace(rpcCtx, ctx)), req)
}

func DeleteImage(ctx context.Context, calleeEp string, req *imagesv1.DestroyImageRequest) (*imagesv1.DestroyImageResponse,
	error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := imagesv1.NewImagesClient(conn.Value())
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(config.GetConfig().CubeletConf.CreateImageTimeoutInSec)*time.Second)
	defer cancel()
	return c.DestroyImage(ctx, req)
}

func GetCubeletAddr(hostIP string) string {
	return strings.Join([]string{hostIP,
		strconv.Itoa(config.GetConfig().CubeletConf.Grpc.GrpcPort)}, ":")
}

func Update(ctx context.Context, calleeEp string,
	req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
	return UpdateWithTimeout(ctx, calleeEp, req,
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
}

// UpdateWithTimeout is Update with an explicit RPC deadline. Pause uses a longer
// budget so Master waits for Cubelet; on expiry Master must not abort/cleanup
// in-flight Cubelet work.
func UpdateWithTimeout(ctx context.Context, calleeEp string,
	req *cubebox.UpdateCubeSandboxRequest, timeout time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	if timeout <= 0 {
		timeout = time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec) * time.Second
	}
	// The RPC keeps an independent deadline so a client timeout does not abort
	// Cubelet's in-flight pause; only the caller's trace rides along.
	rpcCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.Update(telemetry.InjectGRPC(telemetry.DetachTrace(rpcCtx, ctx)), req)
}

func Exec(ctx context.Context, calleeEp string,
	req *cubebox.ExecCubeSandboxRequest) (*cubebox.ExecCubeSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
	defer cancel()
	return c.Exec(ctx, req)
}
