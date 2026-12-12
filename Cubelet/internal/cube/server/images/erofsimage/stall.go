// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
)

// DefaultStallTimeout is how long a prepare keeps retrying without any
// progress before it gives up, so a create that cannot fetch its rootfs on
// this node fails with RootfsUnavailable early enough for the scheduler to
// try another node within the create budget.
//
// The value is chosen for that budget, 30s at CubeAPI. Callers with more
// time, such as distribution, template replica builds and resumes that
// continue in the background, give up as early, and a templatecenter that
// is merely slow to answer can make them fail where waiting would have
// worked; such a deployment can raise EnvStallTimeout. A window per caller
// is left for later.
const DefaultStallTimeout = 15 * time.Second

// MinStallTimeout is the smallest window EnvStallTimeout accepts; shorter
// values are refused as configuration mistakes.
const MinStallTimeout = time.Second

// EnvStallTimeout overrides DefaultStallTimeout with a Go duration ("20s")
// of at least MinStallTimeout. "0" turns the window off, leaving only the
// per-object attempt limit.
const EnvStallTimeout = "CUBELET_EROFS_PREPARE_STALL_TIMEOUT"

// ErrNoProgress reports a prepare that made no progress for its stall
// window: no manifest, no object byte and no finished object.
var ErrNoProgress = errors.New("EROFS rootfs download made no progress")

var envStallTimeout = sync.OnceValue(func() time.Duration {
	d, err := parseStallTimeout(os.Getenv(EnvStallTimeout))
	if err != nil {
		log.L.Warnf("%s: %v; using %s", EnvStallTimeout, err, DefaultStallTimeout)
	}
	return d
})

// parseStallTimeout reads an EnvStallTimeout value: empty means
// DefaultStallTimeout, "0" turns the window off. A malformed or negative
// value, or one below MinStallTimeout, is an error and yields
// DefaultStallTimeout.
func parseStallTimeout(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultStallTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return DefaultStallTimeout, fmt.Errorf("%q is not a non-negative duration", raw)
	}
	if d > 0 && d < MinStallTimeout {
		return DefaultStallTimeout, fmt.Errorf("%q is below the minimum of %s", raw, MinStallTimeout)
	}
	return d, nil
}

// minStallTick bounds how often the watch looks at the clock.
const minStallTick = time.Millisecond

// stallTimeout is the window of a Preparer; 0 or less means none.
func (p *Preparer) stallTimeout() time.Duration {
	if p.StallTimeout != 0 {
		return p.StallTimeout
	}
	return envStallTimeout()
}

// progressWatch gives up on a prepare that stops making progress. Fetching
// the manifest, reading any byte of an object, writing a decompressed blob
// to disk, syncing it and finishing an object count as progress; a download
// that keeps receiving data or writing it is never cut short, however long
// it takes, and while a sync runs the window is held open. Retries and
// backoff waits do not count, so a source that keeps failing fast or slowly
// is abandoned once the window has passed since the last progress,
// whichever per-object attempt it is on.
type progressWatch struct {
	window time.Duration
	last   atomic.Int64
	busy   atomic.Int32
	ctx    context.Context
	cancel context.CancelCauseFunc
	once   sync.Once
	done   chan struct{}
}

// watchProgress starts the watch of one prepare. Requests made with the
// returned context are canceled, with ErrNoProgress as the cause, once the
// window passes without progress.
func (p *Preparer) watchProgress(ctx context.Context) (context.Context, *progressWatch) {
	w := &progressWatch{window: p.stallTimeout(), done: make(chan struct{})}
	if w.window <= 0 {
		w.ctx = ctx
		return ctx, w
	}
	w.ctx, w.cancel = context.WithCancelCause(ctx)
	w.mark()
	tick := max(min(w.window/10, time.Second), minStallTick)
	go func() {
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-w.ctx.Done():
				return
			case <-ticker.C:
				if w.busy.Load() == 0 && time.Since(time.Unix(0, w.last.Load())) >= w.window {
					w.cancel(fmt.Errorf("%w for %s", ErrNoProgress, w.window))
					return
				}
			}
		}
	}()
	return w.ctx, w
}

// mark records progress.
func (w *progressWatch) mark() {
	if w != nil {
		w.last.Store(time.Now().UnixNano())
	}
}

// whileBusy runs fn, local work that makes progress without a sign of it
// (flushing a file to disk), holding the window open until fn returns.
func (w *progressWatch) whileBusy(fn func() error) error {
	if w == nil {
		return fn()
	}
	w.mark()
	w.busy.Add(1)
	defer func() {
		w.mark()
		w.busy.Add(-1)
	}()
	return fn()
}

// progressWriter marks progress on every write that stores bytes.
type progressWriter struct {
	w     io.Writer
	watch *progressWatch
}

func (p progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if n > 0 {
		p.watch.mark()
	}
	return n, err
}

// stop ends the watch; the work after it, composing the image, is local.
func (w *progressWatch) stop() {
	w.once.Do(func() {
		close(w.done)
		if w.cancel != nil {
			w.cancel(nil)
		}
	})
}

// explain turns the error of a request the watch canceled into one that
// says why. Both the cause and the last failure stay in the error chain, so
// a 404 that arrived as the window closed is still Unobtainable.
func (w *progressWatch) explain(err error) error {
	if err == nil || w.cancel == nil {
		return err
	}
	if cause := context.Cause(w.ctx); errors.Is(cause, ErrNoProgress) && !errors.Is(err, ErrNoProgress) {
		return fmt.Errorf("%w; last error: %w", cause, err)
	}
	return err
}
