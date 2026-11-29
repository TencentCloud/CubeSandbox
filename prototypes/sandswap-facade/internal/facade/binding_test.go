// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package facade

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// startUnixServer serves handler on a Unix socket and returns its path.
func startUnixServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "operation.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return sock
}

func TestCubeletFetcherReadsTheBindingOverTheOperationSocket(t *testing.T) {
	sock := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/tinyvm/binding/sbx-1" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"sandbox_id":"sbx-1","sandfs_id":"sandfs-9","agent_id":"agent-9","api_key":"sk-9","facade_port":"49983"}`))
	}))
	f := NewCubeletFetcher(sock, time.Second)

	b, found, err := f.Fetch(context.Background(), "sbx-1")
	if err != nil || !found {
		t.Fatalf("fetch: found=%v err=%v", found, err)
	}
	if b.SandfsID != "sandfs-9" || b.APIKey != "sk-9" {
		t.Fatalf("wrong binding: %+v", b)
	}

	if _, found, err := f.Fetch(context.Background(), "unknown"); err != nil || found {
		t.Fatalf("unknown sandbox: found=%v err=%v", found, err)
	}
}

func TestCubeletFetcherSurfacesServerFailures(t *testing.T) {
	sock := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "cubelet is restarting", http.StatusServiceUnavailable)
	}))
	f := NewCubeletFetcher(sock, time.Second)
	if _, _, err := f.Fetch(context.Background(), "sbx-1"); err == nil {
		t.Fatal("a 5xx lookup must be an error, not \"not found\"")
	}
}

type countingFetcher struct {
	calls int32
	b     Binding
	found bool
	err   error
}

func (c *countingFetcher) Fetch(context.Context, string) (Binding, bool, error) {
	atomic.AddInt32(&c.calls, 1)
	return c.b, c.found, c.err
}

func TestBindingResolverCachesUntilTTL(t *testing.T) {
	f := &countingFetcher{b: Binding{SandfsID: "sandfs-1", APIKey: "k"}, found: true}
	r := NewBindingResolver(f, time.Minute)
	now := time.Unix(1000, 0)
	r.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		b, found, err := r.Lookup(context.Background(), "sb")
		if err != nil || !found || b.SandfsID != "sandfs-1" {
			t.Fatalf("lookup %d: b=%+v found=%v err=%v", i, b, found, err)
		}
	}
	if got := atomic.LoadInt32(&f.calls); got != 1 {
		t.Fatalf("binding fetched %d times, want 1 (first lookup only)", got)
	}

	now = now.Add(2 * time.Minute)
	if _, _, err := r.Lookup(context.Background(), "sb"); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&f.calls); got != 2 {
		t.Fatalf("an expired entry must be refetched, calls=%d", got)
	}
}

func TestBindingResolverDoesNotCacheLookupFailuresOrNots(t *testing.T) {
	f := &countingFetcher{err: errors.New("cubelet down")}
	r := NewBindingResolver(f, time.Minute)
	if _, _, err := r.Lookup(context.Background(), "sb"); err == nil {
		t.Fatal("lookup failure must surface")
	}
	if _, _, err := r.Lookup(context.Background(), "sb"); err == nil {
		t.Fatal("lookup failure must surface")
	}
	if got := atomic.LoadInt32(&f.calls); got != 2 {
		t.Fatalf("failures must not be cached, calls=%d", got)
	}

	f.err = nil
	f.found = false
	if _, found, err := r.Lookup(context.Background(), "sb"); err != nil || found {
		t.Fatalf("missing sandbox: found=%v err=%v", found, err)
	}
	if _, found, _ := r.Lookup(context.Background(), "sb"); found {
		t.Fatal("a missing sandbox must stay missing")
	}
	if got := atomic.LoadInt32(&f.calls); got != 4 {
		t.Fatalf("404s must not be cached either, calls=%d", got)
	}
}
