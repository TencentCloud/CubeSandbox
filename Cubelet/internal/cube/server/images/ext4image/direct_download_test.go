// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ext4image

// Tests for the optional object-store fast path: tryDownloadPmemFile tries
// the presigned direct URL first and falls back to the CubeMaster URL once.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

type recordedRequest struct {
	rangeHeader string
	token       string
}

// recordingServer serves full via handler and records each request.
type recordingServer struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []recordedRequest
}

func newRecordingServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, n int)) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.reqs = append(rs.reqs, recordedRequest{rangeHeader: r.Header.Get("Range"), token: r.Header.Get("X-Cube-Artifact-Token")})
		n := len(rs.reqs)
		rs.mu.Unlock()
		handler(w, r, n)
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *recordingServer) requests() []recordedRequest {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]recordedRequest(nil), rs.reqs...)
}

func serveFull(full []byte) func(http.ResponseWriter, *http.Request, int) {
	return func(w http.ResponseWriter, r *http.Request, _ int) {
		http.ServeContent(w, r, "artifact.ext4", time.Now(), bytes.NewReader(full))
	}
}

func directSpec(legacyURL, directURL, sha string) *cubeimages.ImageSpec {
	return &cubeimages.ImageSpec{Annotations: map[string]string{
		constants.MasterAnnotationRootfsArtifactURL:       legacyURL,
		constants.MasterAnnotationRootfsArtifactToken:     "cube-token",
		constants.MasterAnnotationRootfsArtifactDirectURL: directURL,
		constants.MasterAnnotationRootfsArtifactSHA256:    sha,
	}}
}

func artifactBytes(b byte) ([]byte, string) {
	full := bytes.Repeat([]byte{b}, 4096)
	sum := sha256.Sum256(full)
	return full, hex.EncodeToString(sum[:])
}

func requireArtifact(t *testing.T, imagePath string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(imagePath)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("final file mismatch: err=%v len=%d", err, len(got))
	}
}

// countDirectAttempts counts requests sent through directDownloadClient, for
// cases where the object store never sees them (connection refused).
func countDirectAttempts(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := directDownloadClient
	directDownloadClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n.Add(1)
		return old.Transport.RoundTrip(r)
	})}
	t.Cleanup(func() { directDownloadClient = old })
	return &n
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDirectDownloadUsesObjectStoreWithoutCubeToken(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('S')
	direct := newRecordingServer(t, serveFull(full))
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	requireArtifact(t, imagePath, full)
	if reqs := direct.requests(); len(reqs) != 1 || reqs[0].token != "" {
		t.Fatalf("object store requests = %+v, want one request without the Cube token", reqs)
	}
	if reqs := master.requests(); len(reqs) != 0 {
		t.Fatalf("CubeMaster must not be contacted when the direct download succeeds, got %d requests", len(reqs))
	}
}

func TestDirectDownloadFallsBackToCubeMasterOnHTTPError(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('E')
	direct := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		http.Error(w, "expired", http.StatusForbidden)
	})
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	requireArtifact(t, imagePath, full)
	if reqs := direct.requests(); len(reqs) != 1 {
		t.Fatalf("object store requests = %d, want 1", len(reqs))
	}
	if reqs := master.requests(); len(reqs) != 1 || reqs[0].token != "cube-token" {
		t.Fatalf("CubeMaster requests = %+v, want one request carrying the Cube token", reqs)
	}
}

func TestDirectDownloadFallsBackWhenObjectStoreIsUnreachable(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('U')
	direct := newRecordingServer(t, serveFull(full))
	unreachable := direct.URL
	direct.Close()
	master := newRecordingServer(t, serveFull(full))
	attempts := countDirectAttempts(t)

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, unreachable, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	requireArtifact(t, imagePath, full)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("direct attempts = %d, want 1", got)
	}
	if reqs := master.requests(); len(reqs) != 1 {
		t.Fatalf("CubeMaster requests = %d, want 1", len(reqs))
	}
}

// An object store that sends headers and part of the body, then stops, is
// abandoned after the idle timeout; CubeMaster resumes the partial file.
func TestDirectDownloadFallsBackWhenBodyStalls(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	// Stands in for the CreateImage deadline the fallback has to fit into.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	full, sha := artifactBytes('B')
	direct := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write(full[:2048])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	master := newRecordingServer(t, serveFull(full))
	old := directDownloadIdleTimeout
	directDownloadIdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { directDownloadIdleTimeout = old })

	start := time.Now()
	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("fallback took %s, want it bounded by the idle timeout", elapsed)
	}
	requireArtifact(t, imagePath, full)
	if reqs := direct.requests(); len(reqs) != 1 {
		t.Fatalf("object store requests = %d, want 1", len(reqs))
	}
	if reqs := master.requests(); len(reqs) != 1 || reqs[0].rangeHeader != "bytes=2048-" {
		t.Fatalf("CubeMaster requests = %+v, want one resume from byte 2048", reqs)
	}
}

// Only time blocked inside a body read counts as idle: a slow consumer
// (disk writes, hashing a resumed prefix) must not abort the download.
func TestIdleTimeoutIgnoresTimeBetweenReads(t *testing.T) {
	old := directDownloadIdleTimeout
	directDownloadIdleTimeout = 50 * time.Millisecond
	t.Cleanup(func() { directDownloadIdleTimeout = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte{'x'}, 64))
	}))
	t.Cleanup(srv.Close)

	resp, err := directDownloadClient.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(200 * time.Millisecond)
	if b, err := io.ReadAll(resp.Body); err != nil || len(b) != 64 {
		t.Fatalf("read after a pause: len=%d err=%v", len(b), err)
	}
}

