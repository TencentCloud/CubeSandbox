// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package rpc

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	vpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
)

type failingServer struct {
	vpb.UnimplementedVolumePluginServiceServer
	err error
}

func (s *failingServer) Attach(context.Context, *vpb.AttachRequest) (*vpb.AttachResponse, error) {
	return nil, s.err
}

func TestAttachClassifiesErrors(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	impl := &failingServer{}
	server := grpc.NewServer()
	vpb.RegisterVolumePluginServiceServer(server, impl)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	p := New("test")
	require.NoError(t, p.Init(t.Context(), volume.PluginConfig{SocketPath: listener.Addr().String()}))
	t.Cleanup(func() { _ = p.Close() })

	for _, tc := range []struct {
		name       string
		err        error
		rolledBack bool
	}{
		{"plain error", errors.New("mount failed"), true},
		{"internal", status.Error(codes.Internal, "mount failed"), true},
		{"canceled", status.Error(codes.Canceled, "canceled"), false},
		{"deadline exceeded", status.Error(codes.DeadlineExceeded, "timeout"), false},
		{"unavailable", status.Error(codes.Unavailable, "disconnected"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			impl.err = tc.err
			_, err := p.Attach(t.Context(), &volume.AttachRequest{VolumeID: "vol"})
			require.Error(t, err)
			var rolledBack *volume.AttachRolledBackError
			require.Equal(t, tc.rolledBack, errors.As(err, &rolledBack))
		})
	}
}
