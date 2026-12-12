// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
)

// FrameSize is the amount of uncompressed data in each independent zstd
// frame of a stored object. Independent frames let one object be compressed
// on many cores and leave room for ranged, resumable downloads.
const FrameSize = 8 << 20

// Compress writes src to dst as a sequence of independent zstd frames, each
// holding FrameSize uncompressed bytes (the last one may be shorter). Frames
// are compressed by up to workers goroutines and written in order, so the
// output does not depend on workers. Empty input still yields one (empty)
// frame. It returns the number of bytes written.
func Compress(ctx context.Context, dst io.Writer, src io.Reader, workers int) (int64, error) {
	workers = max(workers, 1)
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
		zstd.WithEncoderConcurrency(workers),
		zstd.WithZeroFrames(true))
	if err != nil {
		return 0, fmt.Errorf("create zstd encoder: %w", err)
	}
	defer enc.Close()

	type frame struct {
		out  []byte
		done chan struct{}
	}
	// frames carries every frame in source order; its capacity bounds how
	// many frames are buffered ahead of the writer.
	frames := make(chan *frame, workers)
	g, gctx := errgroup.WithContext(ctx)
	sem := make(chan struct{}, workers)

	g.Go(func() error {
		defer close(frames)
		for first := true; ; first = false {
			buf := make([]byte, FrameSize)
			n, err := io.ReadFull(src, buf)
			if errors.Is(err, io.EOF) && !first {
				return nil
			}
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("read source: %w", err)
			}
			last := err != nil
			f := &frame{done: make(chan struct{})}
			select {
			case frames <- f:
			case <-gctx.Done():
				return gctx.Err()
			}
			select {
			case sem <- struct{}{}:
			case <-gctx.Done():
				return gctx.Err()
			}
			in := buf[:n]
			g.Go(func() error {
				defer func() { <-sem }()
				defer close(f.done)
				f.out = enc.EncodeAll(in, make([]byte, 0, len(in)/2))
				return nil
			})
			if last {
				return nil
			}
		}
	})

	var written int64
	g.Go(func() error {
		for f := range frames {
			select {
			case <-f.done:
			case <-gctx.Done():
				return gctx.Err()
			}
			n, err := dst.Write(f.out)
			written += int64(n)
			if err != nil {
				return fmt.Errorf("write compressed frame: %w", err)
			}
			f.out = nil
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		return written, err
	}
	return written, ctx.Err()
}

// Decompress writes the decompressed form of a framed zstd stream to dst
// and returns the number of bytes written.
func Decompress(dst io.Writer, src io.Reader) (int64, error) {
	dec, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return 0, fmt.Errorf("create zstd decoder: %w", err)
	}
	defer dec.Close()
	n, err := io.Copy(dst, dec)
	if err != nil {
		return n, fmt.Errorf("decompress: %w", err)
	}
	return n, nil
}
