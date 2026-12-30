// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package grpcconn

import (
	"context"
	"crypto/x509"
	"errors"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
	"google.golang.org/grpc/credentials"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

func TestWorkerConnUninitialized(t *testing.T) {
	oldPool := connPool
	t.Cleanup(func() { connPool = oldPool })
	connPool = nil
	CloseWorkerConn("127.0.0.1:12345")
	if err := InitTLS(t.Context(), nil); err == nil {
		t.Fatal("accepted nil TLS store")
	}
	if _, err := GetWorkerConn(t.Context(), "127.0.0.1:12345"); err == nil {
		t.Fatal("accepted request without initialization")
	}
}

func testPool(t *testing.T, store *managementauth.Store) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	old := connPool
	wc := newTLSWorkerPool(ctx, store, &config.CubeletConf{
		Grpc: &config.GrpcConf{CleanConnTaskIntervalInMin: 1, CleanConnTaskRoutinePoolSize: 2},
	})
	connPool = &workerGrpcConnPool{ctx: ctx, strict: wc}
	done := make(chan struct{})
	go func() {
		wc.checkWorkerConn()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		connPool = old
	})
	return cancel
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func serve(t *testing.T, l net.Listener, s *grpc.Server) {
	t.Helper()
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
}

func borrow(t *testing.T, ua, addr string) grpcpool.Conn {
	t.Helper()
	c, err := GetWorkerConn(constants.WithUA(t.Context(), ua), addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func waitClosed(t *testing.T, cc *grpc.ClientConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for state := cc.GetState(); state != connectivity.Shutdown; state = cc.GetState() {
		if !cc.WaitForStateChange(ctx, state) {
			t.Fatalf("connection still %v", state)
		}
	}
}

type pausedPool struct {
	grpcpool.Pool
	started, resume chan struct{}
}

func (p *pausedPool) Get() (grpcpool.Conn, error) {
	close(p.started)
	<-p.resume
	return p.Pool.Get()
}

func TestEvictWhileBorrowingCachedPool(t *testing.T) {
	addr := startNode(t, false).addr
	c := borrow(t, "test", addr)
	_ = c.Close()
	key := poolKey{ua: "test", addr: addr}
	connPool.strict.mu.Lock()
	p := &pausedPool{connPool.strict.cache[key], make(chan struct{}), make(chan struct{})}
	connPool.strict.cache[key] = p
	connPool.strict.mu.Unlock()
	result := make(chan error, 1)
	go func() {
		c, err := GetWorkerConn(constants.WithUA(t.Context(), "test"), addr)
		if err == nil {
			_ = c.Close()
		}
		result <- err
	}()
	select {
	case <-p.started:
	case <-time.After(5 * time.Second):
		t.Fatal("expected a cache hit")
	}
	CloseWorkerConn(addr)
	close(p.resume)
	if err := <-result; !errors.Is(err, grpcpool.ErrClosed) {
		t.Fatalf("expected eviction to stop the pending borrow, got %v", err)
	}
}

func TestCloseWorkerConnAcrossUserAgents(t *testing.T) {
	first, other := listen(t), listen(t)
	addr := first.Addr().String()
	pair := authtest.New(t)
	const one = "urn:cubesandbox:demo:node:n01"
	const two = "urn:cubesandbox:demo:node:n02"
	for _, l := range []net.Listener{first, other} {
		id := one
		if l == other {
			id = two
		}
		pair.WriteWith(t, 1, l.Addr().String(), func(_, n *x509.Certificate) {
			n.URIs[0] = &url.URL{Scheme: "urn", Opaque: id[4:]}
		})
		authtest.EditBundle(t, pair.NodeDir, func(m map[string]any) { m["selfURI"] = id })
		st, err := managementauth.Open(pair.NodeDir, managementauth.Node)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := st.Current()
		if err != nil {
			t.Fatal(err)
		}
		serve(t, l, grpc.NewServer(grpc.Creds(credentials.NewTLS(snap.ServerTLS()))))
	}
	authtest.EditBundle(t, pair.MasterDir, func(m map[string]any) {
		m["nodes"] = map[string]string{addr: one, other.Addr().String(): two}
	})
	master, err := managementauth.Open(pair.MasterDir, managementauth.Master)
	if err != nil {
		t.Fatal(err)
	}
	stop := testPool(t, master)
	a := borrow(t, "one", addr)
	b := borrow(t, "two", addr)
	c := borrow(t, "", addr)
	d := borrow(t, "one", other.Addr().String())
	if a.Value() == b.Value() || borrow(t, "one", addr).Value() != a.Value() {
		t.Fatal("incorrect UA grouping")
	}
	CloseWorkerConn(addr)
	for _, lease := range []grpcpool.Conn{a, b, c} {
		waitClosed(t, lease.Value())
	}
	if d.Value().GetState() == connectivity.Shutdown || borrow(t, "one", other.Addr().String()).Value() != d.Value() {
		t.Fatal("unrelated pool was evicted")
	}

	released := borrow(t, "released", addr)
	_ = released.Close()
	connPool.strict.sweep(time.Now().Add(time.Second))
	waitClosed(t, released.Value())
	if d.Value().GetState() == connectivity.Shutdown {
		t.Fatal("sweep closed a borrowed connection")
	}

	idle := borrow(t, "idle", addr)
	_ = idle.Close()
	var wg sync.WaitGroup
	wg.Go(func() { connPool.strict.sweep(time.Now()) })
	wg.Go(func() { CloseWorkerConn(addr) })
	wg.Go(stop)
	wg.Wait()
	waitClosed(t, idle.Value())
	waitClosed(t, d.Value())
	if _, err := GetWorkerConn(t.Context(), addr); !errors.Is(err, context.Canceled) {
		t.Fatalf("borrow after shutdown: %v", err)
	}
}
