// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package grpcsrv adapts the shared driver to the rpc Volume plugin
// protocol: VolumeControllerService (Create/Destroy, called by CubeMaster)
// and VolumePluginService (Attach/Detach, called by Cubelet). Both services
// are served by one daemon, so a deployment can run the same binary on
// control-plane and compute nodes.
package grpcsrv

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"

	vpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/volumeplugin/grpctarget"

	"github.com/tencentcloud/CubeSandbox/examples/volume/nfs/internal/driver"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DefaultSocket is the serve address when neither CUBE_NFS_LISTEN nor
// CUBE_NFS_SOCKET is set. It must equal the socket_path configured on
// CubeMaster and Cubelet for the rpc registration.
const DefaultSocket = "/run/cube-volume-nfs.sock"

// ListenAddr resolves the serve address: CUBE_NFS_LISTEN (a full unix:// or
// tcp:// address, or host:port) wins over CUBE_NFS_SOCKET (a plain path),
// defaulting to DefaultSocket.
func ListenAddr() string {
	if l := os.Getenv("CUBE_NFS_LISTEN"); l != "" {
		return l
	}
	if s := os.Getenv("CUBE_NFS_SOCKET"); s != "" {
		return s
	}
	return DefaultSocket
}

// Server implements both plugin services over one driver.
type Server struct {
	vpb.UnimplementedVolumeControllerServiceServer
	vpb.UnimplementedVolumePluginServiceServer
	d *driver.Driver
}

// New returns a Server serving the driver.
func New(d *driver.Driver) *Server { return &Server{d: d} }

func (s *Server) Create(ctx context.Context, req *vpb.CreateRequest) (*vpb.CreateResponse, error) {
	res, err := s.d.Create(ctx, driver.CreateParams{VolumeID: req.GetVolumeId()})
	if err != nil {
		return nil, rpcError("create", err)
	}
	// AUTH_SYS carries no volume token.
	return &vpb.CreateResponse{PrivateData: res.PrivateData}, nil
}

func (s *Server) Destroy(ctx context.Context, req *vpb.DestroyRequest) (*vpb.DestroyResponse, error) {
	if err := s.d.Destroy(ctx, driver.DestroyParams{VolumeID: req.GetVolumeId(), PrivateData: req.GetPrivateData()}); err != nil {
		return nil, rpcError("destroy", err)
	}
	return &vpb.DestroyResponse{}, nil
}

func (s *Server) Attach(ctx context.Context, req *vpb.AttachRequest) (*vpb.AttachResponse, error) {
	res, err := s.d.Attach(ctx, driver.AttachParams{
		SandboxID:   req.GetSandboxId(),
		Namespace:   req.GetNamespace(),
		VolumeID:    req.GetVolumeId(),
		RefCount:    req.GetRefCount(),
		BaseDir:     req.GetVolumeBaseDir(),
		PrivateData: req.GetPrivateData(),
	})
	if err != nil {
		return nil, rpcError("attach", err)
	}
	return &vpb.AttachResponse{HostPath: res.HostPath, Metadata: res.Metadata}, nil
}

func (s *Server) Detach(ctx context.Context, req *vpb.DetachRequest) (*vpb.DetachResponse, error) {
	err := s.d.Detach(ctx, driver.DetachParams{
		SandboxID: req.GetSandboxId(),
		Namespace: req.GetNamespace(),
		VolumeID:  req.GetVolumeId(),
		RefCount:  req.GetRefCount(),
		Metadata:  req.GetMetadata(),
	})
	if err != nil {
		return nil, rpcError("detach", err)
	}
	return &vpb.DetachResponse{}, nil
}

// rpcError mirrors the binary entry's privacy discipline: caller errors keep
// their public-safe message with codes.InvalidArgument, context errors keep
// their status, and everything else collapses to a generic internal message
// while the full detail goes to the daemon log on stderr.
func rpcError(op string, err error) error {
	var invalid *driver.InvalidArgumentError
	if errors.As(err, &invalid) {
		return status.Errorf(codes.InvalidArgument, "%s", invalid.Error())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	log.Printf("[grpc] %s failed: %v", op, err)
	return status.Errorf(codes.Internal, "NFS volume %s failed; check the plugin logs", op)
}

// Serve listens on ListenAddr and serves both plugin services until ctx is
// done, then stops gracefully.
func Serve(ctx context.Context, d *driver.Driver) error {
	return ServeOn(ctx, ListenAddr(), d)
}

// ServeOn listens on addr (unix path, unix:// or tcp:// URL, or host:port,
// normalized exactly like the framework's dial side) and serves both plugin
// services until ctx is done.
func ServeOn(ctx context.Context, addr string, d *driver.Driver) error {
	network, a := grpctarget.ParseListen(addr)
	if network == "unix" {
		if err := os.MkdirAll(filepath.Dir(a), 0o755); err != nil {
			return err
		}
		if err := os.Remove(a); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	lis, err := net.Listen(network, a)
	if err != nil {
		return fmt.Errorf("listen %s %s: %w", network, a, err)
	}
	grpcSrv := grpc.NewServer()
	srv := New(d)
	vpb.RegisterVolumeControllerServiceServer(grpcSrv, srv)
	vpb.RegisterVolumePluginServiceServer(grpcSrv, srv)
	log.Printf("serving NFS volume plugin on %s", addr)
	go func() {
		<-ctx.Done()
		grpcSrv.GracefulStop()
	}()
	return grpcSrv.Serve(lis)
}
