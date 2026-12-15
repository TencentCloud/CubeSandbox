// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// A highly compressible blob (a large run of zeros) arrives from the network
// almost instantly, so its progress is almost entirely the local work of
// decompressing and writing it to disk. That local writing must count as
// progress on its own: the watch must not fire although the write outlasts
// the stall window several times over, and the object is requested exactly
// once (no retry was needed).
func TestDownloadAllSucceedsWhenWritingAHighlyCompressibleBlobOutlastsTheWindow(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/synthetic/big-zero.zst"
	data := make([]byte, 64<<20) // all zero: compresses to a few KB.
	compressed := compress(t, data)
	blob := rootfsmanifest.Blob{
		SHA256: digestOf(data), Size: int64(len(data)),
		CompressedSize: int64(len(compressed)), ObjectKey: key,
	}
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(compressed)
	})

	p := e.preparer()
	p.StallTimeout = 200 * time.Millisecond
	if err := os.MkdirAll(p.BlobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	netCtx, watch := p.watchProgress(context.Background())
	defer watch.stop()

	start := time.Now()
	if err := p.downloadAll(netCtx, e.request(m, f), []rootfsmanifest.Blob{blob}, watch); err != nil {
		t.Fatalf("downloadAll: %v", err)
	}
	t.Logf("downloadAll took %s for a %d byte blob", time.Since(start), len(data))
	if cause := context.Cause(netCtx); cause != nil {
		t.Fatalf("the watch fired while the blob was being written: %v", cause)
	}

	stored, err := os.ReadFile(filepath.Join(e.blobDir, strings.TrimPrefix(blob.SHA256, "sha256:")))
	if err != nil {
		t.Fatalf("read stored blob: %v", err)
	}
	if !bytes.Equal(stored, data) {
		t.Fatal("stored blob content does not match")
	}
	if got := m.servedCount()[key]; got != 1 {
		t.Fatalf("object requested %d times, want exactly 1 (no retry was needed)", got)
	}
}

// A blob whose sync to disk takes much longer than the stall window must
// still succeed: syncing holds the window open (progressWatch.whileBusy),
// and every object is requested exactly once.
func TestPrepareSucceedsWhenSyncingABlobOutlastsTheWindow(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)

	orig := syncFile
	t.Cleanup(func() { syncFile = orig })
	// A generous window: this test cares that syncing holds it open, not
	// about how tight it can be cut, and a loaded CI machine can take a
	// while just to get the first object request moving.
	window := time.Second
	syncFile = func(file *os.File) error {
		time.Sleep(3 * window)
		return orig(file)
	}

	p := e.preparer()
	p.StallTimeout = window

	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e.requireComposite(t, f)
	for key, n := range m.servedCount() {
		if n != 1 {
			t.Errorf("object %s requested %d times, want exactly 1", key, n)
		}
	}
}

// The same at the download level, where the watch can be observed: syncing
// blobs for several windows must not make it fire.
func TestDownloadAllDoesNotStallWhileBlobsSync(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)

	orig := syncFile
	t.Cleanup(func() { syncFile = orig })
	window := 300 * time.Millisecond
	syncFile = func(file *os.File) error {
		time.Sleep(3 * window)
		return orig(file)
	}

	p := e.preparer()
	p.StallTimeout = window
	if err := os.MkdirAll(p.BlobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	missing, _ := p.missingBlobs(f.manifest)
	netCtx, watch := p.watchProgress(context.Background())
	defer watch.stop()
	if err := p.downloadAll(netCtx, e.request(m, f), missing, watch); err != nil {
		t.Fatalf("downloadAll: %v", err)
	}
	if cause := context.Cause(netCtx); cause != nil {
		t.Fatalf("the watch fired while blobs were syncing: %v", cause)
	}
	for key, n := range m.servedCount() {
		if n != 1 {
			t.Errorf("object %s requested %d times, want exactly 1", key, n)
		}
	}
}

