// SPDX-License-Identifier: Apache-2.0

package management

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	images "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	snapshot "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	health "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type probe struct {
	cubebox.UnimplementedCubeboxMgrServer
	health.UnimplementedHealthServer
	called atomic.Int32
}

func (p *probe) Create(ctx context.Context, _ *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	p.called.Add(1)
	if len(metadata.ValueFromIncomingContext(ctx, managementauth.AttemptHeader)) != 0 {
		return nil, status.Error(codes.Internal, "attempt header reached handler")
	}
	// Deliberately indistinguishable from an admission failure by status alone.
	return nil, status.Error(codes.Unauthenticated, "invalid client identity")
}

func (p *probe) List(context.Context, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
	p.called.Add(1)
	return &cubebox.ListCubeSandboxResponse{}, nil
}
func (p *probe) InspectStorageVolumes(context.Context, *cubebox.InspectStorageVolumesRequest) (*cubebox.InspectStorageVolumesResponse, error) {
	p.called.Add(1)
	return &cubebox.InspectStorageVolumesResponse{}, nil
}
func (p *probe) Watch(*health.HealthCheckRequest, health.Health_WatchServer) error {
	p.called.Add(1)
	return nil
}

func start(t *testing.T, strict bool) (*authtest.Pair, *managementauth.Store, string, *probe) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	addr := l.Addr().String()
	pair := authtest.New(t)
	pair.Write(t, 1, addr)
	var store *managementauth.Store
	if strict {
		store, err = managementauth.Open(pair.NodeDir, managementauth.Node)
		if err != nil {
			t.Fatal(err)
		}
	}
	s := NewServer(store)
	p := new(probe)
	cubebox.RegisterCubeboxMgrServer(s, p)
	health.RegisterHealthServer(s, p)
	t.Cleanup(s.Stop)
	go func() { _ = s.Serve(l) }()
	return pair, store, addr, p
}

