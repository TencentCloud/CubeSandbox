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
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
)

func TestPrepareBuildsTheCompositeImage(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	e.requireNoLeftovers(t, true)
	if got, want := e.cloner.offsets, []int64{0, 4096, 24576, 40960}; len(got) != len(want) {
		t.Fatalf("clone offsets %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("clone offsets %v, want %v", got, want)
			}
		}
	}
	for key, n := range m.servedCount() {
		if n != 1 {
			t.Errorf("object %s downloaded %d times", key, n)
		}
	}
}

// A manifest URL that still carries a legacy "token" query parameter is
// stripped of it before any request is made; the token travels only in the
// header.
func TestPrepareStripsALegacyManifestURLTokenFromEveryRequestURL(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	req := e.request(m, f)
	req.ManifestURL = m.URL + "/cube/template/artifact/manifest?" + url.Values{"artifact_id": {"rfs-1"}, "token": {testToken}}.Encode()

	if err := e.preparer().Prepare(context.Background(), req); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
}

func TestPrepareDownloadsOnlyMissingBlobs(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	shared := f.blobs["erofs/layers/c/l0.erofs.zst"]
	if err := os.MkdirAll(e.blobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(shared), "sha256:")), shared, 0o444); err != nil {
		t.Fatal(err)
	}

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	served := m.servedCount()
	if served["erofs/layers/c/l0.erofs.zst"] != 0 || len(served) != 3 {
		t.Fatalf("served %v; want the three objects not already in blobs/", served)
	}
}

func TestPrepareSkipsAnImageAlreadyBuiltFromTheManifest(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatal(err)
	}
	m.Close()
	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("an image already built from the expected manifest must not be fetched again: %v", err)
	}
}

func TestPrepareRefusesAnImageRecordedForAnotherManifest(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatal(err)
	}
	tampered := digestOf([]byte("tampered"))
	if err := pmem.WriteRootfsRecord(e.imagePath, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: tampered}); err != nil {
		t.Fatal(err)
	}
	before := m.servedCount()

	err := e.preparer().Prepare(context.Background(), e.request(m, f))
	if !errors.Is(err, pmem.ErrRootfsManifestMismatch) {
		t.Fatalf("Prepare = %v, want ErrRootfsManifestMismatch", err)
	}
	if !strings.Contains(err.Error(), tampered) || !strings.Contains(err.Error(), f.digest) {
		t.Fatalf("error %q must name the recorded and the required digest", err)
	}
	if after := m.servedCount(); len(after) != len(before) {
		t.Fatalf("refused image was rebuilt: served %v, before %v", after, before)
	}
	if got, _ := pmem.RootfsManifestDigest(e.imagePath); got != tampered {
		t.Fatalf("refused image record was rewritten to %s", got)
	}
	// The image itself must stay untouched.
	if _, err := os.Stat(e.imagePath); err != nil {
		t.Fatalf("the image was removed: %v", err)
	}
}

func TestPrepareFailsOnAChecksumMismatchAndRetrySucceeds(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l1.erofs.zst"
	wrong := compressCached(randomBlob(t, 16384))
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(wrong) })

	err := e.preparer().Prepare(context.Background(), e.request(m, f))
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("Prepare = %v, want a sha256 mismatch", err)
	}
	e.requireNoLeftovers(t, false)
	if _, err := os.Stat(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(f.blobs[key]), "sha256:"))); !os.IsNotExist(err) {
		t.Fatal("a blob that failed verification must not enter blobs/")
	}

	m.setOverride(key, nil)
	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.requireComposite(t, f)
	e.requireNoLeftovers(t, true)
}

func TestPrepareFailsOnAnInterruptedDownloadAndRetrySucceeds(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	full := compressCached(f.blobs[key])
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(full)))
		_, _ = w.Write(full[:len(full)/2])
		// Returning with fewer bytes than announced makes the server
		// close the connection mid-body.
	})

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err == nil {
		t.Fatal("Prepare succeeded on a truncated object")
	}
	e.requireNoLeftovers(t, false)

	m.setOverride(key, nil)
	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.requireComposite(t, f)
}

