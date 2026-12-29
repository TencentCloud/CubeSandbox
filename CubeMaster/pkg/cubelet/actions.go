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
	"google.golang.org/grpc/metadata"
)

const (
	// BuildJobIDMetadataKey carries the template build job_id across gRPC calls
	// from CubeMaster to Cubelet so component logs can be correlated by job_id.
	BuildJobIDMetadataKey = cubebox.BuildJobMetadata

	// appSnapshotProbeHeadroom reserves time above a container's declared probe
	// budget so Cubelet can finish returning the concrete probe failure instead
	// of CubeMaster cutting the RPC off with a bare context deadline exceeded.
	appSnapshotProbeHeadroom = 30 * time.Second

	// maxAppSnapshotProbeExtension caps probe-driven RPC timeout extension so a
	// misconfigured oversized Probe.TimeoutMs cannot hang CubeMaster workers.
	maxAppSnapshotProbeExtension = 15 * time.Minute
)

// WithBuildJobID attaches jobID to outgoing gRPC metadata when non-empty and
// not already present on ctx.
func WithBuildJobID(ctx context.Context, jobID string) context.Context {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return ctx
	}
	if md, ok := metadata.FromOutgoingContext(ctx); ok && len(md.Get(BuildJobIDMetadataKey)) > 0 {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, BuildJobIDMetadataKey, jobID)
}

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

	rpcCtx, cancel := appSnapshotContextForRequest(ctx,
		config.GetConfig().CubeletConf.AppSnapshotTimeoutInSec, req)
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

func appSnapshotContextForRequest(ctx context.Context, timeoutInSec int, req *cubebox.AppSnapshotRequest) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, appSnapshotTimeout(timeoutInSec, req))
}

// appSnapshotTimeout returns the configured AppSnapshot RPC timeout, extended
// when the combined readiness probe budgets across containers plus headroom
// exceed it (Cubelet probes containers sequentially).
func appSnapshotTimeout(timeoutInSec int, req *cubebox.AppSnapshotRequest) time.Duration {
	base := time.Duration(timeoutInSec) * time.Second
	var totalProbe time.Duration
	for _, ctr := range req.GetCreateRequest().GetContainers() {
		p := ctr.GetProbe()
		if p == nil || p.GetProbeHandler() == nil || p.GetTimeoutMs() <= 0 {
			continue
		}
		budget := time.Duration(p.GetTimeoutMs()) * time.Millisecond
		if p.GetInitialDelayMs() > 0 {
			budget += time.Duration(p.GetInitialDelayMs()) * time.Millisecond
		}
		totalProbe += budget
	}
	if totalProbe > 0 {
		needed := totalProbe + appSnapshotProbeHeadroom
		maxAllowed := maxAppSnapshotProbeExtension
		if base > maxAllowed {
			maxAllowed = base
		}
		if needed > maxAllowed {
			needed = maxAllowed
		}
		if needed > base {
			return needed
		}
	}
	return base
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

// ConvertPackage copies one template or user snapshot onto another backend.
// The caller owns the timeout on ctx.
func ConvertPackage(ctx context.Context, calleeEp string,
	req *snapshotv1.ConvertRequest) (*snapshotv1.ConvertResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := snapshotv1.NewSnapshotClient(conn.Value())
	return c.Convert(telemetry.InjectGRPC(ctx), req)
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

func GetTemplateBuildLogs(ctx context.Context, calleeEp string,
	req *cubebox.GetTemplateBuildLogsRequest) (*cubebox.GetTemplateBuildLogsResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	ctx, cancel := context.WithTimeout(ctx,
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
	defer cancel()

	return c.GetTemplateBuildLogs(ctx, req)
}

func List(ctx context.Context, calleeEp string,
	req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := cubebox.NewCubeboxMgrClient(conn.Value())
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(config.GetConfig().CubeletConf.CommonTimeoutInsec)*time.Second)
	defer cancel()
	return c.List(ctx, req)
}

func CreateImage(ctx context.Context, calleeEp string,
	req *imagesv1.CreateImageRequest) (*imagesv1.CreateImageRequestResponse, error) {
	// Ordinary pulls have an independent deadline.
	return createImage(ctx, context.Background(), calleeEp, req)
}

// CreateImageWithContext respects both the build owner and node deadlines.
// Publishing the first replicas does not end the build context.
func CreateImageWithContext(ctx context.Context, calleeEp string, req *imagesv1.CreateImageRequest) (*imagesv1.CreateImageRequestResponse, error) {
	return createImage(ctx, ctx, calleeEp, req)
}

func createImage(ctx, parent context.Context, calleeEp string, req *imagesv1.CreateImageRequest) (*imagesv1.CreateImageRequestResponse, error) {
	conn, err := grpcconn.GetWorkerConn(ctx, calleeEp)
	if err != nil {
		return nil, ret.Err(errorcode.ErrorCode_ConnHostFailed, err.Error())
	}
	defer conn.Close()
	c := imagesv1.NewImagesClient(conn.Value())
	rpcCtx, cancel := context.WithTimeout(parent,
		time.Duration(config.GetConfig().CubeletConf.CreateImageTimeoutInSec)*time.Second)
	defer cancel()

	detached := telemetry.DetachTrace(rpcCtx, ctx)
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		detached = metadata.NewOutgoingContext(detached, md.Copy())
	}
	return c.CreateImage(telemetry.InjectGRPC(detached), req)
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
