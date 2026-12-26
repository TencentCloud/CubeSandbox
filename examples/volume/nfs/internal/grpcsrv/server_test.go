// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package grpcsrv

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	vpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/volumeplugin/grpctarget"

	"github.com/tencentcloud/CubeSandbox/examples/volume/nfs/internal/driver"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// startServer wires a real gRPC client and server over an in-memory
// listener so the assertions cover protobuf serialization, not just field
// assignment on an in-process mock.
func startServer(t *testing.T, d *driver.Driver) (vpb.VolumeControllerServiceClient, vpb.VolumePluginServiceClient) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	grpcSrv := grpc.NewServer()
	srv := New(d)
	vpb.RegisterVolumeControllerServiceServer(grpcSrv, srv)
	vpb.RegisterVolumePluginServiceServer(grpcSrv, srv)
	go grpcSrv.Serve(lis)
	t.Cleanup(grpcSrv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return vpb.NewVolumeControllerServiceClient(conn), vpb.NewVolumePluginServiceClient(conn)
}

func TestCreateDestroyRoundTrip(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CUBE_NFS_CONTROL_ROOT", root)
	const id = "session-1"
	if err := os.MkdirAll(filepath.Join(root, id, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	ctrl, plugin := startServer(t, driver.New(driver.Options{}))
	_ = plugin

	res, err := ctrl.Create(t.Context(), &vpb.CreateRequest{VolumeId: id, Name: id})
	if err != nil || res.GetPrivateData() == "" || res.GetToken() != "" {
		t.Fatalf("create = {%s %s}, %v; want a non-empty binding and no token", res.GetPrivateData(), res.GetToken(), err)
	}
	// The claim persists: a second registration of the same directory fails
	// as a caller error over the wire.
	_, err = ctrl.Create(t.Context(), &vpb.CreateRequest{VolumeId: id, Name: id})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("duplicate create = %v; want codes.InvalidArgument", err)
	}
	if _, err := ctrl.Destroy(t.Context(), &vpb.DestroyRequest{VolumeId: id, PrivateData: res.GetPrivateData()}); err != nil {
		t.Fatalf("destroy = %v", err)
	}
	// Destroy retains the claim, like the binary entry.
	_, err = ctrl.Create(t.Context(), &vpb.CreateRequest{VolumeId: id, Name: id})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("create after destroy = %v; want codes.InvalidArgument", err)
	}
}

func TestPresignUnimplemented(t *testing.T) {
	ctrl, _ := startServer(t, driver.New(driver.Options{}))
	_, err := ctrl.Presign(t.Context(), &vpb.PresignRequest{VolumeId: "session-1", Op: "read"})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("presign = %v; want codes.Unimplemented", err)
	}
}

