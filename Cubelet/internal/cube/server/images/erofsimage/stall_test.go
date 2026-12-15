// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A manifest host that never answers (connection refused on every attempt)
// must give up once the stall window passes, not after the ~90s a full set
// of retries would take.
func TestPrepareGivesUpAtTheStallWindowWhenTheManifestNeverArrives(t *testing.T) {
	e := newEnv(t)
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closed.Close() // every request to closed.URL now fails to connect.

	p := e.preparer()
	p.StallTimeout = 300 * time.Millisecond
	p.RetryBackoff = 10 * time.Second
	p.MaxRetryBackoff = 30 * time.Second
	req := Request{
		ManifestURL: closed.URL + "/cube/template/artifact/manifest?artifact_id=rfs-1",
		Token:       testToken,
		ImagePath:   e.imagePath,
	}

	start := time.Now()
	err := p.Prepare(context.Background(), req)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Prepare succeeded although the manifest host is unreachable")
	}
	if !errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want it to wrap ErrNoProgress", err)
	}
	if !strings.Contains(err.Error(), "last error:") {
		t.Fatalf("err = %v, want it to keep the last underlying error", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Prepare took %s, want it to give up at the stall window, not after retrying for ~90s", elapsed)
	}
	e.requireNoLeftovers(t, false)
}

// An object whose every request fails (503 here; a reset connection fails
// the same way) must give up once the stall window passes, with no blob or
// temporary file left behind.
func TestPrepareGivesUpAtTheStallWindowWhenAnObjectNeverProgresses(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	p := e.preparer()
	p.StallTimeout = 300 * time.Millisecond
	p.RetryBackoff = 10 * time.Second
	p.MaxRetryBackoff = 30 * time.Second

	start := time.Now()
	err := p.Prepare(context.Background(), e.request(m, f))
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Prepare succeeded although one object always fails")
	}
	if !errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want it to wrap ErrNoProgress", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Prepare took %s, want it to give up at the stall window", elapsed)
	}
	e.requireNoLeftovers(t, false)
}

// A handler that never answers at all must still be cut off at the stall
// window, even though the response-header timeout of the client it is
// talking to is far longer (60s, the default).
func TestPrepareGivesUpAtTheStallWindowWhenTheManifestHandlerHangs(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers; only the stall watch ends this.
	}))
	defer srv.Close()

	p := e.preparer()
	p.StallTimeout = 300 * time.Millisecond
	req := Request{
		ManifestURL: srv.URL + "/cube/template/artifact/manifest?artifact_id=rfs-1",
		Token:       testToken,
		ImagePath:   e.imagePath,
	}

	start := time.Now()
	err := p.Prepare(context.Background(), req)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Prepare succeeded although the manifest handler never answers")
	}
	if !errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want it to wrap ErrNoProgress", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Prepare took %s, want it cut off at the stall window although the response-header timeout is 60s", elapsed)
	}
	e.requireNoLeftovers(t, false)
}

// An object that keeps arriving, just slowly, is never cut short: each
// chunk resets the stall window, however long the whole transfer takes.
func TestPrepareSucceedsWhenAnObjectKeepsMakingSlowProgress(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l1.erofs.zst"
	compressedFull := compressCached(f.blobs[key])
	m.setOverride(key, streamSlowly(compressedFull, 1600, 100*time.Millisecond))

	p := e.preparer()
	p.StallTimeout = 300 * time.Millisecond

	start := time.Now()
	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 3*p.StallTimeout {
		t.Fatalf("transfer took %s, want it to exceed 3x the stall window for this test to mean anything", elapsed)
	}
	e.requireComposite(t, f)
}

// streamSlowly answers with data in small chunks, flushing and sleeping
// between them, so the transfer takes much longer than one stall window
// while still making steady progress.
func streamSlowly(data []byte, chunk int, sleep time.Duration) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		remaining := data
		fl, _ := w.(http.Flusher)
		for len(remaining) > 0 {
			n := chunk
			if n > len(remaining) {
				n = len(remaining)
			}
			_, _ = w.Write(remaining[:n])
			if fl != nil {
				fl.Flush()
			}
			remaining = remaining[n:]
			if len(remaining) > 0 {
				time.Sleep(sleep)
			}
		}
	}
}

