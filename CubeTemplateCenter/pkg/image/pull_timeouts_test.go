// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
)

func TestPullStallTimeoutParsesEnv(t *testing.T) {
	cases := []struct {
		value string
		want  time.Duration
	}{
		{"", defaultPullStallTimeout},
		{"30s", 30 * time.Second},
		{"0", 0},
		{"-1s", defaultPullStallTimeout},
		{"bogus", defaultPullStallTimeout},
	}
	for _, tc := range cases {
		t.Setenv(pullStallTimeoutEnv, tc.value)
		if got := pullStallTimeout(); got != tc.want {
			t.Errorf("pullStallTimeout() with %q = %s, want %s", tc.value, got, tc.want)
		}
	}
}

func TestRegistryTransportSetsResponseHeaderTimeout(t *testing.T) {
	tr, ok := registryTransport().(*http.Transport)
	if !ok {
		t.Fatalf("registryTransport() is %T, want *http.Transport", registryTransport())
	}
	if tr.ResponseHeaderTimeout != registryResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout = %s, want %s", tr.ResponseHeaderTimeout, registryResponseHeaderTimeout)
	}
	if tr.DialContext == nil || tr.TLSHandshakeTimeout == 0 {
		t.Fatal("registryTransport() lost the default dial and TLS settings")
	}
}

func TestStreamRegistryAbortsStalledLayer(t *testing.T) {
	t.Setenv(pullStallTimeoutEnv, "2m")

	synctest.Test(t, func(t *testing.T) {
		stalled := newSilentReadCloser()
		done := make(chan error, 1)
		go func() {
			done <- StreamRegistryToDir(context.Background(), &PreparedSource{
				LocalRef: "docker.io/library/test-native:latest",
				nativeImage: testImage{
					Image:  empty.Image,
					layers: []v1.Layer{testCompressedLayer{rc: stalled}},
				},
			}, t.TempDir())
		}()

		start := time.Now()
		err := <-done
		if err == nil || !strings.Contains(err.Error(), "stalled") {
			t.Fatalf("StreamRegistryToDir error=%v, want a stall error", err)
		}
		if !strings.Contains(err.Error(), pullStallTimeoutEnv) {
			t.Fatalf("stall error %q does not name %s", err, pullStallTimeoutEnv)
		}
		if elapsed := time.Since(start); elapsed != 2*time.Minute {
			t.Fatalf("stall detected after %s, want 2m", elapsed)
		}
	})
}

func TestStreamRegistryKeepsSlowButSteadyLayer(t *testing.T) {
	t.Setenv(pullStallTimeoutEnv, "2m")

	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		body := []byte("hello")
		if err := tw.WriteHeader(&tar.Header{Name: "hello.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		// One chunk per minute: much slower than the data, but never silent
		// for the full 2m window.
		slow := &trickleReadCloser{data: buf.Bytes(), chunk: 512, every: time.Minute}

		err := StreamRegistryToDir(context.Background(), &PreparedSource{
			LocalRef: "docker.io/library/test-native:latest",
			nativeImage: testImage{
				Image:  empty.Image,
				layers: []v1.Layer{testCompressedLayer{rc: slow}},
			},
		}, t.TempDir())
		if err != nil {
			t.Fatalf("StreamRegistryToDir on a slow but steady layer: %v", err)
		}
	})
}

func TestStreamRegistryStallCheckCanBeDisabled(t *testing.T) {
	t.Setenv(pullStallTimeoutEnv, "0")

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		stalled := newSilentReadCloser()
		done := make(chan error, 1)
		go func() {
			done <- StreamRegistryToDir(ctx, &PreparedSource{
				LocalRef: "docker.io/library/test-native:latest",
				nativeImage: testImage{
					Image:  empty.Image,
					layers: []v1.Layer{testCompressedLayer{rc: stalled}},
				},
			}, t.TempDir())
		}()

		time.Sleep(time.Hour)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("download ended with the stall check disabled: %v", err)
		default:
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamRegistryToDir error=%v, want context.Canceled", err)
		}
	})
}

// silentReadCloser models a half-open connection: Read blocks until Close.
type silentReadCloser struct {
	closed chan struct{}
	once   sync.Once
}

func newSilentReadCloser() *silentReadCloser {
	return &silentReadCloser{closed: make(chan struct{})}
}

func (r *silentReadCloser) Read([]byte) (int, error) {
	<-r.closed
	return 0, errors.New("read on closed body")
}

func (r *silentReadCloser) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

type trickleReadCloser struct {
	data  []byte
	chunk int
	every time.Duration
}

func (r *trickleReadCloser) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.every)
	n := r.chunk
	if n > len(p) {
		n = len(p)
	}
	if n > len(r.data) {
		n = len(r.data)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func (r *trickleReadCloser) Close() error { return nil }
