// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"

	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func tcpAuthOptions(v *internalauth.Verifier) []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if err := verifyGRPCContext(ctx, v); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			if err := verifyGRPCContext(ss.Context(), v); err != nil {
				return err
			}
			return handler(srv, ss)
		}),
	}
}

func verifyGRPCContext(ctx context.Context, v *internalauth.Verifier) error {
	var authHeader string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			authHeader = vals[0]
		}
	}
	method, _ := grpc.Method(ctx)
	var remoteAddr string
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		remoteAddr = p.Addr.String()
	}
	switch v.VerifyCall(authHeader, "gRPC", method, remoteAddr) {
	case internalauth.StatusOK:
		return nil
	case internalauth.StatusNotConfigured:
		return status.Error(codes.Unavailable, "cubelet auth token is not configured")
	default:
		return status.Error(codes.Unauthenticated, "invalid or missing bearer token")
	}
}
