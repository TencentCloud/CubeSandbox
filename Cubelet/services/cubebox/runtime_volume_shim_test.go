//go:build linux

// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	shimextv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type runtimeVolumeShimRecorder struct {
	calls chan *shimextv1.HotplugVirtioFsRequest
}

func (r *runtimeVolumeShimRecorder) HotplugVirtioFs(_ context.Context, req *shimextv1.HotplugVirtioFsRequest) (*shimextv1.HotplugVirtioFsResponse, error) {
	r.calls <- req
	if req.GetMountPath() == "/occupied" {
		return nil, status.Error(codes.FailedPrecondition, "target already mounted")
	}
	return &shimextv1.HotplugVirtioFsResponse{GuestMountPoint: "/run/virtiofs/" + req.GetTag()}, nil
}

func TestRuntimeVolumeShimTransport(t *testing.T) {
	address := filepath.Join(t.TempDir(), "shim-ext.sock")
	listener, err := net.Listen("unix", address)
	require.NoError(t, err)
	server, err := ttrpc.NewServer()
	require.NoError(t, err)
	recorder := &runtimeVolumeShimRecorder{calls: make(chan *shimextv1.HotplugVirtioFsRequest, 4)}
	nextCall := func() *shimextv1.HotplugVirtioFsRequest {
		t.Helper()
		require.Len(t, recorder.calls, 1)
		return <-recorder.calls
	}
	shimextv1.RegisterShimExtServiceService(server, recorder)
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(context.Background(), listener) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-stopped, ttrpc.ErrServerClosed)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := dialRuntimeVolumeShimSocket(ctx, address)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	source := t.TempDir()
	data := &storage.PluginVolumeBackendInfo{VolumeID: "dataset", HostPath: source, BindPath: filepath.Join(t.TempDir(), "dataset")}
	readOnly := runtimeVolumeMount{containerPath: "/data", readOnly: true}
	require.NoError(t, publishRuntimeVolume(ctx, client, data, readOnly))
	first := nextCall()
	require.Equal(t, data.VolumeID, first.GetTag())
	require.Equal(t, data.BindPath, first.GetSharedDir())
	require.Equal(t, "/data", first.GetMountPath())
	require.True(t, first.GetReadOnly())
	require.Empty(t, first.GetContainerId())

	require.NoError(t, publishRuntimeVolume(ctx, client, data, readOnly))
	require.Equal(t, first.GetTag(), nextCall().GetTag())

	results := &storage.PluginVolumeBackendInfo{VolumeID: strings.Repeat("a", 37), HostPath: t.TempDir(), BindPath: filepath.Join(t.TempDir(), "results")}
	require.NoError(t, publishRuntimeVolume(ctx, client, results, runtimeVolumeMount{containerPath: "/results"}))
	second := nextCall()
	require.Equal(t, results.VolumeID, second.GetTag(), "the shim normalizes long IDs")
	require.Equal(t, results.BindPath, second.GetSharedDir())
	require.Equal(t, "/results", second.GetMountPath())
	require.False(t, second.GetReadOnly())

	err = publishRuntimeVolume(ctx, client, results, runtimeVolumeMount{containerPath: "/occupied"})
	require.ErrorContains(t, err, "target already mounted")
	require.Equal(t, "/occupied", nextCall().GetMountPath())
}

func TestRuntimeVolumeShimSocket(t *testing.T) {
	address, err := runtimeVolumeShimSocket("main-container")
	require.NoError(t, err)
	require.Equal(t, "/run/vc/vm/main-container/shim-ext.sock", address)
	for _, invalid := range []string{"", "../other", "parent/child"} {
		_, err := runtimeVolumeShimSocket(invalid)
		require.Error(t, err)
	}
}
