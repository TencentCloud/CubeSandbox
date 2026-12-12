// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"flag"
	"testing"

	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestMultiRunStopsOnUnauthenticated(t *testing.T) {
	calls := 0
	conn, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(context.Context, string, any, any, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
			calls++
			return status.Error(codes.Unauthenticated, "invalid token")
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wg := &wrapWg{
		cliContext: cli.NewContext(cli.NewApp(), flag.NewFlagSet("test", flag.ContinueOnError), nil),
		conn:       conn, doneCtx: ctx, cancel: cancel, cnt: 2, concurrentEveryReq: 1,
	}
	_ = workerwithrm(wg, []byte(`{}`))
	if calls != 1 || status.Code(context.Cause(ctx)) != codes.Unauthenticated {
		t.Fatalf("calls=%d, cause=%v", calls, context.Cause(ctx))
	}
}