func TestAttachDetachLifecycle(t *testing.T) {
	base := t.TempDir()
	t.Setenv("CUBE_NFS_EXPORT", "server:/")
	t.Setenv("CUBE_NFS_VERSION", "4.1")
	const id, namespace = "session-1", "e2e"
	// Pre-provision the mountpoint contents the driver validates after the
	// (injected) mount: the binding marker and the data subdirectory. The
	// mountpoint layout mirrors driver.MountPath: <base>/nfs-<sha8(ns)>/<id>.
	nsHash := sha256.Sum256([]byte(namespace))
	target := filepath.Join(base, fmt.Sprintf("nfs-%x", nsHash[:8]), id)
	binding := strings.Repeat("ab", 16)
	if err := os.MkdirAll(filepath.Join(target, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".cube-volume-binding"), []byte(binding), 0644); err != nil {
		t.Fatal(err)
	}
	mounted := false
	mountCalls, unmountCalls := 0, 0
	d := driver.New(driver.Options{
		// The seams run on gRPC handler goroutines, so they report mismatches
		// as errors instead of calling t.Fatal* (FailNow is only valid on the
		// test goroutine; Goexit would leave the client waiting on a reply).
		Verify: func(target, source, version string) (bool, error) {
			if source != "server:/"+id || version != "4.1" {
				return false, fmt.Errorf("unexpected verify mount: %q %q %q", target, source, version)
			}
			return mounted, nil
		},
		Mount: func(ctx context.Context, source, target, options string) error {
			mountCalls++
			if source != "server:/"+id || options != "rw,nosuid,nodev,vers=4.1,proto=tcp,hard,fg,retry=0" {
				return fmt.Errorf("unexpected mount: %q %q %q", source, target, options)
			}
			mounted = true
			return nil
		},
		Unmount: func(ctx context.Context, gotTarget string) error {
			unmountCalls++
			if gotTarget != target {
				return fmt.Errorf("unexpected unmount target: %q", gotTarget)
			}
			// A real umount reveals an empty local mountpoint: the binding
			// marker and the data directory live on the NFS server behind
			// the mount, so the test removes its stand-in files here.
			for _, standIn := range []string{filepath.Join(target, "data"), filepath.Join(target, ".cube-volume-binding")} {
				if err := os.Remove(standIn); err != nil {
					return fmt.Errorf("remove stand-in %q: %w", standIn, err)
				}
			}
			return nil
		},
	})
	_, plugin := startServer(t, d)

	res, err := plugin.Attach(t.Context(), &vpb.AttachRequest{
		SandboxId: "sbx-1", Namespace: namespace, VolumeId: id,
		VolumeBaseDir: base, RefCount: 0, PrivateData: binding,
	})
	if err != nil {
		t.Fatal(err)
	}
	if mountCalls != 1 || res.GetHostPath() != filepath.Join(target, "data") {
		t.Fatalf("attach mounted %d time(s), host_path = %q", mountCalls, res.GetHostPath())
	}
	if res.GetMetadata()["nfs_vers"] != "4.1" || res.GetMetadata()["source"] != "server:/"+id {
		t.Fatalf("attach metadata = %v", res.GetMetadata())
	}

	// A second attach with a live reference count reuses the mount.
	reuse, err := plugin.Attach(t.Context(), &vpb.AttachRequest{
		SandboxId: "sbx-2", Namespace: namespace, VolumeId: id,
		VolumeBaseDir: base, RefCount: 1, PrivateData: binding,
	})
	if err != nil || mountCalls != 1 || reuse.GetHostPath() != res.GetHostPath() {
		t.Fatalf("reuse attach = %q, %v; mount calls = %d", reuse.GetHostPath(), err, mountCalls)
	}

	// Detach with references left is a no-op; the final detach unmounts and
	// removes the empty mountpoint.
	for _, refCount := range []int64{2, 1} {
		if _, err := plugin.Detach(t.Context(), &vpb.DetachRequest{
			Namespace: namespace, VolumeId: id, RefCount: refCount, Metadata: res.GetMetadata(),
		}); err != nil {
			t.Fatalf("detach refcount=%d: %v", refCount, err)
		}
	}
	if unmountCalls != 0 {
		t.Fatalf("detach with live references unmounted %d time(s)", unmountCalls)
	}
	if _, err := plugin.Detach(t.Context(), &vpb.DetachRequest{
		Namespace: namespace, VolumeId: id, RefCount: 0, Metadata: res.GetMetadata(),
	}); err != nil {
		t.Fatal(err)
	}
	if unmountCalls != 1 {
		t.Fatalf("final detach unmounted %d time(s)", unmountCalls)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mountpoint not removed: %v", err)
	}
}

func TestInvalidArgumentStatus(t *testing.T) {
	ctrl, _ := startServer(t, driver.New(driver.Options{}))
	_, err := ctrl.Create(t.Context(), &vpb.CreateRequest{VolumeId: "../escape"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("create with path-like id = %v; want codes.InvalidArgument", err)
	}
	// The caller-facing message stays the public-safe one: no host paths.
	if msg := status.Convert(err).Message(); msg != "invalid NFS volume ID" {
		t.Fatalf("message = %q", msg)
	}
}

func TestListenAddr(t *testing.T) {
	for _, tt := range []struct{ listen, socket, want string }{
		{"", "", DefaultSocket},
		{"", "/run/custom.sock", "/run/custom.sock"},
		{"tcp://127.0.0.1:9100", "/run/custom.sock", "tcp://127.0.0.1:9100"},
	} {
		t.Setenv("CUBE_NFS_LISTEN", tt.listen)
		t.Setenv("CUBE_NFS_SOCKET", tt.socket)
		if got := ListenAddr(); got != tt.want {
			t.Fatalf("ListenAddr() = %q, want %q", got, tt.want)
		}
	}
}

func TestServeOnUnixSocket(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CUBE_NFS_CONTROL_ROOT", root)
	const id = "session-1"
	if err := os.MkdirAll(filepath.Join(root, id, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "plugin.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- ServeOn(ctx, sock, driver.New(driver.Options{}))
	}()
	for i := 0; i < 100 && !socketExists(sock); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !socketExists(sock) {
		t.Fatal("serve did not create the unix socket")
	}
	conn, err := grpc.NewClient(grpctarget.Normalize(sock),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctrl := vpb.NewVolumeControllerServiceClient(conn)
	res, err := ctrl.Create(ctx, &vpb.CreateRequest{VolumeId: id})
	if err != nil || res.GetPrivateData() == "" {
		t.Fatalf("create over unix socket = {%s}, %v", res.GetPrivateData(), err)
	}
	cancel()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after ctx cancel")
	}
}

func socketExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