// Every blob stored is success, even if the watch gave up meanwhile: the
// last one may have been syncing to disk when the window closed.
func TestDownloadAllSucceedsWhenTheWatchFiresWhileTheOnlyBlobSyncs(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/synthetic/fires-during-sync.zst"
	data := randomBlob(t, 4096)
	compressed := compress(t, data)
	blob := rootfsmanifest.Blob{
		SHA256: digestOf(data), Size: int64(len(data)),
		CompressedSize: int64(len(compressed)), ObjectKey: key,
	}
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(compressed)
	})

	orig := syncFile
	t.Cleanup(func() { syncFile = orig })

	p := e.preparer()
	p.StallTimeout = 50 * time.Millisecond
	if err := os.MkdirAll(p.BlobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	netCtx, watch := p.watchProgress(context.Background())
	defer watch.stop()

	// Simulate the watchdog firing exactly while this, the only blob, is
	// syncing: downloadAll must still report success because the blob did
	// get stored.
	syncFile = func(file *os.File) error {
		watch.cancel(fmt.Errorf("%w for test", ErrNoProgress))
		return orig(file)
	}

	if err := p.downloadAll(netCtx, e.request(m, f), []rootfsmanifest.Blob{blob}, watch); err != nil {
		t.Fatalf("downloadAll: %v, want success although the watch fired once the blob was already stored", err)
	}
}

// The converse of the above: when an object genuinely never gets stored, a
// watch that fired meanwhile is what the error reports, via explain -- the
// same wrapping Prepare applies to downloadAll's result.
func TestDownloadAllExplainedErrorWrapsErrNoProgressWhenAnObjectNeverProgresses(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	p := e.preparer()
	p.StallTimeout = 50 * time.Millisecond
	p.RetryBackoff = 10 * time.Second
	p.MaxRetryBackoff = 30 * time.Second
	missing, _ := p.missingBlobs(f.manifest)
	if err := os.MkdirAll(p.BlobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	netCtx, watch := p.watchProgress(context.Background())
	defer watch.stop()

	err := watch.explain(p.downloadAll(netCtx, e.request(m, f), missing, watch))
	if err == nil {
		t.Fatal("downloadAll succeeded although one object always fails")
	}
	if !errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want it to wrap ErrNoProgress", err)
	}
}

// A tiny explicit StallTimeout must not panic the watch's ticker (its tick
// has a 1ms floor) and still gives up promptly, wrapping ErrNoProgress.
func TestPrepareWithATinyStallTimeoutDoesNotPanic(t *testing.T) {
	f := newFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	p := e.preparer()
	p.StallTimeout = 5 * time.Nanosecond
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
		t.Fatalf("Prepare took %s, want a near-instant stall with a 5ns window", elapsed)
	}
	e.requireNoLeftovers(t, false)
}

// explain keeps both the ErrNoProgress cause and the last failure in the
// error chain: a 404 that arrived as the window closed must still be
// recognized by Unobtainable, and its text must still be in the message.
func TestProgressWatchExplainKeepsBothCauseAndTheLastFailureInTheChain(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	w := &progressWatch{ctx: ctx, cancel: cancel}
	cancel(fmt.Errorf("%w for %s", ErrNoProgress, 50*time.Millisecond))

	err := w.explain(fmt.Errorf("download rootfs object x: %w", &StatusError{Code: http.StatusNotFound}))

	if !errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want it to wrap ErrNoProgress", err)
	}
	if !Unobtainable(err) {
		t.Fatalf("err = %v, want Unobtainable to still see the 404", err)
	}
	if !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want the message to still mention the 404", err)
	}
}

// Writing a decompressed blob counts as progress: progressWriter marks the
// watch on every write that stores bytes, and not on an empty one.
func TestProgressWriterMarksOnEveryWrite(t *testing.T) {
	w := &progressWatch{window: time.Second}
	var buf bytes.Buffer
	pw := progressWriter{w: &buf, watch: w}

	if _, err := pw.Write(nil); err != nil {
		t.Fatal(err)
	}
	if w.last.Load() != 0 {
		t.Fatal("an empty write marked progress")
	}
	before := time.Now().UnixNano()
	if n, err := pw.Write([]byte("blob bytes")); err != nil || n != len("blob bytes") {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if got := w.last.Load(); got < before {
		t.Fatalf("a write did not mark progress (last %d, before %d)", got, before)
	}
	if buf.String() != "blob bytes" {
		t.Fatalf("the bytes did not reach the file: %q", buf.String())
	}
	// A nil watch, as in callers without a prepare, is fine.
	if _, err := (progressWriter{w: &buf}).Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
}