func clientTLS(t *testing.T, pair *authtest.Pair, addr string) *tls.Config {
	t.Helper()
	store, err := managementauth.Open(pair.MasterDir, managementauth.Master)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := store.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := snap.ClientTLS(addr)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
func dial(t *testing.T, addr string, c credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}
func TestTCPPolicy(t *testing.T) {
	pair, _, addr, p := start(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cc := dial(t, addr, credentials.NewTLS(clientTLS(t, pair, addr)))
	c := cubebox.NewCubeboxMgrClient(cc)
	if _, err := c.List(ctx, &cubebox.ListCubeSandboxRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.InspectStorageVolumes(ctx, &cubebox.InspectStorageVolumesRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unexpected permission result: %v", err)
	}
	stream, err := health.NewHealthClient(cc).Watch(ctx, &health.HealthCheckRequest{})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stream: %v", err)
	}
	if n := p.called.Load(); n != 1 {
		t.Fatalf("want one authorized handler call, got %d", n)
	}
}
func TestWrongIdentityNeverReachesHandler(t *testing.T) {
	pair, _, addr, p := start(t, true)
	for _, name := range []string{"plaintext", "missing cert", "foreign issuer", "wrong endpoint"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cfg := clientTLS(t, pair, addr)
			switch name {
			case "missing cert":
				cfg.Certificates = nil
				cfg.GetClientCertificate = nil
			case "foreign issuer":
				other := authtest.New(t)
				other.Write(t, 1, addr)
				cfg.Certificates = clientTLS(t, other, addr).Certificates
			case "wrong endpoint":
				cfg.ServerName = "127.0.0.2"
			}
			creds := credentials.NewTLS(cfg)
			if name == "plaintext" {
				creds = insecure.NewCredentials()
			}
			ctx = metadata.AppendToOutgoingContext(ctx, "role", "master")
			if _, err := cubebox.NewCubeboxMgrClient(dial(t, addr, creds)).List(ctx, &cubebox.ListCubeSandboxRequest{}); err == nil || ctx.Err() != nil {
				t.Fatalf("expected transport rejection without waiting for the deadline: %v", err)
			}
		})
	}
	if p.called.Load() != 0 {
		t.Fatal("rejected caller reached a handler")
	}
}
func TestLegacyMode(t *testing.T) {
	_, _, addr, p := start(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := cubebox.NewCubeboxMgrClient(dial(t, addr, insecure.NewCredentials())).List(ctx, &cubebox.ListCubeSandboxRequest{})
	if err != nil || p.called.Load() != 1 {
		t.Fatalf("legacy TCP: %v", err)
	}
}

func TestRefusalReceiptStaysAtAdmission(t *testing.T) {
	pair, store, addr, p := start(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := cubebox.NewCubeboxMgrClient(dial(t, addr, credentials.NewTLS(clientTLS(t, pair, addr))))
	check := func(want []string, attempts ...string) {
		t.Helper()
		md := metadata.MD{}
		md.Set(managementauth.AttemptHeader, attempts...)
		var trailer metadata.MD
		_, err := client.Create(metadata.NewOutgoingContext(ctx, md), &cubebox.RunCubeSandboxRequest{}, grpc.Trailer(&trailer))
		if status.Code(err) != codes.Unauthenticated || status.Convert(err).Message() != "invalid client identity" {
			t.Fatalf("attempts %q: unexpected status %v", attempts, err)
		}
		if got := trailer.Get(managementauth.RefusalTrailer); !slices.Equal(got, want) {
			t.Fatalf("attempts %q: receipt %q, want %q", attempts, got, want)
		}
	}
	check(nil, "admitted")
	if p.called.Load() != 1 {
		t.Fatal("Create did not reach the handler before revocation")
	}
	authtest.EditBundle(t, pair.NodeDir, func(fields map[string]any) {
		fields["revision"] = 2
		fields["revokedPeerLeafSHA256"] = []string{fmt.Sprintf("%x", sha256.Sum256(pair.MasterDER))}
	})
	if ok, err := store.Reload(); !ok || err != nil {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	check([]string{"a"}, "a")
	id := strings.Repeat("a", 64)
	check([]string{id}, id)
	check(nil, id, id)
	check(nil)
	check(nil, "")
	check(nil, id+"a")
	if n := p.called.Load(); n != 1 {
		t.Fatalf("want one Create handler call, got %d", n)
	}
}

// A regular rotation preserves the previous connection. The later revocation
// must affect that same connection, even though it predates both changes.
func TestRotateThenRevokeOnOpenConnection(t *testing.T) {
	pair, store, addr, p := start(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call := func(cc *grpc.ClientConn) error {
		_, err := cubebox.NewCubeboxMgrClient(cc).List(ctx, &cubebox.ListCubeSandboxRequest{})
		return err
	}
	oldCert := sha256.Sum256(pair.MasterDER)
	oldTLS := clientTLS(t, pair, addr)
	old := dial(t, addr, credentials.NewTLS(oldTLS))
	if err := call(old); err != nil {
		t.Fatal(err)
	}
	pair.Write(t, 2, addr)
	if ok, err := store.Reload(); !ok || err != nil {
		t.Fatalf("rotate: %v, %v", ok, err)
	}
	if err := call(old); err != nil {
		t.Fatal(err)
	}
	nextTLS := clientTLS(t, pair, addr)
	verify := nextTLS.VerifyConnection
	nextTLS.VerifyConnection = func(cs tls.ConnectionState) error {
		if verify != nil {
			if err := verify(cs); err != nil {
				return err
			}
		}
		if sha256.Sum256(cs.PeerCertificates[0].Raw) != sha256.Sum256(pair.NodeDER) {
			return fmt.Errorf("new connection has stale server certificate")
		}
		return nil
	}
	fresh := dial(t, addr, credentials.NewTLS(nextTLS))
	if err := call(fresh); err != nil {
		t.Fatal(err)
	}
	authtest.EditBundle(t, pair.NodeDir, func(fields map[string]any) {
		fields["revision"] = 3
		fields["revokedPeerLeafSHA256"] = []string{fmt.Sprintf("%x", oldCert)}
	})
	if ok, err := store.Reload(); !ok || err != nil {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	if err := call(old); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("existing connection: %v", err)
	}
	if err := call(dial(t, addr, credentials.NewTLS(oldTLS))); err == nil || ctx.Err() != nil {
		t.Fatalf("reconnect: %v", err)
	}
	if err := call(fresh); err != nil {
		t.Fatal(err)
	}
	if p.called.Load() != 4 {
		t.Fatalf("unexpected handler calls: %d", p.called.Load())
	}
}

// Exercise certificates signed by the expected CA, independent of the
// Master-side credential loader (which also rejects these at startup).
func TestInvalidSignedClient(t *testing.T) {
	pair, _, addr, p := start(t, true)
	valid := clientTLS(t, pair, addr)
	for name, mutate := range map[string]func(*x509.Certificate){
		"wrong identity": func(c *x509.Certificate) { c.URIs[0].Opaque = "cubesandbox:other:master" },
		"wrong purpose":  func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} },
		"expired":        func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			pair.WriteWith(t, 2, addr, func(master, _ *x509.Certificate) { mutate(master) })
			var b struct{ CertChainPEM, KeyPEM string }
			if err := json.Unmarshal(authtest.ReadBundle(t, pair.MasterDir), &b); err != nil {
				t.Fatal(err)
			}
			leaf, err := tls.X509KeyPair([]byte(b.CertChainPEM), []byte(b.KeyPEM))
			if err != nil {
				t.Fatal(err)
			}
			cfg := valid.Clone()
			cfg.Certificates = []tls.Certificate{leaf}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c := cubebox.NewCubeboxMgrClient(dial(t, addr, credentials.NewTLS(cfg)))
			if _, err := c.List(ctx, &cubebox.ListCubeSandboxRequest{}); err == nil || ctx.Err() != nil || p.called.Load() != 0 {
				t.Fatalf("expected rejection before dispatch: %v", err)
			}
		})
	}
}