// A transfer cut mid-stream leaves a verified-later partial that CubeMaster
// resumes with a Range request instead of starting over.
func TestDirectDownloadResumesPartialFromCubeMaster(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('P')
	direct := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write(full[:2048])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	})
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	requireArtifact(t, imagePath, full)
	if reqs := master.requests(); len(reqs) != 1 || reqs[0].rangeHeader != "bytes=2048-" {
		t.Fatalf("CubeMaster requests = %+v, want one resume from byte 2048", reqs)
	}
}

// Wrong bytes from the object store fail the sha256 gate; the partial is
// discarded and CubeMaster serves the artifact from scratch.
func TestDirectDownloadShaMismatchRestartsFromCubeMaster(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('G')
	wrong, _ := artifactBytes('B')
	direct := newRecordingServer(t, serveFull(wrong))
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	requireArtifact(t, imagePath, full)
	if reqs := master.requests(); len(reqs) != 1 || reqs[0].rangeHeader != "" {
		t.Fatalf("CubeMaster requests = %+v, want one full download", reqs)
	}
}

// An object store that accepts the connection but never answers must not
// hang CreateImage: the response-header timeout hands over to CubeMaster.
func TestDirectDownloadFallsBackWhenObjectStoreStalls(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('T')
	release := make(chan struct{})
	direct := newRecordingServer(t, func(http.ResponseWriter, *http.Request, int) { <-release })
	t.Cleanup(func() { close(release) })
	master := newRecordingServer(t, serveFull(full))

	old := directDownloadClient
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 200 * time.Millisecond
	directDownloadClient = &http.Client{Transport: transport}
	t.Cleanup(func() { directDownloadClient = old })

	start := time.Now()
	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("fallback took %s, want it bounded by the response-header timeout", elapsed)
	}
	requireArtifact(t, imagePath, full)
	if reqs := master.requests(); len(reqs) != 1 {
		t.Fatalf("CubeMaster requests = %d, want 1", len(reqs))
	}
}

// A canceled CreateImage fails without reaching CubeMaster: the fallback
// request is bound to the same context.
func TestDirectDownloadDoesNotFallBackAfterCancel(t *testing.T) {
	_, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('C')
	ctx, cancel := context.WithCancel(context.Background())
	direct := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		cancel()
		<-r.Context().Done()
	})
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, sha)); err == nil {
		t.Fatal("download must fail once its context is canceled")
	}
	if reqs := master.requests(); len(reqs) != 0 {
		t.Fatalf("CubeMaster must not be contacted after cancellation, got %d requests", len(reqs))
	}
}

// An older CubeMaster sends no direct_url: Cubelet behaves exactly as before.
func TestDownloadWithoutDirectURLUsesCubeMasterOnly(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, sha := artifactBytes('L')
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, "", sha)); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	requireArtifact(t, imagePath, full)
	if reqs := master.requests(); len(reqs) != 1 || reqs[0].token != "cube-token" {
		t.Fatalf("CubeMaster requests = %+v, want one request carrying the Cube token", reqs)
	}
}

// When CubeMaster is unreachable too, the returned error (persisted in the
// replica status) must not carry the artifact token from the URL query.
func TestFallbackErrorHidesArtifactToken(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	_, sha := artifactBytes('K')
	err := tryDownloadPmemFile(ctx, imagePath, directSpec(
		"http://127.0.0.1:1/cube/template/artifact/download?artifact_id=rfs-k&token=secret-token",
		"http://127.0.0.1:1/cube-volumes/rfs-k.ext4?X-Amz-Signature=secret-sig", sha))
	if err == nil {
		t.Fatal("expected both sources to fail")
	}
	if msg := err.Error(); strings.Contains(msg, "secret") {
		t.Fatalf("error leaks a credential: %q", msg)
	}
}

func TestWithoutURLQueryHidesPresignedSignature(t *testing.T) {
	_, err := http.Get("http://127.0.0.1:1/cube-volumes/rfs.ext4?X-Amz-Signature=secret")
	if err == nil {
		t.Fatal("expected a connection error")
	}
	msg := withoutURLQuery(err).Error()
	if strings.Contains(msg, "secret") || !strings.Contains(msg, "/cube-volumes/rfs.ext4") {
		t.Fatalf("redacted error = %q, want the path without the query", msg)
	}
}

// Without a digest there is nothing to verify object-store bytes against, so
// the direct URL is not used.
func TestDirectDownloadSkippedWithoutSHA(t *testing.T) {
	ctx, imagePath := setupResumeProbe(t)
	full, _ := artifactBytes('N')
	direct := newRecordingServer(t, serveFull(full))
	master := newRecordingServer(t, serveFull(full))

	if err := tryDownloadPmemFile(ctx, imagePath, directSpec(master.URL, direct.URL, "")); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if reqs := direct.requests(); len(reqs) != 0 {
		t.Fatalf("direct URL must not be used without a sha256, got %d requests", len(reqs))
	}
	if reqs := master.requests(); len(reqs) != 1 {
		t.Fatalf("CubeMaster requests = %d, want 1", len(reqs))
	}
}
