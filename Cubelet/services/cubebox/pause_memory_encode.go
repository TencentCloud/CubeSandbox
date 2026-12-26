// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
)

// pauseMemoryEncode compresses the memory image of a pause package while the
// rest of the pause proceeds, and swaps the compressed image in at the end.
//
// Only pause packages are encoded. A paused sandbox's image is read by
// nothing until it is resumed, whereas runtime snapshots and templates are
// the base images that later incremental snapshots overlay, and those
// overlays need guest RAM.
type pauseMemoryEncode struct {
	encoding string
	started  time.Time
	result   chan pauseMemoryEncodeResult

	mu       sync.Mutex
	consumed bool
}

type pauseMemoryEncodeResult struct {
	image    *storage.EncodedMemoryImage
	duration time.Duration
	err      error
}

// startPauseMemoryEncode begins encoding the memory image at path of a pause
// package on backend. It returns nil when this node does not encode pause
// packages, or not on that backend.
//
// The caller must call finish exactly once, or abort if it returns early:
// until then a temporary file and a worker goroutine are held.
func startPauseMemoryEncode(ctx context.Context, backend, path string) *pauseMemoryEncode {
	encoding := storage.PauseMemoryEncoding(backend)
	if encoding == storage.MemoryEncodingRaw || strings.TrimSpace(path) == "" {
		return nil
	}
	encode := &pauseMemoryEncode{
		encoding: encoding,
		started:  time.Now(),
		result:   make(chan pauseMemoryEncodeResult, 1),
	}
	go func() {
		image, err := storage.EncodeMemoryImage(ctx, encoding, path)
		encode.result <- pauseMemoryEncodeResult{image: image, err: err, duration: time.Since(encode.started)}
	}()
	return encode
}

// finish waits for the encoded image and, when there is one, replaces the raw
// image at path with it. It returns the encoding to record in the snapshot
// catalog.
//
// The raw image is kept, and MemoryEncodingRaw reported, when encoding is
// not possible or does not help: the node has no usable codec, the accelerator
// fails, or the image does not become smaller. An error means the image was
// being replaced and may be damaged, so the pause that owns it must fail.
func (e *pauseMemoryEncode) finish(
	stepLog *log.CubeWrapperLogEntry,
	path string,
) (string, error) {
	if e == nil {
		return storage.MemoryEncodingRaw, nil
	}
	result, _ := e.take()
	if result.image == nil {
		if errors.Is(result.err, storage.ErrMemoryEncodingNoGain) {
			stepLog.Infof("pause memory image kept raw: %v", result.err)
		} else {
			stepLog.Warnf("pause memory image kept raw, encoding it failed: %v", result.err)
		}
		return storage.MemoryEncodingRaw, nil
	}
	defer result.image.Close()
	if err := result.image.Replace(path); err != nil {
		return storage.MemoryEncodingRaw, fmt.Errorf("replace memory image with its encoded form: %w", err)
	}
	stepLog.Infof("pause memory image encoded with %s: %d of %d bytes in %s",
		e.encoding, result.image.Stored, result.image.Raw, result.duration)
	return e.encoding, nil
}

// abort releases an encode whose result nobody will take. It is a no-op
// after finish.
func (e *pauseMemoryEncode) abort() {
	if e == nil {
		return
	}
	go func() {
		result, ok := e.take()
		if ok && result.image != nil {
			_ = result.image.Close()
		}
	}()
}

// take hands out the result exactly once, to the first caller.
func (e *pauseMemoryEncode) take() (pauseMemoryEncodeResult, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.consumed {
		return pauseMemoryEncodeResult{}, false
	}
	e.consumed = true
	return <-e.result, true
}
