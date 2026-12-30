// SPDX-License-Identifier: Apache-2.0
package grpcconn

import (
	"context"
	"crypto/x509"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// Keep the original listener alive. This checks retirement even when
// the old endpoint has not stopped serving.
func TestNodeAddressMove(t *testing.T) {
	a := listen(t)
	_, port, err := net.SplitHostPort(a.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.2", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	from, to := a.Addr().String(), b.Addr().String()
	other := listen(t)
	steady := other.Addr().String()
	pair := authtest.New(t)
	pair.WriteWith(t, 1, from, func(_, n *x509.Certificate) {
		n.IPAddresses = nil
		n.DNSNames = []string{"n01.cubelet.invalid"}
	})
	update := func(rev int, addr string) {
		authtest.EditBundle(t, pair.MasterDir, func(m map[string]any) {
			delete(m, "nodes")
			m["revision"] = rev
			m["namedNodes"] = map[string]string{addr: "urn:cubesandbox:demo:node:n01", steady: "urn:cubesandbox:demo:node:n02"}
		})
	}
	node, err := managementauth.Open(pair.NodeDir, managementauth.Node)
	if err != nil {
		t.Fatalf("open fixed node credential without IP SAN: %v", err)
	}
	snap, err := node.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []net.Listener{a, b} {
		srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(snap.ServerTLS())))
		pb.RegisterHealthServer(srv, health.NewServer())
		serve(t, l, srv)
	}
	// Issue a second node under the same authorities before starting the Master.
	pair.WriteWith(t, 2, steady, func(_, n *x509.Certificate) {
		n.IPAddresses = nil
		n.URIs = []*url.URL{{Scheme: "urn", Opaque: "cubesandbox:demo:node:n02"}}
		n.DNSNames = []string{"n02.cubelet.invalid"}
	})
	authtest.EditBundle(t, pair.NodeDir, func(m map[string]any) { m["selfURI"] = "urn:cubesandbox:demo:node:n02" })
	n2, err := managementauth.Open(pair.NodeDir, managementauth.Node)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := n2.Current()
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(ns.ServerTLS())))
	pb.RegisterHealthServer(srv, health.NewServer())
	serve(t, other, srv)
	update(1, from)
	master, err := managementauth.Open(pair.MasterDir, managementauth.Master)
	if err != nil {
		t.Fatal(err)
	}
	testPool(t, master)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func(cc *grpc.ClientConn, want codes.Code) {
		r, err := pb.NewHealthClient(cc).Check(ctx, &pb.HealthCheckRequest{})
		if status.Code(err) != want || (want == codes.OK && r.GetStatus() != pb.HealthCheckResponse_SERVING) {
			t.Fatalf("check: %v %v want %v", r, err, want)
		}
	}
	reject := func(addr string) {
		if lease, err := GetWorkerConn(ctx, addr); err == nil {
			_ = lease.Close()
			t.Fatal("accepted unregistered endpoint")
		}
	}
	old := borrow(t, "same", from)
	unchanged := borrow(t, "steady", steady)
	check(unchanged.Value(), codes.OK)
	check(old.Value(), codes.OK)
	reject(to)
	update(2, to)
	if ok, err := master.Reload(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	check(old.Value(), codes.Unauthenticated)
	check(unchanged.Value(), codes.OK)
	reject(from)
	current := borrow(t, "same", to)
	check(current.Value(), codes.OK)
	update(3, from)
	if ok, err := master.Reload(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	check(current.Value(), codes.Unauthenticated)
	check(old.Value(), codes.Unauthenticated)
	reject(to)
	check(borrow(t, "same", from).Value(), codes.OK)
	check(unchanged.Value(), codes.OK)
	t.Log("moved and returned with the same certificate, 3 checks on each node succeeded, 3 unregistered dials and 3 obsolete lease calls denied")
}
