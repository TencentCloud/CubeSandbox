// SPDX-License-Identifier: Apache-2.0

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestIsTransientDownloadError(t *testing.T) {
	timeoutNetErr := &fakeNetError{timeout: true}
	nonTimeoutNetErr := &fakeNetError{timeout: false}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"wrapped unexpected EOF", fmt.Errorf("failed to download layer: %w", io.ErrUnexpectedEOF), true},
		{"closed pipe", io.ErrClosedPipe, true},
		{"user cancellation", context.Canceled, false},
		{"wrapped user cancellation", fmt.Errorf("copy: %w", context.Canceled), false},
		{"inner deadline", context.DeadlineExceeded, true},
		{"timeout net error", timeoutNetErr, true},
		{"non-timeout net error without errno", nonTimeoutNetErr, true}, // default transient
		{"conn reset", fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{"broken pipe", fmt.Errorf("write: %w", syscall.EPIPE), true},
		{"conn refused", syscall.ECONNREFUSED, false},
		{"no space", fmt.Errorf("write: %w", syscall.ENOSPC), false},
		{"http 404", &transport.Error{StatusCode: http.StatusNotFound}, false},
		{"http 401", &transport.Error{StatusCode: http.StatusUnauthorized}, false},
		{"http 403", &transport.Error{StatusCode: http.StatusForbidden}, false},
		{"http 429", &transport.Error{StatusCode: http.StatusTooManyRequests}, true},
		{"http 500", &transport.Error{StatusCode: http.StatusInternalServerError}, true},
		{"http 503 wrapped", fmt.Errorf("get blob: %w", &transport.Error{StatusCode: http.StatusServiceUnavailable}), true},
		{"unauthorized diagnostic", &transport.Error{
			StatusCode: http.StatusUnauthorized,
			Errors:     []transport.Diagnostic{{Code: transport.UnauthorizedErrorCode}},
		}, false},
		{"message: denied", errors.New("GET https://reg/v2/foo/blobs/x: DENIED: requested access is denied"), false},
		{"message: blob unknown", errors.New("BLOB_UNKNOWN: blob unknown to registry"), false},
		{"message: digest mismatch", errors.New("digest verification failed: mismatch"), false},
		{"message: unexpected eof", errors.New("unexpected EOF"), true},
		{"message: connection reset", errors.New("read tcp: connection reset by peer"), true},
		{"message: timeout", errors.New("context deadline exceeded while reading body"), true},
		{"message: unknown falls back to transient", errors.New("something utterly novel"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransientDownloadError(tt.err); got != tt.want {
				t.Fatalf("isTransientDownloadError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

type fakeNetError struct{ timeout bool }

func (e *fakeNetError) Error() string   { return "fake net error" }
func (e *fakeNetError) Timeout() bool   { return e.timeout }
func (e *fakeNetError) Temporary() bool { return false } // Timeout() must drive classification

var _ net.Error = (*fakeNetError)(nil)

func TestLayerRetryBackoffSchedule(t *testing.T) {
	oldBase, oldMax := layerDownloadBaseBackoff, layerDownloadMaxBackoff
	t.Cleanup(func() {
		layerDownloadBaseBackoff, layerDownloadMaxBackoff = oldBase, oldMax
	})
	layerDownloadBaseBackoff = 100 * time.Millisecond
	layerDownloadMaxBackoff = 400 * time.Millisecond

	// Attempt 1 backs off base; later attempts double, capped at max; jitter
	// stays within the configured fraction and never below the bare backoff.
	bounds := []struct {
		attempt int
		max     time.Duration
	}{
		{1, 125 * time.Millisecond},
		{2, 250 * time.Millisecond},
		{3, 500 * time.Millisecond}, // 400ms cap + 25% jitter
		{4, 500 * time.Millisecond},
	}
	for _, b := range bounds {
		for range 20 {
			d := layerRetryBackoff(b.attempt)
			if d <= 0 || d > b.max {
				t.Fatalf("layerRetryBackoff(attempt=%d) = %v, want (0, %v]", b.attempt, d, b.max)
			}
		}
	}

	// Zero base disables backoff entirely (tests rely on this).
	layerDownloadBaseBackoff = 0
	if d := layerRetryBackoff(1); d != 0 {
		t.Fatalf("layerRetryBackoff with zero base = %v, want 0", d)
	}
}

func TestWaitLayerRetryBackoffCancellable(t *testing.T) {
	oldBase := layerDownloadBaseBackoff
	t.Cleanup(func() { layerDownloadBaseBackoff = oldBase })
	layerDownloadBaseBackoff = time.Hour // would block the test if not cancellable

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		done <- waitLayerRetryBackoff(ctx, 1)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("waitLayerRetryBackoff returned true after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waitLayerRetryBackoff did not return after cancellation")
	}
}

func TestBreakerThresholdForConcurrency(t *testing.T) {
	tests := []struct{ jobs, want int }{
		{1, 2}, {2, 2}, {3, 2}, {4, 2}, {6, 3}, {8, 4}, {32, 16},
	}
	for _, tt := range tests {
		if got := breakerThresholdForConcurrency(tt.jobs); got != tt.want {
			t.Fatalf("breakerThresholdForConcurrency(%d) = %d, want %d", tt.jobs, got, tt.want)
		}
	}
}

func TestLayerFailureBreakerTripsOnceWithRootCause(t *testing.T) {
	var trips atomic.Int32
	rootCause := errors.New("unexpected EOF from layer 5")
	b := newLayerFailureBreaker(2, func() { trips.Add(1) })

	// A single failing layer (below threshold) does not trip.
	b.recordFailure(errors.New("first failure"))
	if b.tripped() || b.failure() != nil {
		t.Fatal("breaker tripped below threshold")
	}
	// The layer resumes, then two layers are failing together: trips.
	b.recordResume()
	b.recordFailure(errors.New("second layer failing"))
	b.recordFailure(rootCause)
	if !b.tripped() {
		t.Fatal("breaker did not trip at threshold")
	}
	if !errors.Is(b.failure(), rootCause) {
		t.Fatalf("breaker cause = %v, want root cause %v", b.failure(), rootCause)
	}

	// One-shot: further failures neither overwrite the cause nor re-trigger.
	other := errors.New("another failure")
	b.recordFailure(other)
	b.recordFailure(other)
	if got := b.failure(); !errors.Is(got, rootCause) {
		t.Fatalf("breaker cause overwritten: %v", got)
	}
	if got := trips.Load(); got != 1 {
		t.Fatalf("onTrip called %d times, want 1", got)
	}
}

func TestLayerFailureBreakerResumeNeverNegative(t *testing.T) {
	b := newLayerFailureBreaker(2, nil)
	b.recordResume()
	b.recordResume()
	b.recordFailure(errors.New("x"))
	if b.tripped() {
		t.Fatal("breaker tripped after only one failure")
	}
}

// --- StreamRegistryToDir retry/breaker integration tests ---

// shrinkRetryPolicy bounds retries and disables backoff so tests run fast,
// restoring the package defaults afterwards.
func shrinkRetryPolicy(t *testing.T, attempts int) {
	t.Helper()
	oldAttempts, oldBase := layerDownloadMaxAttempts, layerDownloadBaseBackoff
	t.Cleanup(func() {
		layerDownloadMaxAttempts, layerDownloadBaseBackoff = oldAttempts, oldBase
	})
	layerDownloadMaxAttempts = attempts
	layerDownloadBaseBackoff = 0
}

func makeSingleFileTar(t *testing.T, filename string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(withCurrentOwnership(&tar.Header{Name: filename, Size: 4, Mode: 0644})); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	return buf.Bytes()
}

// flakyLayer fails its first attempts with a transient error, then serves
// good data. With openErr set the failure happens when opening the stream;
// otherwise the stream is truncated mid-transfer ("unexpected EOF" on a
// partially delivered body).
type flakyLayer struct {
	v1.Layer
	failures atomic.Int32 // remaining Compressed() failures
	opens    atomic.Int32 // total Compressed() calls
	good     []byte
	openErr  error
}

func (l *flakyLayer) Compressed() (io.ReadCloser, error) {
	l.opens.Add(1)
	if l.failures.Load() > 0 {
		l.failures.Add(-1)
		if l.openErr != nil {
			return nil, l.openErr
		}
		// Truncated stream: serves part of the payload then "unexpected EOF",
		// mirroring a connection dropped mid-transfer on a large layer.
		return io.NopCloser(&truncReader{data: l.good, limit: len(l.good) / 2}), nil
	}
	return io.NopCloser(bytes.NewReader(l.good)), nil
}

func (l *flakyLayer) Digest() (v1.Hash, error) {
	return v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("c", 64)}, nil
}

type truncReader struct {
	data  []byte
	limit int
	done  bool
}

func (r *truncReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, r.data[:r.limit])
	r.done = true
	return n, nil
}

// TestStreamRegistryRetriesTransientLayerFailure covers a layer that fails
// once then succeeds: the build completes and only the failed layer was
// re-downloaded.
func TestStreamRegistryRetriesTransientLayerFailure(t *testing.T) {
	shrinkRetryPolicy(t, 4)

	good := makeSingleFileTar(t, "retried.txt")
	flaky := &flakyLayer{good: good}
	flaky.failures.Store(1)
	stable := testCompressedLayer{rc: io.NopCloser(bytes.NewReader(makeSingleFileTar(t, "stable.txt")))}

	img := testImage{Image: empty.Image, layers: []v1.Layer{stable, flaky}}
	destDir := t.TempDir()
	err := StreamRegistryToDir(context.Background(), &PreparedSource{
		LocalRef:    "docker.io/library/test-retry:latest",
		nativeImage: img,
	}, destDir)
	if err != nil {
		t.Fatalf("StreamRegistryToDir: %v", err)
	}
	assertExists(t, filepath.Join(destDir, "retried.txt"))
	assertExists(t, filepath.Join(destDir, "stable.txt"))
	if got := flaky.failures.Load(); got != 0 {
		t.Fatalf("flaky layer still had %d failures budgeted; retry did not consume it", got)
	}
	if got := flaky.opens.Load(); got != 2 {
		t.Fatalf("flaky layer Compressed() called %d times, want 2 (one failure + one retry)", got)
	}
}

// TestStreamRegistryExhaustsRetries covers a layer that never succeeds: the
// build fails after the configured number of attempts and reports the
// underlying transient error.
func TestStreamRegistryExhaustsRetries(t *testing.T) {
	shrinkRetryPolicy(t, 3)

	rootCause := errors.New("unexpected EOF")
	layer := &flakyLayer{
		good:    makeSingleFileTar(t, "never.txt"),
		openErr: rootCause,
	}
	layer.failures.Store(1 << 30) // fail every open

	img := testImage{Image: empty.Image, layers: []v1.Layer{layer}}
	destDir := t.TempDir()
	err := StreamRegistryToDir(context.Background(), &PreparedSource{
		LocalRef:    "docker.io/library/test-exhaust:latest",
		nativeImage: img,
	}, destDir)
	if err == nil {
		t.Fatal("StreamRegistryToDir succeeded, want failure after exhausting retries")
	}
	if !errors.Is(err, rootCause) {
		t.Fatalf("error = %v, want it to wrap root cause %v", err, rootCause)
	}
	if !strings.Contains(err.Error(), "attempt 3/3") {
		t.Fatalf("error does not report exhausted attempts: %v", err)
	}
	if got := layer.opens.Load(); got != 3 {
		t.Fatalf("Compressed() called %d times, want 3", got)
	}
}

// TestStreamRegistryPermanentErrorBypassesRetry covers classification: an
// authorization failure must fail the build on the first attempt.
func TestStreamRegistryPermanentErrorBypassesRetry(t *testing.T) {
	shrinkRetryPolicy(t, 9)

	var opens atomic.Int32
	img := testImage{Image: empty.Image, layers: []v1.Layer{permLayer{opens: &opens}}}
	destDir := t.TempDir()
	err := StreamRegistryToDir(context.Background(), &PreparedSource{
		LocalRef:    "docker.io/library/test-perm:latest",
		nativeImage: img,
	}, destDir)
	if err == nil {
		t.Fatal("StreamRegistryToDir succeeded, want permanent failure")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("Compressed() called %d times, want 1 (no retries for permanent errors)", got)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("permanent failure misreported as cancellation: %v", err)
	}
}

type permLayer struct {
	v1.Layer
	opens *atomic.Int32
}

func (l permLayer) Compressed() (io.ReadCloser, error) {
	l.opens.Add(1)
	return nil, &transport.Error{
		StatusCode: http.StatusForbidden,
		Errors:     []transport.Diagnostic{{Code: transport.DeniedErrorCode, Message: "requested access to the resource is denied"}},
	}
}

func (l permLayer) Digest() (v1.Hash, error) {
	return v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("d", 64)}, nil
}

// TestStreamRegistryBreakerTripsWithRootCause covers the circuit breaker:
// with every layer failing together, the build stops promptly (far fewer
// total attempts than each layer would burn alone) and fails with the
// underlying network error rather than a cancellation error.
func TestStreamRegistryBreakerTripsWithRootCause(t *testing.T) {
	shrinkRetryPolicy(t, 99)           // only the breaker can stop this build
	t.Setenv(nativeExportJobsEnv, "4") // threshold = 2

	rootCause := errors.New("unexpected EOF")
	flakyLayers := make([]*flakyLayer, 4)
	layers := make([]v1.Layer, 4)
	for i := range flakyLayers {
		flakyLayers[i] = &flakyLayer{good: makeSingleFileTar(t, fmt.Sprintf("l%d.txt", i)), openErr: rootCause}
		flakyLayers[i].failures.Store(1 << 30)
		layers[i] = flakyLayers[i]
	}

	img := testImage{Image: empty.Image, layers: layers}
	destDir := t.TempDir()
	err := StreamRegistryToDir(context.Background(), &PreparedSource{
		LocalRef:    "docker.io/library/test-breaker:latest",
		nativeImage: img,
	}, destDir)
	if err == nil {
		t.Fatal("StreamRegistryToDir succeeded, want breaker trip")
	}

	// Root cause preserved, and distinguishable from a user cancellation.
	if !errors.Is(err, rootCause) {
		t.Fatalf("error = %v, want it to wrap root cause %v", err, rootCause)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("breaker trip misreported as cancellation: %v", err)
	}
	if !strings.Contains(err.Error(), "circuit breaker") {
		t.Fatalf("error does not mention the circuit breaker: %v", err)
	}

	// The breaker must stop the build long before 99 attempts per layer: a
	// working breaker lets at most one attempt per layer land before it
	// trips, so a few opens bound it. A broken breaker would run to 396.
	var totalOpens int32
	for _, l := range flakyLayers {
		totalOpens += l.opens.Load()
	}
	if totalOpens > 16 {
		t.Fatalf("layer opens = %d, want <= 16 (breaker must stop the build promptly)", totalOpens)
	}
}

// TestStreamRegistryBreakerDoesNotTripSingleFailingLayer covers the counting
// rules: one failing layer on a low-concurrency build must be left to its
// per-layer retries.
func TestStreamRegistryBreakerDoesNotTripSingleFailingLayer(t *testing.T) {
	shrinkRetryPolicy(t, 4)
	t.Setenv(nativeExportJobsEnv, "1") // threshold = 2, only one stream in flight

	flaky := &flakyLayer{good: makeSingleFileTar(t, "single-retry.txt"), openErr: errors.New("unexpected EOF")}
	flaky.failures.Store(1)
	img := testImage{Image: empty.Image, layers: []v1.Layer{flaky}}
	destDir := t.TempDir()
	if err := StreamRegistryToDir(context.Background(), &PreparedSource{
		LocalRef:    "docker.io/library/test-single:latest",
		nativeImage: img,
	}, destDir); err != nil {
		t.Fatalf("StreamRegistryToDir: %v", err)
	}
	assertExists(t, filepath.Join(destDir, "single-retry.txt"))
}

// proxyRegistryScenario pushes a multi-layer image to a test registry and
// serves it through a fault-injecting proxy. blobFault decides per request
// whether a layer-blob GET is corrupted (declared Content-Length larger than
// the delivered body, which the client observes as a mid-transfer "unexpected
// EOF"); manifest and config requests always pass through so the pull can be
// prepared outside the fault path.
func proxyRegistryScenario(t *testing.T, pushLayers []v1.Layer, repo string, blobFault func(path string, got int) bool) (source *PreparedSource, cleanup func()) {
	t.Helper()

	reg := httptest.NewServer(registry.New())
	regURL, err := url.Parse(reg.URL)
	if err != nil {
		t.Fatal(err)
	}

	pushImg, err := mutate.AppendLayers(empty.Image, pushLayers...)
	if err != nil {
		t.Fatal(err)
	}
	pushRef, err := name.ParseReference(strings.TrimPrefix(reg.URL, "http://")+"/"+repo+":latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(pushRef, pushImg); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	// Layer digests identify the blob requests that carry layer payload.
	layerDigests := map[string]bool{}
	for _, l := range pushLayers {
		h, err := l.Digest()
		if err != nil {
			t.Fatal(err)
		}
		layerDigests[h.Hex] = true
	}
	isLayerBlob := func(path string) bool {
		if !strings.Contains(path, "/blobs/") {
			return false
		}
		for hex := range layerDigests {
			if strings.Contains(path, hex) {
				return true
			}
		}
		return false
	}

	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && isLayerBlob(r.URL.Path) {
			upReq := r.Clone(r.Context())
			upReq.Host = regURL.Host
			upReq.URL.Scheme = regURL.Scheme
			upReq.URL.Host = regURL.Host
			upReq.RequestURI = ""
			upResp, err := http.DefaultClient.Do(upReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer upResp.Body.Close()
			body, err := io.ReadAll(upResp.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			if blobFault(r.URL.Path, len(body)) {
				// Declare the full length but deliver only half the bytes;
				// the client sees the connection close mid-transfer.
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				w.Header().Set("Content-Type", upResp.Header.Get("Content-Type"))
				w.WriteHeader(upResp.StatusCode)
				_, _ = w.Write(body[:len(body)/2])
				return
			}
		}
		httputil.NewSingleHostReverseProxy(regURL).ServeHTTP(w, r)
	}))
	proxy.Start()

	pullRef := "http://" + strings.TrimPrefix(proxy.URL, "http://") + "/" + repo + ":latest"
	source, err = prepareNativeSource(context.Background(), SourceSpec{ImageRef: pullRef})
	if err != nil {
		reg.Close()
		proxy.Close()
		t.Fatalf("prepareNativeSource: %v", err)
	}
	return source, func() {
		reg.Close()
		proxy.Close()
	}
}

// TestStreamRegistryFaultyProxyRecovers covers the end-to-end pull path
// through a fault-injecting proxy: one layer's first blob response is
// truncated mid-transfer, the retry re-downloads only that layer, and the
// build completes with correct content.
func TestStreamRegistryFaultyProxyRecovers(t *testing.T) {
	shrinkRetryPolicy(t, 4)

	l1 := makeSingleFileTar(t, "proxy-layer1.txt")
	l2 := makeSingleFileTar(t, "proxy-layer2.txt")
	mk := func(b []byte) v1.Layer {
		l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(b)), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	var corruptOnce sync.Once
	source, cleanup := proxyRegistryScenario(t, []v1.Layer{mk(l1), mk(l2)}, "test-proxy", func(string, int) bool {
		corrupt := false
		corruptOnce.Do(func() { corrupt = true })
		return corrupt
	})
	defer cleanup()

	destDir := t.TempDir()
	if err := StreamRegistryToDir(context.Background(), source, destDir); err != nil {
		t.Fatalf("StreamRegistryToDir: %v", err)
	}
	assertExists(t, filepath.Join(destDir, "proxy-layer1.txt"))
	assertExists(t, filepath.Join(destDir, "proxy-layer2.txt"))
}

// TestStreamRegistryFaultyProxyGlobalOutage covers the breaker against the
// real pull path: a proxy that truncates every layer blob response stops the
// build promptly with the underlying unexpected EOF, not a cancellation
// error.
func TestStreamRegistryFaultyProxyGlobalOutage(t *testing.T) {
	shrinkRetryPolicy(t, 99)
	t.Setenv(nativeExportJobsEnv, "4") // threshold = 2

	l1 := makeSingleFileTar(t, "outage1.txt")
	l2 := makeSingleFileTar(t, "outage2.txt")
	l3 := makeSingleFileTar(t, "outage3.txt")
	mk := func(b []byte) v1.Layer {
		l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(b)), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	source, cleanup := proxyRegistryScenario(t, []v1.Layer{mk(l1), mk(l2), mk(l3)}, "test-outage", func(string, int) bool {
		return true
	})
	defer cleanup()

	destDir := t.TempDir()
	err := StreamRegistryToDir(context.Background(), source, destDir)
	if err == nil {
		t.Fatal("StreamRegistryToDir succeeded, want global-outage failure")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("global outage misreported as cancellation: %v", err)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) && !strings.Contains(strings.ToLower(err.Error()), "unexpected eof") {
		t.Fatalf("error = %v, want root-cause unexpected EOF", err)
	}
}
