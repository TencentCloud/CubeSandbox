// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubelet

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	imagesv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type captureServer struct {
	cubeboxv1.UnimplementedCubeboxMgrServer
	traceparent chan string
}

func (s *captureServer) CommitSandbox(ctx context.Context, _ *cubeboxv1.CommitSandboxRequest) (*cubeboxv1.CommitSandboxResponse, error) {
	tp := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if values := md.Get("traceparent"); len(values) > 0 {
			tp = values[0]
		}
	}
	s.traceparent <- tp
	return &cubeboxv1.CommitSandboxResponse{Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success}}, nil
}

type fakeConn struct{ cc *grpc.ClientConn }

func (c fakeConn) Value() *grpc.ClientConn { return c.cc }
func (c fakeConn) Close() error            { return nil }

func TestCommitSandboxPropagatesTraceToCubelet(t *testing.T) {
	prevProvider := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	server := &captureServer{traceparent: make(chan string, 1)}
	cubeboxv1.RegisterCubeboxMgrServer(srv, server)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(grpcconn.GetWorkerConn, func(context.Context, string) (grpcpool.Conn, error) {
		return fakeConn{cc: cc}, nil
	})

	ctx, span := telemetry.Start(context.Background(), "test.root")
	defer span.End()

	if _, err := CommitSandbox(ctx, "cubelet.invalid:5000", &cubeboxv1.CommitSandboxRequest{}); err != nil {
		t.Fatalf("CommitSandbox: %v", err)
	}

	select {
	case tp := <-server.traceparent:
		parts := strings.Split(tp, "-")
		if len(parts) != 4 {
			t.Fatalf("traceparent %q is malformed", tp)
		}
		if parts[1] != span.SpanContext().TraceID().String() {
			t.Errorf("trace id = %s, want %s", parts[1], span.SpanContext().TraceID())
		}
		if parts[2] != span.SpanContext().SpanID().String() {
			t.Errorf("parent span id = %s, want %s", parts[2], span.SpanContext().SpanID())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cubelet never received the commit RPC")
	}
}

type captureImagesServer struct {
	imagesv1.UnimplementedImagesServer
	jobID         chan string
	waitForCancel bool
}

func (s *captureImagesServer) CreateImage(ctx context.Context, _ *imagesv1.CreateImageRequest) (*imagesv1.CreateImageRequestResponse, error) {
	id := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if values := md.Get(BuildJobIDMetadataKey); len(values) > 0 {
			id = values[0]
		}
	}
	s.jobID <- id
	if s.waitForCancel {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &imagesv1.CreateImageRequestResponse{Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success}}, nil
}

func startImageCapture(t *testing.T, waitForCancel bool) *captureImagesServer {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	server := &captureImagesServer{jobID: make(chan string, 1), waitForCancel: waitForCancel}
	imagesv1.RegisterImagesServer(srv, server)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{CubeletConf: &config.CubeletConf{CreateImageTimeoutInSec: 30}}
	})
	patches.ApplyFunc(grpcconn.GetWorkerConn, func(context.Context, string) (grpcpool.Conn, error) {
		return fakeConn{cc: cc}, nil
	})

	return server
}

func TestCreateImageWithContextCancelsInFlightRPC(t *testing.T) {
	server := startImageCapture(t, true)
	ctx, cancel := context.WithCancel(WithBuildJobID(context.Background(), "job-stop"))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := CreateImageWithContext(ctx, "cubelet.invalid:5000", &imagesv1.CreateImageRequest{})
		done <- err
	}()
	select {
	case got := <-server.jobID:
		if got != "job-stop" {
			t.Errorf("got job id %q, want job-stop", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pull did not start")
	}
	cancel()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("pull error = %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled build kept waiting for the independent pull deadline")
	}
}

func TestCreateImagePropagatesBuildJobIDMetadata(t *testing.T) {
	server := startImageCapture(t, false)
	ctx := WithBuildJobID(context.Background(), "job-dist-99")
	if _, err := CreateImage(ctx, "cubelet.invalid:5000", &imagesv1.CreateImageRequest{}); err != nil {
		t.Fatalf("CreateImage: %v", err)
	}

	select {
	case got := <-server.jobID:
		if got != "job-dist-99" {
			t.Fatalf("CreateImage received %s = %q, want %q", BuildJobIDMetadataKey, got, "job-dist-99")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cubelet never received CreateImage RPC")
	}
}