// A request that fails once and succeeds on the immediate retry is
// unaffected by the stall watch: this is the pre-existing retry-then-succeed
// behavior.
func TestPrepareSucceedsWhenAnObjectFailsOnceThenSucceeds(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	var calls int32
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(compressCached(f.blobs[key]))
	})

	p := e.preparer()
	p.StallTimeout = 300 * time.Millisecond

	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	if calls < 2 {
		t.Fatalf("object requested %d times, want at least 2 (one failure, one success)", calls)
	}
}

// The stall window is shared by the whole Prepare, not per object: one
// object's steady progress keeps it from firing while a different object
// keeps failing outright. That failing object is still bounded by its own
// small retry limit, and that -- not the stall window -- is what ends the
// call.
func TestPrepareStallWindowIsSharedAcrossObjects(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)

	failKey := "erofs/layers/c/l0.erofs.zst"
	m.setOverride(failKey, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	slowKey := "erofs/layers/c/l1.erofs.zst"
	m.setOverride(slowKey, streamSlowly(compressCached(f.blobs[slowKey]), 1600, 100*time.Millisecond))

	p := e.preparer()
	p.StallTimeout = 300 * time.Millisecond
	p.RetryAttempts = 3
	// Each backoff gap alone exceeds the stall window; only the slow
	// object's steady progress keeps the shared clock from firing.
	p.RetryBackoff = 200 * time.Millisecond
	p.MaxRetryBackoff = 400 * time.Millisecond

	err := p.Prepare(context.Background(), e.request(m, f))
	if err == nil {
		t.Fatal("Prepare succeeded although one object always fails")
	}
	if errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want the failing object's own attempt limit to end it, "+
			"not the stall window (a different object's steady progress must keep the shared window alive)", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("after %d attempts", p.RetryAttempts)) {
		t.Fatalf("err = %v, want the failing object's own attempt limit to be what ends it", err)
	}
	e.requireNoLeftovers(t, false)
}

// A negative StallTimeout turns the window off entirely: a persistently
// failing request runs all the way to its own RetryAttempts limit, and that
// error never wraps ErrNoProgress.
func TestPrepareWithNegativeStallTimeoutRunsToRetryExhaustion(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	p := e.preparer()
	p.StallTimeout = -1
	p.RetryBackoff = time.Millisecond
	p.MaxRetryBackoff = 5 * time.Millisecond

	err := p.Prepare(context.Background(), e.request(m, f))
	if err == nil {
		t.Fatal("Prepare succeeded although one object always fails")
	}
	if errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, StallTimeout < 0 must disable the window entirely", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("after %d attempts", DefaultRetryAttempts)) {
		t.Fatalf("err = %v, want it to run all the way to the default retry limit", err)
	}
	e.requireNoLeftovers(t, false)
}

func TestParseStallTimeout(t *testing.T) {
	tests := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{raw: "", want: DefaultStallTimeout},
		{raw: "20s", want: 20 * time.Second},
		{raw: "0", want: 0},
		{raw: "-1s", want: DefaultStallTimeout, wantErr: true},
		{raw: "abc", want: DefaultStallTimeout, wantErr: true},
		{raw: " 5s ", want: 5 * time.Second},
		{raw: "5ns", want: DefaultStallTimeout, wantErr: true},
		{raw: "999ms", want: DefaultStallTimeout, wantErr: true},
		{raw: "1s", want: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := parseStallTimeout(tt.raw)
			if got != tt.want {
				t.Errorf("parseStallTimeout(%q) = %v, want %v", tt.raw, got, tt.want)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("parseStallTimeout(%q) err = %v, wantErr %v", tt.raw, err, tt.wantErr)
			}
		})
	}
}

// An explicit Preparer.StallTimeout, including a negative one, takes
// precedence over the environment-derived default: stallTimeout itself
// never consults the environment when the field is set.
func TestPreparerStallTimeoutPrefersTheExplicitFieldOverTheEnvironment(t *testing.T) {
	p := &Preparer{StallTimeout: 42 * time.Millisecond}
	if got := p.stallTimeout(); got != 42*time.Millisecond {
		t.Fatalf("stallTimeout() = %v, want the explicit field value 42ms", got)
	}

	// Disabling the window for a negative value is watchProgress's job
	// (window <= 0), not stallTimeout's: it must return the field as is.
	p2 := &Preparer{StallTimeout: -1}
	if got := p2.stallTimeout(); got != -1 {
		t.Fatalf("stallTimeout() = %v, want the explicit negative field value", got)
	}
}
