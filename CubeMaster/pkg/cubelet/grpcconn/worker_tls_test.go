// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package grpcconn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	grpcpool "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/grpc-middleware/pool"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	health "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type testNode struct {
	health.UnimplementedHealthServer
	addr            string
	pair            *authtest.Pair
	master          *managementauth.Store
	calls           atomic.Int32
	hellos          atomic.Int32
	stopPool        context.CancelFunc
	clients         chan []byte
	blocked, resume chan struct{}
}

func (n *testNode) Check(ctx context.Context, req *health.HealthCheckRequest) (*health.HealthCheckResponse, error) {
	n.calls.Add(1)
	p, _ := peer.FromContext(ctx)
	n.clients <- p.AuthInfo.(credentials.TLSInfo).State.PeerCertificates[0].Raw
	if req.Service == "slow" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-n.resume:
		}
	}
	return &health.HealthCheckResponse{}, nil
}

func startNode(t *testing.T, blockHandshake bool) *testNode {
	t.Helper()
	l := listen(t)
	n := &testNode{
		addr: l.Addr().String(), pair: authtest.New(t),
		clients: make(chan []byte, 8), blocked: make(chan struct{}), resume: make(chan struct{}),
	}
	n.pair.Write(t, 1, n.addr)
	master, err := managementauth.Open(n.pair.MasterDir, managementauth.Master)
	if err != nil {
		t.Fatal(err)
	}
	n.master = master
	node, err := managementauth.Open(n.pair.NodeDir, managementauth.Node)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := node.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg := snap.ServerTLS()
	if blockHandshake {
		var once sync.Once
		cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			n.hellos.Add(1)
			first := false
			once.Do(func() {
				first = true
				close(n.blocked)
			})
			if !first {
				return nil, nil
			}
			select {
			case <-n.resume:
				return nil, nil
			case <-hello.Context().Done():
				return nil, hello.Context().Err()
			}
		}
	}
	s := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)))
	health.RegisterHealthServer(s, n)
	cubebox.RegisterCubeboxMgrServer(s, &refusingNode{})
	serve(t, l, s)
	n.stopPool = testPool(t, master)
	return n
}

type refusingNode struct {
	cubebox.UnimplementedCubeboxMgrServer
	mu   sync.Mutex
	last string
}