// A body that stops arriving (no close, no more bytes) is aborted by the
// idle timeout and reported as a stalled, retryable transfer.
func TestPrepareRetriesAStalledDownload(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	full := compressCached(f.blobs[key])
	var calls int
	var mu sync.Mutex
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write(full[:len(full)/2])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(60 * time.Millisecond)
			return
		}
		_, _ = w.Write(full)
	})
	p := e.preparer()
	p.IdleTimeout = 20 * time.Millisecond
	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	mu.Lock()
	defer mu.Unlock()
	if calls < 2 {
		t.Fatalf("object requested %d times, want at least 2 (a stall then a retry)", calls)
	}
}

func TestPrepareCleansUpWhenCompositionFails(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	e.cloner.failAt = 3

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err == nil {
		t.Fatal("Prepare succeeded although a clone failed")
	}
	e.requireNoLeftovers(t, false)
}

func TestPrepareRejectsAManifestOtherThanTheExpectedOne(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	req := e.request(m, f)
	req.ExpectedDigest = digestOf([]byte("another manifest"))

	err := e.preparer().Prepare(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("Prepare = %v, want a manifest digest mismatch", err)
	}
	if len(m.servedCount()) != 0 {
		t.Fatal("no object may be downloaded for an unexpected manifest")
	}
	e.requireNoLeftovers(t, false)
}

// A manifest whose digest does not match the header CubeMaster announced is
// refused even without an ExpectedDigest, so a corrupted response is never
// silently trusted.
func TestPrepareRejectsAManifestDigestDisagreeingWithTheHeader(t *testing.T) {
	f := newFixture(t)
	e := newEnv(t)
	m := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Cube-Rootfs-Manifest-Digest", digestOf([]byte("not the manifest")))
		_, _ = w.Write(f.encoded)
	}))
	defer m.Close()
	req := Request{ManifestURL: m.URL + "/cube/template/artifact/manifest", Token: testToken, ImagePath: e.imagePath}

	err := e.preparer().Prepare(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("Prepare = %v, want a manifest digest mismatch against the response header", err)
	}
	e.requireNoLeftovers(t, false)
}

