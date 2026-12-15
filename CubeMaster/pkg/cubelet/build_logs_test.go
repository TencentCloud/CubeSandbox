// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubelet

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type snapshotTestStream struct {
	pb.CubeboxMgr_AppSnapshotWithLogsClient
	frames []*pb.BuildLogFrame
	err    error
}

func (s *snapshotTestStream) Recv() (*pb.BuildLogFrame, error) {
	if len(s.frames) == 0 {
		return nil, s.err
	}
	f := s.frames[0]
	s.frames = s.frames[1:]
	return f, nil
}

type snapshotTestClient struct {
	pb.CubeboxMgrClient
	stream *snapshotTestStream
	unary  int
}

func (c *snapshotTestClient) AppSnapshotWithLogs(context.Context, *pb.AppSnapshotRequest, ...grpc.CallOption) (pb.CubeboxMgr_AppSnapshotWithLogsClient, error) {
	return c.stream, nil
}
func (c *snapshotTestClient) AppSnapshot(context.Context, *pb.AppSnapshotRequest, ...grpc.CallOption) (*pb.AppSnapshotResponse, error) {
	c.unary++
	return &pb.AppSnapshotResponse{TemplateID: "legacy"}, nil
}

func TestSnapshotWithObserverNeverReplaysAcceptedBuild(t *testing.T) {
	unsupported := status.Error(codes.Unimplemented, "unsupported")
	ack := &pb.BuildLogFrame{Code: "accepted"}
	result := &pb.BuildLogFrame{Result: &pb.AppSnapshotResponse{TemplateID: "tpl"}}
	for _, test := range []struct {
		name      string
		frames    []*pb.BuildLogFrame
		err       error
		wantID    string
		wantUnary int
		codes     []string
	}{
		{"old node", nil, unsupported, "legacy", 1, []string{"legacy"}},
		{"operation unsupported", []*pb.BuildLogFrame{ack}, unsupported, "", 0, []string{"accepted"}},
		{"disconnect", []*pb.BuildLogFrame{ack}, io.EOF, "", 0, []string{"accepted"}},
		{"timeout", nil, context.DeadlineExceeded, "", 0, nil},
		{"success", []*pb.BuildLogFrame{ack, {Stream: "stderr", Code: "envd_started"}, result}, io.EOF, "tpl", 0, []string{"accepted", "envd_started"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &snapshotTestClient{stream: &snapshotTestStream{frames: test.frames, err: test.err}}
			var codes []string
			resp, err := snapshotWithObserver(context.Background(), c, &pb.AppSnapshotRequest{}, func(_, code string) { codes = append(codes, code) })
			if test.wantID == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.wantID, resp.TemplateID)
			}
			require.Equal(t, test.wantUnary, c.unary)
			require.Equal(t, test.codes, codes)
		})
	}
}

func (c *snapshotTestClient) CommitSandboxWithLogs(context.Context, *pb.CommitSandboxRequest, ...grpc.CallOption) (pb.CubeboxMgr_CommitSandboxWithLogsClient, error) {
	return c.stream, nil
}
func (c *snapshotTestClient) CommitSandbox(context.Context, *pb.CommitSandboxRequest, ...grpc.CallOption) (*pb.CommitSandboxResponse, error) {
	c.unary++
	return &pb.CommitSandboxResponse{TemplateID: "legacy"}, nil
}

func TestCommitWithObserverNeverReplaysAcceptedBuild(t *testing.T) {
	observe := func(string, string) {}
	c := &snapshotTestClient{stream: &snapshotTestStream{err: status.Error(codes.Unimplemented, "unsupported")}}
	result, err := commitWithObserver(context.Background(), c, &pb.CommitSandboxRequest{}, observe)
	require.NoError(t, err)
	require.Equal(t, "legacy", result.TemplateID)
	c.stream.frames = []*pb.BuildLogFrame{{Code: "accepted"}}
	_, err = commitWithObserver(context.Background(), c, &pb.CommitSandboxRequest{}, observe)
	require.Error(t, err)
	c.stream.frames = []*pb.BuildLogFrame{{Code: "accepted"}, {CommitResult: &pb.CommitSandboxResponse{TemplateID: "new"}}}
	result, err = commitWithObserver(context.Background(), c, &pb.CommitSandboxRequest{}, observe)
	require.NoError(t, err)
	require.Equal(t, "new", result.TemplateID)
	require.Equal(t, 1, c.unary)
}