func TestMethodSet(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	addr := l.Addr().String()
	pair := authtest.New(t)
	pair.Write(t, 1, addr)
	store, err := managementauth.Open(pair.NodeDir, managementauth.Node)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(store)
	defer s.Stop()
	cubebox.RegisterCubeboxMgrServer(s, &cubebox.UnimplementedCubeboxMgrServer{})
	images.RegisterImagesServer(s, &images.UnimplementedImagesServer{})
	snapshot.RegisterSnapshotServer(s, &snapshot.UnimplementedSnapshotServer{})
	go func() { _ = s.Serve(l) }()
	cc := dial(t, addr, credentials.NewTLS(clientTLS(t, pair, addr)))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	denied := map[string]bool{
		cubebox.CubeboxMgr_InspectStorageVolumes_FullMethodName:     true,
		cubebox.CubeboxMgr_CleanupOrphanStorageFiles_FullMethodName: true,
		images.Images_ListImages_FullMethodName:                     true,
		images.Images_VolumeUtils_FullMethodName:                    true,
		snapshot.Snapshot_BatchStatus_FullMethodName:                true,
	}
	count := 0
	for svc, info := range s.GetServiceInfo() {
		for _, method := range info.Methods {
			full := "/" + svc + "/" + method.Name
			// Empty protobuf input decodes into every unary request here.
			// The generated stub's exact response proves the gate admitted it.
			err := cc.Invoke(ctx, full, &emptypb.Empty{}, &emptypb.Empty{})
			if denied[full] {
				if status.Code(err) != codes.PermissionDenied {
					t.Errorf("%s: expected permission denial, got %v", full, err)
				}
			} else if status.Code(err) != codes.Unimplemented || status.Convert(err).Message() != "method "+method.Name+" not implemented" {
				t.Errorf("%s: did not reach registered stub: %v", full, err)
			}
			count++
		}
	}
	if count != 24 || masterAllowed("/example.New/Method") {
		t.Fatal("unreviewed method set")
	}
}
