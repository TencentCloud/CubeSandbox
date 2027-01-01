// SPDX-License-Identifier: Apache-2.0

// Package management configures the TCP listener only. Local Unix sockets use
// containerd's separate server and filesystem permissions.
package management

import (
	"context"
	"crypto/tls"
	"errors"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	images "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	snapshot "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// NewServer accepts nil only for the existing, unconfigured transport.
// Store errors must never select the unconfigured transport.
func NewServer(store *managementauth.Store) *grpc.Server {
	if store == nil {
		return grpc.NewServer()
	}
	g := gate{store}
	return grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{
			MinVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
			GetConfigForClient:     g.handshake,
		})),
		grpc.ChainUnaryInterceptor(g.unary),
		grpc.ChainStreamInterceptor(g.stream),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionAge:      time.Hour,
			MaxConnectionAgeGrace: 30 * time.Minute,
		}),
	)
}

type gate struct{ store *managementauth.Store }

func (g gate) handshake(*tls.ClientHelloInfo) (*tls.Config, error) {
	s, err := g.store.Current()
	if err != nil {
		return nil, err
	}
	cfg := s.ServerTLS()
	if cfg == nil {
		return nil, errors.New("node management credentials required")
	}
	return cfg, nil
}

func (g gate) authorize(ctx context.Context, method string) error {
	// A transport may outlive several changes of trust. Revalidate on each
	// call, including each new stream, before any plugin sees the request.
	s, err := g.store.Current()
	if err != nil {
		return status.Error(codes.Unavailable, "management credentials unavailable")
	}
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil {
		return status.Error(codes.Unauthenticated, "missing client identity")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || s.VerifyMaster(info.State.PeerCertificates) != nil {
		return status.Error(codes.Unauthenticated, "invalid client identity")
	}
	if !masterAllowed(method) {
		return status.Error(codes.PermissionDenied, "management method not permitted")
	}
	return nil
}

func (g gate) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	err := g.authorize(ctx, info.FullMethod)
	switch info.FullMethod {
	case cubebox.CubeboxMgr_Create_FullMethodName, cubebox.CubeboxMgr_Update_FullMethodName:
		md, _ := metadata.FromIncomingContext(ctx)
		if ids := md.Get(managementauth.AttemptHeader); len(ids) != 0 {
			if err != nil && len(ids) == 1 && len(ids[0]) > 0 && len(ids[0]) <= 64 {
				// A lost trailer leaves the caller with an unknown outcome.
				_ = grpc.SetTrailer(ctx, metadata.Pairs(managementauth.RefusalTrailer, ids[0]))
			}
			md.Delete(managementauth.AttemptHeader)
			ctx = metadata.NewIncomingContext(ctx, md)
		}
	}
	if err != nil {
		return nil, err
	}
	return next(ctx, req)
}
func (g gate) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	if err := g.authorize(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return next(srv, ss)
}

// Keep this list scoped to the calls in CubeMaster/pkg/cubelet/actions.go.
// New services and methods require an explicit policy decision.
func masterAllowed(method string) bool {
	switch method {
	case cubebox.CubeboxMgr_Create_FullMethodName,
		cubebox.CubeboxMgr_Destroy_FullMethodName,
		cubebox.CubeboxMgr_List_FullMethodName,
		cubebox.CubeboxMgr_Update_FullMethodName,
		cubebox.CubeboxMgr_Exec_FullMethodName,
		cubebox.CubeboxMgr_AppSnapshot_FullMethodName,
		cubebox.CubeboxMgr_CommitSandbox_FullMethodName,
		cubebox.CubeboxMgr_RollbackSandbox_FullMethodName,
		cubebox.CubeboxMgr_CleanupTemplate_FullMethodName,
		cubebox.CubeboxMgr_ListSandboxSnapshots_FullMethodName,
		cubebox.CubeboxMgr_ListLocalSnapshots_FullMethodName,
		cubebox.CubeboxMgr_GetLocalSnapshot_FullMethodName,
		cubebox.CubeboxMgr_GetStorageMetrics_FullMethodName,
		cubebox.CubeboxMgr_GetSandboxEvents_FullMethodName,
		cubebox.CubeboxMgr_GetTemplateBuildLogs_FullMethodName,
		images.Images_CreateImage_FullMethodName,
		images.Images_DestroyImage_FullMethodName,
		snapshot.Snapshot_Status_FullMethodName,
		snapshot.Snapshot_Convert_FullMethodName:
		return true
	}
	return false
}