func TestPrepareRejectsAnInvalidManifest(t *testing.T) {
	m := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"format":"erofs"}`))
	}))
	defer m.Close()
	e := newEnv(t)
	err := e.preparer().Prepare(context.Background(), Request{ManifestURL: m.URL + "/cube/template/artifact/manifest", Token: testToken, ImagePath: e.imagePath})
	if err == nil {
		t.Fatal("Prepare accepted an invalid manifest")
	}
	e.requireNoLeftovers(t, false)
}

func TestPrepareLimitsConcurrentDownloads(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	m.delay = 100 * time.Millisecond
	e := newEnv(t)
	p := e.preparer()
	p.Concurrency = 2

	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := m.maxFlight.Load(); got != 2 {
		t.Fatalf("max concurrent object downloads = %d, want 2", got)
	}
	if DefaultConcurrency != 4 {
		t.Fatalf("DefaultConcurrency = %d, want 4 per artifact", DefaultConcurrency)
	}
}

func TestPrepareReservesDiskForMissingBlobsOnly(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	shared := f.blobs["erofs/layers/c/l0.erofs.zst"]
	if err := os.MkdirAll(e.blobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(shared), "sha256:")), shared, 0o444); err != nil {
		t.Fatal(err)
	}
	var reserved int64
	var releasedDir string
	released := false
	p := e.preparer()
	p.Reserve = func(dir string, bytes int64) (func(), error) {
		reserved = bytes
		releasedDir = dir
		return func() { released = true }, nil
	}
	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatal(err)
	}
	if want := int64(4096 + 16384 + 8192); reserved != want || !released {
		t.Fatalf("reserved %d (released=%v), want %d for the missing meta, layer and inject", reserved, released, want)
	}
	if releasedDir != e.blobDir {
		t.Fatalf("Reserve dir = %q, want %q", releasedDir, e.blobDir)
	}
}

// A Reserve failure (e.g. ENOSPC) stops Prepare before anything is
// downloaded, and the error reports the condition a scheduler recognizes.
func TestPrepareFailsWhenDiskReservationFails(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	p := e.preparer()
	p.Reserve = func(dir string, bytes int64) (func(), error) {
		return nil, fmt.Errorf("not enough space: %w", syscall.ENOSPC)
	}
	err := p.Prepare(context.Background(), e.request(m, f))
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("Prepare = %v, want an error mentioning \"no space left on device\"", err)
	}
	if len(m.servedCount()) != 0 {
		t.Fatal("no object may be downloaded when disk reservation fails")
	}
	e.requireNoLeftovers(t, false)
}

// fakeS3 serves compressed objects at presigned-looking URLs, like the
// object store CubeMaster redirects to, and records the headers it received.
type fakeS3 struct {
	*httptest.Server
	f      *fixture
	mu     sync.Mutex
	tokens []string // artifact token header of each request
	served map[string]int
}

func newFakeS3(t *testing.T, f *fixture) *fakeS3 {
	t.Helper()
	s := &fakeS3{f: f, served: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") != "sig" {
			http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/artifacts/prefix/")
		s.mu.Lock()
		s.tokens = append(s.tokens, r.Header.Get("X-Cube-Artifact-Token"))
		s.served[key]++
		s.mu.Unlock()
		data, ok := f.blobs[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(compressCached(data))
	}))
	t.Cleanup(s.Close)
	return s
}

func redirectAllTo(m *fakeMaster, f *fixture, target func(key string) string) {
	for key := range f.blobs {
		dest := target(key)
		m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("proxy") == "1" {
				// A proxied request is always streamed, never redirected
				// again: serve the real object.
				data, ok := f.blobs[key]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(compressCached(data))
				return
			}
			w.Header().Set("Location", dest)
			w.WriteHeader(http.StatusTemporaryRedirect)
		})
	}
}

func TestPrepareFollowsTheObjectRedirectToTheStoreWithoutTheToken(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	s3 := newFakeS3(t, f)
	redirectAllTo(m, f, func(key string) string {
		return s3.URL + "/artifacts/prefix/" + key + "?X-Amz-Signature=sig"
	})
	e := newEnv(t)

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	e.requireNoLeftovers(t, true)
	s3.mu.Lock()
	defer s3.mu.Unlock()
	for key := range f.blobs {
		if s3.served[key] != 1 {
			t.Errorf("object %s fetched %d times from the store, want 1", key, s3.served[key])
		}
	}
	for _, token := range s3.tokens {
		if token != "" {
			t.Fatalf("the artifact token was sent to the object store: %q", token)
		}
	}
}

// A store that fails (500, or a listener that is not accepting connections
// at all) falls back to CubeMaster with proxy=1 for that object, and the
// prepare still succeeds.
//
// "store answers 500" always costs exactly 2 CubeMaster hits per object
// (redirect + proxied): a 500 is not a transport failure, so proxyOnly never
// sets and every object retries its own redirect.
//
// "store is unreachable" is a transport failure: with 4 concurrent
// downloads, whichever object hits it first sets proxyOnly, and every other
// object already past its own redirect attempt by then goes straight to
// proxy for just 1 hit. Which object pays 2 (the first to fail) is not
// deterministic under concurrency, so only the aggregate is asserted: each
// object costs 1 or 2 hits, at least one costs 2, and the total is more than
// the object count.
func TestPrepareFallsBackToCubeMasterWhenTheStoreFails(t *testing.T) {
	t.Run("store answers 500", func(t *testing.T) {
		f := newFixture(t)
		m := newFakeMaster(t, f)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(s.Close)
		redirectAllTo(m, f, func(key string) string { return s.URL + "/boom" })
		e := newEnv(t)

		if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		e.requireComposite(t, f)
		for key, n := range m.servedCount() {
			if n != 2 {
				t.Errorf("object %s requested from CubeMaster %d times, want exactly 2 (redirect + proxied)", key, n)
			}
		}
	})

	t.Run("store is unreachable", func(t *testing.T) {
		f := newFixture(t)
		m := newFakeMaster(t, f)
		s := httptest.NewServer(nil)
		s.Close() // closed listener: connections are refused
		redirectAllTo(m, f, func(key string) string { return s.URL + "/unreachable" })
		e := newEnv(t)

		if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		e.requireComposite(t, f)
		served := m.servedCount()
		total, sawTwice := 0, false
		for key, n := range served {
			if n != 1 && n != 2 {
				t.Errorf("object %s requested from CubeMaster %d times, want 1 or 2", key, n)
			}
			if n == 2 {
				sawTwice = true
			}
			total += n
		}
		if !sawTwice {
			t.Errorf("served = %v, want at least one object requested twice (redirect + proxied)", served)
		}
		if total <= len(served) {
			t.Errorf("served = %v, total %d, want more than the %d objects (at least one paid for a redirect attempt)", served, total, len(served))
		}
	})
}

// Once a transport failure to the object store is seen, the remaining
// objects of the same prepare go straight through CubeMaster with proxy=1,
// without trying the store or asking for a fresh redirect first.
func TestPrepareGoesStraightToProxyAfterATransportFailure(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	unreachable := httptest.NewServer(nil)
	unreachable.Close()
	redirectAllTo(m, f, func(key string) string { return unreachable.URL + "/unreachable" })
	e := newEnv(t)
	p := e.preparer()
	// Serialize the downloads: with concurrent downloads every blob could
	// start before proxyOnly is observed, which would hide the "straight to
	// proxy" behavior this test checks for.
	p.Concurrency = 1

	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	served := m.servedCount()
	twice, once, total := 0, 0, 0
	for key, n := range served {
		switch n {
		case 2:
			twice++
		case 1:
			once++
		default:
			t.Errorf("object %s requested %d times, want 1 or 2", key, n)
		}
		total += n
	}
	// With downloads serialized (Concurrency 1), exactly one object pays for
	// the redirect attempt before the transport failure sets proxyOnly (2
	// CubeMaster hits: redirect + proxied fallback); the other three, once
	// proxyOnly is set, go straight to proxy for exactly 1 hit each.
	if twice != 1 || once != 3 || total != 5 {
		t.Fatalf("served = %v (twice=%d once=%d total=%d), want exactly one object served twice and three served once (total 5)",
			served, twice, once, total)
	}
}

func TestPrepareRetriesAThrottledObject(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			f := newFixture(t)
			m := newFakeMaster(t, f)
			e := newEnv(t)
			key := "erofs/layers/c/l1.erofs.zst"
			var mu sync.Mutex
			left := 2
			m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if left > 0 {
					left--
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(code)
					_, _ = w.Write([]byte("<Error><Code>MaxBandwidthExceeded</Code></Error>"))
					return
				}
				_, _ = w.Write(compressCached(f.blobs[key]))
			})
			if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
				t.Fatalf("Prepare = %v, want success after the store recovers", err)
			}
			e.requireComposite(t, f)
			if got := m.servedCount()[key]; got != 3 {
				t.Fatalf("object requested %d times, want 3", got)
			}
		})
	}
}

func TestPrepareGivesUpOnAnObjectThatStaysThrottled(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l1.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTooManyRequests) })
	p := e.preparer()
	p.RetryAttempts = 3
	err := p.Prepare(context.Background(), e.request(m, f))
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("Prepare = %v, want a 429 after the retries", err)
	}
	if got := m.servedCount()[key]; got != 3 {
		t.Fatalf("object requested %d times, want 3", got)
	}
	e.requireNoLeftovers(t, false)
}

// A missing object or a refused token will not change on retry.
func TestPrepareDoesNotRetryAPermanentError(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l1.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err == nil {
		t.Fatal("Prepare succeeded without the object")
	}
	if got := m.servedCount()[key]; got != 1 {
		t.Fatalf("object requested %d times, want 1", got)
	}
}

// A 404 (or 410) is Unobtainable: every node would hit it, so it must not be
// retried and must be recognizable as such by the caller.
func TestPrepareReports404AsUnobtainable(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			f := newFixture(t)
			m := newFakeMaster(t, f)
			e := newEnv(t)
			key := "erofs/layers/c/l1.erofs.zst"
			m.setOverride(key, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
			err := e.preparer().Prepare(context.Background(), e.request(m, f))
			if err == nil {
				t.Fatal("Prepare succeeded without the object")
			}
			if !Unobtainable(err) {
				t.Fatalf("Unobtainable(%v) = false, want true", err)
			}
			if got := m.servedCount()[key]; got != 1 {
				t.Fatalf("object requested %d times, want 1 (not retried)", got)
			}
		})
	}
}

// An image with no record is a half-built artifact left by an interrupted
// compose or destroy: it is removed and rebuilt only once it is known that
// no sandbox is using it; when that is unknown, or a sandbox is using it,
// the image is left untouched and the prepare is refused.
func TestPrepareRebuildsAHalfBuiltImageNoSandboxUses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inUse   func() (bool, error)
		rebuild bool
	}{
		{name: "unused", inUse: func() (bool, error) { return false, nil }, rebuild: true},
		{name: "in use", inUse: func() (bool, error) { return true, nil }},
		{name: "unknown", inUse: nil},
		{name: "check fails", inUse: func() (bool, error) { return false, errors.New("boom") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			m := newFakeMaster(t, f)
			e := newEnv(t)
			if err := os.WriteFile(e.imagePath, []byte("half-written"), 0o644); err != nil {
				t.Fatal(err)
			}
			req := e.request(m, f)
			req.InUse = tc.inUse
			err := e.preparer().Prepare(context.Background(), req)
			if !tc.rebuild {
				if err == nil {
					t.Fatal("Prepare replaced an image it could not prove unused")
				}
				if data, _ := os.ReadFile(e.imagePath); string(data) != "half-written" {
					t.Fatal("the image was touched")
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			e.requireComposite(t, f)
		})
	}
}

// A leftover compose temporary file from an interrupted attempt is removed
// before a new compose starts.
func TestPrepareRemovesLeftoverComposeTempFiles(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	stale := filepath.Join(filepath.Dir(e.imagePath), composeTempPrefix(e.imagePath)+"stale")
	if err := os.WriteFile(stale, []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("leftover compose temp file was not removed (err=%v)", err)
	}
}

// A blob already on disk with the right size but corrupted content makes
// compose fail (VerifyComposite); the bad blob is then removed so a retry
// downloads it again and succeeds.
func TestPrepareDropsACorruptStoredBlobAndRetrySucceeds(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	real := f.blobs[key]
	corrupt := make([]byte, len(real))
	copy(corrupt, real)
	corrupt[0] ^= 0xff
	if err := os.MkdirAll(e.blobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(real), "sha256:")), corrupt, 0o444); err != nil {
		t.Fatal(err)
	}

	err := e.preparer().Prepare(context.Background(), e.request(m, f))
	if err == nil {
		t.Fatal("Prepare succeeded with a corrupt stored blob")
	}
	if _, err := os.Stat(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(real), "sha256:"))); !os.IsNotExist(err) {
		t.Fatal("the corrupt blob was not removed after the failed compose")
	}
	e.requireNoLeftovers(t, false)

	if err := e.preparer().Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.requireComposite(t, f)
}
