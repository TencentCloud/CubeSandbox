// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubelet

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type fakeTransferServer struct {
	cubeboxv1.UnimplementedCubeboxMgrServer
	exportFn func(*cubeboxv1.ExportSnapshotPackageRequest, cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error
	importFn func(cubeboxv1.CubeboxMgr_ImportSnapshotPackageServer) error
}

func (s *fakeTransferServer) ExportSnapshotPackage(req *cubeboxv1.ExportSnapshotPackageRequest, stream cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error {
	return s.exportFn(req, stream)
}

func (s *fakeTransferServer) ImportSnapshotPackage(stream cubeboxv1.CubeboxMgr_ImportSnapshotPackageServer) error {
	return s.importFn(stream)
}

func startTransferNode(t *testing.T, srv *fakeTransferServer) *bufconn.Listener {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	cubeboxv1.RegisterCubeboxMgrServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis
}

func okImportNode(t *testing.T, ep string, onDone func(ep string, chunks int)) *bufconn.Listener {
	t.Helper()
	return startTransferNode(t, &fakeTransferServer{
		importFn: func(stream cubeboxv1.CubeboxMgr_ImportSnapshotPackageServer) error {
			count := 0
			for {
				_, err := stream.Recv()
				if err == io.EOF {
					if onDone != nil {
						onDone(ep, count)
					}
					return stream.SendAndClose(&cubeboxv1.ImportSnapshotPackageResponse{
						Ret:          &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_Success},
						SnapshotPath: "/snap/" + ep,
					})
				}
				if err != nil {
					return err
				}
				count++
			}
		},
	})
}

func installTransferClients(t *testing.T, nodes map[string]*bufconn.Listener) {
	t.Helper()
	orig := openSnapshotTransferClientFn
	openSnapshotTransferClientFn = func(ctx context.Context, ep string) (cubeboxv1.CubeboxMgrClient, io.Closer, error) {
		lis, ok := nodes[ep]
		if !ok {
			return nil, nil, status.Errorf(codes.Unavailable, "unknown endpoint %s", ep)
		}
		conn, err := grpc.DialContext(ctx, "passthrough:///bufnet",
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		)
		if err != nil {
			return nil, nil, err
		}
		return cubeboxv1.NewCubeboxMgrClient(conn), conn, nil
	}
	t.Cleanup(func() { openSnapshotTransferClientFn = orig })
}

func TestReplicateSnapshotPackageFanOutSuccess(t *testing.T) {
	var mu sync.Mutex
	received := map[string]int{}
	src := startTransferNode(t, &fakeTransferServer{
		exportFn: func(_ *cubeboxv1.ExportSnapshotPackageRequest, stream cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error {
			for _, ch := range []*cubeboxv1.SnapshotPackageChunk{
				{Kind: cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_MANIFEST, Data: []byte(`{"template_id":"tpl-1","backend":"xfs"}`), Eof: true},
				{Kind: cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_META_FILE, Path: "config.json", Data: []byte(`{}`), Eof: true},
				{Kind: cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_ROOTFS, Data: []byte("root"), Eof: true},
			} {
				if err := stream.Send(ch); err != nil {
					return err
				}
			}
			return nil
		},
	})
	record := func(ep string, n int) {
		mu.Lock()
		received[ep] = n
		mu.Unlock()
	}
	installTransferClients(t, map[string]*bufconn.Listener{
		"src": src,
		"t1":  okImportNode(t, "t1", record),
		"t2":  okImportNode(t, "t2", record),
	})

	results := ReplicateSnapshotPackage(context.Background(), "src", []string{"t1", "t2"}, &cubeboxv1.ExportSnapshotPackageRequest{TemplateID: "tpl-1", Backend: "xfs"})
	for _, ep := range []string{"t1", "t2"} {
		if results[ep].Err != nil || received[ep] != 3 {
			t.Fatalf("target %s: err=%v chunks=%d", ep, results[ep].Err, received[ep])
		}
	}
}

func TestReplicateSnapshotPackageSurfacesEarlyTargetBusinessError(t *testing.T) {
	src := startTransferNode(t, &fakeTransferServer{
		exportFn: func(_ *cubeboxv1.ExportSnapshotPackageRequest, stream cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error {
			for i := 0; i < 64; i++ {
				if err := stream.Send(&cubeboxv1.SnapshotPackageChunk{
					Kind:   cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_ROOTFS,
					Offset: uint64(i * 4096),
					Data:   make([]byte, 4096),
				}); err != nil {
					return err
				}
			}
			return nil
		},
	})
	failTarget := startTransferNode(t, &fakeTransferServer{
		importFn: func(stream cubeboxv1.CubeboxMgr_ImportSnapshotPackageServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			return stream.SendAndClose(&cubeboxv1.ImportSnapshotPackageResponse{
				Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_DiskNotEnough, RetMsg: "insufficient xfs quota on target"},
			})
		},
	})
	installTransferClients(t, map[string]*bufconn.Listener{
		"src":  src,
		"fail": failTarget,
		"ok":   okImportNode(t, "ok", nil),
	})

	results := ReplicateSnapshotPackage(context.Background(), "src", []string{"fail", "ok"}, &cubeboxv1.ExportSnapshotPackageRequest{TemplateID: "tpl-1", Backend: "xfs"})
	if results["ok"].Err != nil {
		t.Fatalf("healthy target failed: %v", results["ok"].Err)
	}
	if results["fail"].Err == nil || !strings.Contains(results["fail"].Err.Error(), "insufficient xfs quota on target") {
		t.Fatalf("expected real business error, got: %v", results["fail"].Err)
	}
}

func TestReplicateSnapshotPackageIsolatesStalledTarget(t *testing.T) {
	orig := snapshotReplicationTargetSendTimeout
	snapshotReplicationTargetSendTimeout = 80 * time.Millisecond
	t.Cleanup(func() { snapshotReplicationTargetSendTimeout = orig })

	src := startTransferNode(t, &fakeTransferServer{
		exportFn: func(_ *cubeboxv1.ExportSnapshotPackageRequest, stream cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error {
			payload := make([]byte, 128*1024)
			for i := 0; i < 64; i++ {
				if err := stream.Send(&cubeboxv1.SnapshotPackageChunk{
					Kind:   cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_ROOTFS,
					Offset: uint64(i * len(payload)),
					Data:   payload,
				}); err != nil {
					return err
				}
			}
			return nil
		},
	})
	stalled := startTransferNode(t, &fakeTransferServer{
		importFn: func(stream cubeboxv1.CubeboxMgr_ImportSnapshotPackageServer) error {
			<-stream.Context().Done()
			return stream.Context().Err()
		},
	})
	installTransferClients(t, map[string]*bufconn.Listener{
		"src":     src,
		"stalled": stalled,
		"healthy": okImportNode(t, "healthy", nil),
	})

	results := ReplicateSnapshotPackage(context.Background(), "src", []string{"stalled", "healthy"}, &cubeboxv1.ExportSnapshotPackageRequest{TemplateID: "tpl-1", Backend: "xfs"})
	if results["healthy"].Err != nil {
		t.Fatalf("healthy target failed: %v", results["healthy"].Err)
	}
	if results["stalled"].Err == nil || !strings.Contains(results["stalled"].Err.Error(), "stalled") {
		t.Fatalf("expected stalled timeout error, got: %v", results["stalled"].Err)
	}
}

func TestReplicateSnapshotPackageSourceStreamErrorFailsAllTargets(t *testing.T) {
	src := startTransferNode(t, &fakeTransferServer{
		exportFn: func(_ *cubeboxv1.ExportSnapshotPackageRequest, stream cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error {
			_ = stream.Send(&cubeboxv1.SnapshotPackageChunk{Kind: cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_MANIFEST})
			return status.Error(codes.Internal, "disk read io error")
		},
	})
	installTransferClients(t, map[string]*bufconn.Listener{
		"src": src,
		"t1":  okImportNode(t, "t1", nil),
	})

	results := ReplicateSnapshotPackage(context.Background(), "src", []string{"t1"}, &cubeboxv1.ExportSnapshotPackageRequest{TemplateID: "tpl-1", Backend: "xfs"})
	if results["t1"].Err == nil || !strings.Contains(results["t1"].Err.Error(), "disk read io error") {
		t.Fatalf("expected source export error, got: %v", results["t1"].Err)
	}
}

func TestReplicateSnapshotPackageEarlyTargetErrorNotMaskedBySourceAbort(t *testing.T) {
	targetClosed := make(chan struct{})
	src := startTransferNode(t, &fakeTransferServer{
		exportFn: func(_ *cubeboxv1.ExportSnapshotPackageRequest, stream cubeboxv1.CubeboxMgr_ExportSnapshotPackageServer) error {
			for i := 0; i < 32; i++ {
				if err := stream.Send(&cubeboxv1.SnapshotPackageChunk{
					Kind:   cubeboxv1.SnapshotPackageChunkKind_SNAPSHOT_PACKAGE_CHUNK_ROOTFS,
					Offset: uint64(i * 4096),
					Data:   make([]byte, 4096),
				}); err != nil {
					return err
				}
			}
			<-targetClosed
			return status.Error(codes.Internal, "source io error")
		},
	})
	failTarget := startTransferNode(t, &fakeTransferServer{
		importFn: func(stream cubeboxv1.CubeboxMgr_ImportSnapshotPackageServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			err := stream.SendAndClose(&cubeboxv1.ImportSnapshotPackageResponse{
				Ret: &errorcodev1.Ret{RetCode: errorcodev1.ErrorCode_DiskNotEnough, RetMsg: "target quota exceeded"},
			})
			close(targetClosed)
			return err
		},
	})
	installTransferClients(t, map[string]*bufconn.Listener{
		"src":  src,
		"fail": failTarget,
		"ok":   okImportNode(t, "ok", nil),
	})

	results := ReplicateSnapshotPackage(context.Background(), "src", []string{"fail", "ok"}, &cubeboxv1.ExportSnapshotPackageRequest{TemplateID: "tpl-1", Backend: "xfs"})
	if results["fail"].Err == nil || !strings.Contains(results["fail"].Err.Error(), "target quota exceeded") {
		t.Fatalf("expected target business error, got: %v", results["fail"].Err)
	}
	if results["ok"].Err == nil || !strings.Contains(results["ok"].Err.Error(), "source io error") {
		t.Fatalf("expected source error for healthy target, got: %v", results["ok"].Err)
	}
}
