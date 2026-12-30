// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package grpcconn

import (
	"context"
	"crypto/rand"
	"crypto/tls"

	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func (wc *tlsWorkerPool) dial(key poolKey, snap *managementauth.Snapshot) (grpcpool.Pool, error) {
	opts := grpcpool.SingleConnDefaultOptions
	cfg, err := snap.ClientTLS(key.addr)
	if err != nil {
		return nil, err
	}

	// A borrowed connection can outlive several certificate rotations.
	// Ordinary renewal permits draining; revocation rejects new calls on
	// every earlier generation, including pools already draining.
	check := func() error {
		current, err := wc.store.Current()
		if err != nil || wc.ctx.Err() != nil || current.TrustChanged(snap) || current.BindingChanged(snap, key.addr) || snap.Valid() != nil {
			return status.Error(codes.Unauthenticated, "worker management credentials no longer valid")
		}
		return nil
	}

	// grpc-go can reconnect without going through the pool's Dial again.
	verify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := check(); err != nil {
			return err
		}
		return verify(cs)
	}
	opts.Dial = func(ua, addr string) (*grpc.ClientConn, error) {
		return grpcpool.DialWithCredentials(ua, addr, credentials.NewTLS(cfg),
			grpc.WithDisableRetry(),
			grpc.WithChainUnaryInterceptor(managementUnary(check)),
			grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, stream grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				if err := check(); err != nil {
					return nil, err
				}
				return stream(ctx, desc, cc, method, opts...)
			}),
		)
	}
	return grpcpool.New(key.ua, key.addr, opts)
}

func managementUnary(check func() error) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if err := check(); err != nil {
			return rejectedBeforeHandler{err}
		}
		if method != cubebox.CubeboxMgr_Create_FullMethodName && method != cubebox.CubeboxMgr_Update_FullMethodName {
			return invoke(ctx, method, req, reply, cc, opts...)
		}
		// Admission may have reserved a volume before the caller canceled.
		// Once invoke starts, cancellation alone cannot prove non-execution.
		if err := ctx.Err(); err != nil {
			return rejectedBeforeHandler{status.FromContextError(err).Err()}
		}

		// A request ID can span retries. A receipt must match this call alone.
		id := rand.Text()
		ctx = metadata.AppendToOutgoingContext(ctx, managementauth.AttemptHeader, id)
		var trailer metadata.MD
		err := invoke(ctx, method, req, reply, cc, append(opts, grpc.Trailer(&trailer))...)
		switch status.Code(err) {
		case codes.Unauthenticated, codes.PermissionDenied, codes.Unavailable:
			ids := trailer.Get(managementauth.RefusalTrailer)
			if len(ids) == 1 && ids[0] == id && check() == nil {
				return rejectedBeforeHandler{err}
			}
		}
		return err
	}
}

type rejectedBeforeHandler struct{ error }

func (e rejectedBeforeHandler) Unwrap() error { return e.error }

// RejectedBeforeHandler requires either a local refusal or an authenticated
// refusal for this attempt. A status alone or a joined error is ambiguous.
func RejectedBeforeHandler(err error) bool {
	_, ok := err.(rejectedBeforeHandler)
	return ok
}
