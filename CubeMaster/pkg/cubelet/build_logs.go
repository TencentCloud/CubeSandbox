// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubelet

import (
	"context"
	"errors"
	"io"

	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type buildObserverKey struct{}

// WithBuildObserver opts a template job into the streaming RPC. Older
// Cubelets are tried through the unary API only before acknowledgement.
func WithBuildObserver(ctx context.Context, observe func(string, string)) context.Context {
	return context.WithValue(ctx, buildObserverKey{}, observe)
}

func snapshotWithObserver(ctx context.Context, client pb.CubeboxMgrClient, req *pb.AppSnapshotRequest, observe func(string, string)) (*pb.AppSnapshotResponse, error) {
	stream, err := client.AppSnapshotWithLogs(ctx, req)
	frame, legacy, err := receiveBuildResult(stream, err, observe)
	if legacy {
		return client.AppSnapshot(ctx, req)
	}
	if err == nil && frame.GetResult() == nil {
		return nil, errors.New("missing snapshot result")
	}
	return frame.GetResult(), err
}

func commitWithObserver(ctx context.Context, client pb.CubeboxMgrClient, req *pb.CommitSandboxRequest, observe func(string, string)) (*pb.CommitSandboxResponse, error) {
	stream, err := client.CommitSandboxWithLogs(ctx, req)
	frame, legacy, err := receiveBuildResult(stream, err, observe)
	if legacy {
		return client.CommitSandbox(ctx, req)
	}
	if err == nil && frame.GetCommitResult() == nil {
		return nil, errors.New("missing commit result")
	}
	return frame.GetCommitResult(), err
}

// Only an unsupported method before acknowledgement permits a unary retry.
func receiveBuildResult(stream pb.CubeboxMgr_AppSnapshotWithLogsClient, err error, observe func(string, string)) (*pb.BuildLogFrame, bool, error) {
	received := false
	for err == nil {
		var frame *pb.BuildLogFrame
		frame, err = stream.Recv()
		if err != nil {
			break
		}
		received = true
		if frame.Result != nil || frame.CommitResult != nil {
			return frame, false, nil
		}
		observe(frame.Stream, frame.Code)
	}
	if !received && status.Code(err) == codes.Unimplemented {
		observe("", "legacy")
		return nil, true, nil
	}
	if errors.Is(err, io.EOF) {
		return nil, false, errors.New("snapshot stream ended without a result")
	}
	return nil, false, err
}
