// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"flag"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
)

func TestCLITransport(t *testing.T) {
	t.Setenv("CUBE_NODE_TOKEN", "new,old")
	for _, tc := range []struct {
		network, address, flag string
		want                   []string
	}{
		{"unix", filepath.Join(t.TempDir(), "cli.sock"), "address", nil},
		{"tcp", "127.0.0.1:0", "tcpaddress", []string{"Bearer new"}},
	} {
		t.Run(tc.network, func(t *testing.T) {
			lis, err := net.Listen(tc.network, tc.address)
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if !slices.Equal(metadata.ValueFromIncomingContext(ctx, "authorization"), tc.want) {
					t.Error("unexpected authorization metadata")
				}
				return handler(ctx, req)
			}))
			healthpb.RegisterHealthServer(srv, health.NewServer())
			go srv.Serve(lis)
			defer srv.Stop()

			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.String(tc.flag, lis.Addr().String(), "")
			flags.Duration("timeout", 3*time.Second, "")
			conn, ctx, cancel, err := NewGrpcConn(cli.NewContext(cli.NewApp(), flags, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			defer cancel()
			if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