func (n *refusingNode) Create(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	ids := metadata.ValueFromIncomingContext(ctx, managementauth.AttemptHeader)
	if len(ids) != 1 || ids[0] == "" {
		return nil, status.Error(codes.Internal, "missing attempt")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	previous := n.last
	n.last = ids[0]
	code := codes.Unauthenticated
	switch req.RequestID {
	case "missing":
		ids = nil
	case "duplicate":
		ids = append(ids, ids[0])
	case "stale":
		ids = []string{previous}
	case "timeout":
		code = codes.DeadlineExceeded
	case "canceled":
		code = codes.Canceled
	}
	md := metadata.MD{}
	md.Set(managementauth.RefusalTrailer, ids...)
	if err := grpc.SetTrailer(ctx, md); err != nil {
		return nil, err
	}
	return nil, status.Error(code, "refused")
}

func TestWorkerConnRequiresExactRefusal(t *testing.T) {
	n := startNode(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	client := cubebox.NewCubeboxMgrClient(borrow(t, "", n.addr).Value())
	for _, mode := range []string{"valid", "stale", "stale", "missing", "duplicate", "timeout", "canceled"} {
		_, err := client.Create(ctx, &cubebox.RunCubeSandboxRequest{RequestID: mode})
		want := codes.Unauthenticated
		if mode == "timeout" {
			want = codes.DeadlineExceeded
		} else if mode == "canceled" {
			want = codes.Canceled
		}
		if status.Code(err) != want || RejectedBeforeHandler(err) != (mode == "valid") || RejectedBeforeHandler(errors.Join(err, context.Canceled)) {
			t.Fatalf("%s: %v, refusal = %v", mode, err, RejectedBeforeHandler(err))
		}
	}
}

func TestWorkerConnCanceledBeforeDispatch(t *testing.T) {
	n := startNode(t, false)
	client := cubebox.NewCubeboxMgrClient(borrow(t, "", n.addr).Value())

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := client.Create(canceled, &cubebox.RunCubeSandboxRequest{})
	if status.Code(err) != codes.Canceled || !RejectedBeforeHandler(err) {
		t.Errorf("pre-canceled Create: %v, refusal = %v", err, RejectedBeforeHandler(err))
	}

	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	_, err = client.Update(expired, &cubebox.UpdateCubeSandboxRequest{})
	if status.Code(err) != codes.DeadlineExceeded || !RejectedBeforeHandler(err) {
		t.Errorf("expired Update: %v, refusal = %v", err, RejectedBeforeHandler(err))
	}
}

func (n *testNode) reload(t *testing.T) {
	t.Helper()
	if changed, err := n.master.Reload(); err != nil || !changed {
		t.Fatalf("reload changed=%v err=%v", changed, err)
	}
}

func (n *testNode) expectClient(t *testing.T, der []byte) {
	t.Helper()
	select {
	case got := <-n.clients:
		if !bytes.Equal(got, der) {
			t.Fatal("RPC used the wrong client certificate")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RPC did not reach node")
	}
}

func TestWorkerConnDoesNotDowngradeToPlaintext(t *testing.T) {
	l := listen(t)
	serve(t, l, grpc.NewServer())
	addr := l.Addr().String()
	pair := authtest.New(t)
	pair.Write(t, 1, addr)
	store, err := managementauth.Open(pair.MasterDir, managementauth.Master)
	if err != nil {
		t.Fatal(err)
	}
	testPool(t, store)
	if c, err := GetWorkerConn(t.Context(), addr); err == nil {
		_ = c.Close()
		t.Fatal("TLS worker pool connected to a plaintext node")
	}
}

type borrowResult struct {
	lease grpcpool.Conn
	err   error
}

func borrowAsync(ctx context.Context, addr string) <-chan borrowResult {
	ch := make(chan borrowResult, 1)
	go func() {
		c, err := GetWorkerConn(ctx, addr)
		ch <- borrowResult{c, err}
	}()
	return ch
}

func awaitBorrow(t *testing.T, result <-chan borrowResult) borrowResult {
	t.Helper()
	select {
	case got := <-result:
		if got.lease != nil {
			t.Cleanup(func() { _ = got.lease.Close() })
		}
		return got
	case <-time.After(6 * time.Second):
		t.Fatal("borrow stalled")
		return borrowResult{}
	}
}

// The first handshake is blocked. Under the pool mutex a registered second
// acquisition has already committed to dialing or to waiting on this key.
func awaitSecond(t *testing.T, n *testNode) {
	t.Helper()
	wc := connPool.strict
	wait := time.Now().Add(2 * time.Second)
	for {
		wc.mu.Lock()
		pending := len(wc.pending)
		wc.mu.Unlock()
		if pending >= 2 || n.hellos.Load() > 1 {
			return
		}
		if time.Now().After(wait) {
			t.Fatal("second acquisition never appeared")
		}
		time.Sleep(time.Millisecond)
	}
}

func startBlocked(t *testing.T, n *testNode, ctx context.Context) <-chan borrowResult {
	t.Helper()
	a := borrowAsync(ctx, n.addr)
	select {
	case <-n.blocked:
		return a
	case <-time.After(3 * time.Second):
		t.Fatal("first handshake did not start")
		return nil
	}
}

func TestColdMissSharesTLSHandshake(t *testing.T) {
	n := startNode(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := startBlocked(t, n, ctx)
	b := borrowAsync(ctx, n.addr)
	awaitSecond(t, n)
	// Cleanup RPCs can use a detached deadline after acquisition.
	cancel()
	close(n.resume)
	x, y := awaitBorrow(t, a), awaitBorrow(t, b)
	if x.err != nil || y.err != nil {
		t.Fatalf("unexpected errors %v, %v", x.err, y.err)
	}
	if got := n.hellos.Load(); got != 1 {
		t.Fatalf("got %d TLS handshakes for one cache key, want 1", got)
	}
	if x.lease == y.lease || x.lease.Value() != y.lease.Value() {
		t.Fatal("expected separate leases on one connection")
	}
	_ = x.lease.Close()
	checkCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if _, err := health.NewHealthClient(y.lease.Value()).Check(checkCtx, &health.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if n.hellos.Load() != 1 || borrow(t, "", n.addr).Value() != y.lease.Value() {
		t.Fatal("cached connection lost")
	}
}

func TestColdDialDoesNotBlockOtherUserAgents(t *testing.T) {
	n := startNode(t, true)
	first := startBlocked(t, n, t.Context())
	other := awaitBorrow(t, borrowAsync(constants.WithUA(t.Context(), "other"), n.addr))
	close(n.resume)
	got := awaitBorrow(t, first)
	if got.err != nil || other.err != nil || got.lease.Value() == other.lease.Value() || n.hellos.Load() != 2 {
		t.Fatal("different user agents must be able to dial independently")
	}
}

func TestJoinedDialReplacement(t *testing.T) {
	for _, action := range []string{"evict", "rotate", "shutdown", "cancel-on-rotation", "rotate-after-wake"} {
		t.Run(action, func(t *testing.T) {
			n := startNode(t, true)
			ctx := t.Context()
			a := startBlocked(t, n, ctx)
			waitCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			b := borrowAsync(waitCtx, n.addr)
			awaitSecond(t, n)
			var fresh grpcpool.Conn
			switch action {
			case "evict":
				CloseWorkerConn(n.addr)
			case "rotate", "cancel-on-rotation", "rotate-after-wake":
				if action != "rotate" {
					cancel()
				}
				n.pair.Write(t, 2, n.addr)
				n.reload(t)
				// Deliver the watcher update while the old handshake is stalled.
				wc := connPool.strict
				wc.mu.Lock()
				if action == "rotate-after-wake" {
					// Model a successful notification immediately before
					// rotation, with the waiter still outside the lock.
					for k := range wc.dialing {
						wc.finishDialLocked(k, nil)
					}
				}
				_, err := wc.refreshLocked()
				wc.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			case "shutdown":
				n.stopPool()
			}
			waiter := awaitBorrow(t, b)
			if action != "shutdown" {
				fresh = borrow(t, "", n.addr)
			}
			close(n.resume)
			leader := awaitBorrow(t, a)
			if action == "rotate" {
				if waiter.err != nil || leader.err != nil || waiter.lease.Value() != fresh.Value() || leader.lease.Value() != fresh.Value() {
					t.Fatalf("not on replacement: %v %v", waiter.err, leader.err)
				}
				if _, err := health.NewHealthClient(fresh.Value()).Check(ctx, &health.HealthCheckRequest{}); err != nil {
					t.Fatal(err)
				}
				n.expectClient(t, n.pair.MasterDER)
			} else if action == "cancel-on-rotation" || action == "rotate-after-wake" {
				if !errors.Is(waiter.err, context.Canceled) || leader.err != nil || leader.lease.Value() != fresh.Value() {
					t.Fatalf("canceled waiter retried or blocked the leader: %v %v", waiter.err, leader.err)
				}
			} else if action == "shutdown" {
				if !errors.Is(leader.err, context.Canceled) || !(errors.Is(waiter.err, context.Canceled) || errors.Is(waiter.err, grpcpool.ErrClosed)) {
					t.Fatalf("unexpected shutdown errors: %v %v", waiter.err, leader.err)
				}
			} else if !errors.Is(waiter.err, grpcpool.ErrClosed) || !errors.Is(leader.err, grpcpool.ErrClosed) {
				t.Fatalf("stale acquisition survived close: %v %v", waiter.err, leader.err)
			}
			if fresh != nil && (n.hellos.Load() != 2 || borrow(t, "", n.addr).Value() != fresh.Value()) {
				t.Fatal("late dial overwrote the new pool")
			}
		})
	}
}

func TestColdDialSharesFailureThenRetries(t *testing.T) {
	n := startNode(t, true)
	a := startBlocked(t, n, t.Context())
	b := borrowAsync(t.Context(), n.addr)
	awaitSecond(t, n)
	x, y := awaitBorrow(t, a), awaitBorrow(t, b)
	close(n.resume)
	if !errors.Is(x.err, context.DeadlineExceeded) || !errors.Is(y.err, context.DeadlineExceeded) || n.hellos.Load() != 1 {
		t.Fatalf("expected one timed-out dial: %v %v, hellos=%d", x.err, y.err, n.hellos.Load())
	}
	retry := borrow(t, "", n.addr)
	if retry.Value() == nil || n.hellos.Load() != 2 {
		t.Fatal("failure poisoned later calls")
	}
}

func TestWorkerConnInvalidatesInFlightDial(t *testing.T) {
	for _, action := range []string{"evict", "rotate"} {
		t.Run(action, func(t *testing.T) {
			n := startNode(t, true)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				c, err := GetWorkerConn(ctx, n.addr)
				if err == nil {
					defer c.Close()
					_, err = health.NewHealthClient(c.Value()).Check(ctx, &health.HealthCheckRequest{})
				}
				result <- err
			}()
			select {
			case <-n.blocked:
			case <-ctx.Done():
				t.Fatal("handshake did not start")
			}
			if action == "evict" {
				CloseWorkerConn(n.addr)
			} else {
				n.pair.Write(t, 2, n.addr)
				n.reload(t)
			}
			close(n.resume)
			err := <-result
			if action == "evict" {
				if !errors.Is(err, grpcpool.ErrClosed) || n.calls.Load() != 0 {
					t.Fatalf("evicted dial returned %v, calls=%d", err, n.calls.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			n.expectClient(t, n.pair.MasterDER)
			if n.calls.Load() != 1 {
				t.Fatalf("calls=%d, expected one dispatch", n.calls.Load())
			}
		})
	}
}

func TestWorkerConnRotationAndRevocation(t *testing.T) {
	n := startNode(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if _, err := GetWorkerConn(ctx, "192.0.2.1:1234"); err == nil {
		t.Fatal("unregistered address accepted")
	}
	originalNode := sha256.Sum256(n.pair.NodeDER)
	old := borrow(t, "", n.addr)
	client := health.NewHealthClient(old.Value())
	slow := make(chan error, 1)
	go func() {
		_, err := client.Check(ctx, &health.HealthCheckRequest{Service: "slow"})
		slow <- err
	}()
	n.expectClient(t, n.pair.MasterDER)
	n.pair.Write(t, 2, n.addr)
	n.reload(t)
	fresh := borrow(t, "", n.addr)
	if _, err := health.NewHealthClient(fresh.Value()).Check(ctx, &health.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	n.expectClient(t, n.pair.MasterDER)
	close(n.resume)
	if err := <-slow; err != nil {
		t.Fatalf("old RPC interrupted: %v", err)
	}

	authtest.EditBundle(t, n.pair.MasterDir, func(fields map[string]any) {
		fields["revision"] = 3
		fields["revokedPeerLeafSHA256"] = []string{fmt.Sprintf("%x", originalNode)}
	})
	n.reload(t)
	for _, lease := range []grpcpool.Conn{old, fresh} {
		c := health.NewHealthClient(lease.Value())
		if _, err := c.Check(ctx, &health.HealthCheckRequest{}); status.Code(err) != codes.Unauthenticated || !RejectedBeforeHandler(err) {
			t.Fatalf("revoked unary call: %v", err)
		} else if RejectedBeforeHandler(status.Convert(err).Err()) || RejectedBeforeHandler(errors.Join(err, context.Canceled)) {
			t.Fatal("wire-equivalent or joined error was classified as local")
		}
		if _, err := c.Watch(ctx, &health.HealthCheckRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("revoked stream: %v", err)
		}
	}
	if n.calls.Load() != 2 {
		t.Fatalf("unexpected dispatch count %d", n.calls.Load())
	}
	_ = old.Close()
	waitClosed(t, old.Value())
}
