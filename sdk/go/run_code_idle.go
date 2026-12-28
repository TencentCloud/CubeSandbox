// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrRunCodeIdleTimeout matches an expired RunCodeOptions.IdleTimeout via errors.Is.
var ErrRunCodeIdleTimeout = errors.New("cubesandbox: RunCode idle timeout")

// Only the goroutine consuming the stream touches this reader. The timer
// callback only cancels the request, which interrupts both Do and Body.Read.
type runCodeIdleReader struct {
	ctx     context.Context
	timeout time.Duration
	timer   *time.Timer
	body    io.ReadCloser
	cancel  context.CancelCauseFunc
	waiting bool
}

// Start the idle clock only after constructing the request. Once headers
// arrive, transfer ownership of the timer and cancellation to the body.
func (s *Sandbox) openCodeStream(req *http.Request, timeout time.Duration) (*http.Response, *runCodeIdleReader, error) {
	if timeout <= 0 {
		resp, err := s.client.dataHTTP.Do(req)
		return resp, nil, err
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	idle := &runCodeIdleReader{ctx: ctx, cancel: cancel, timeout: timeout}
	idle.timer = time.AfterFunc(timeout, func() { cancel(ErrRunCodeIdleTimeout) })
	resp, err := s.client.dataHTTP.Do(req.WithContext(ctx))
	if waitErr := idle.finishWait(); waitErr != nil {
		if err == nil {
			resp.Body.Close()
		}
		err = waitErr
	}
	if err != nil {
		cancel(nil)
		return nil, nil, err
	}
	idle.body = resp.Body
	resp.Body = idle
	return resp, idle, nil
}

func (r *runCodeIdleReader) Close() error {
	r.timer.Stop()
	r.cancel(nil)
	return r.body.Close()
}

func (r *runCodeIdleReader) finishWait() error {
	if !r.timer.Stop() {
		// An AfterFunc callback may still be starting. Never reset a fired
		// timer. Wait for cancellation and preserve whichever cause won.
		<-r.ctx.Done()
		if errors.Is(context.Cause(r.ctx), ErrRunCodeIdleTimeout) {
			return fmt.Errorf("%w after %s", ErrRunCodeIdleTimeout, r.timeout)
		}
	}
	return r.ctx.Err()
}

func (r *runCodeIdleReader) Read(p []byte) (int, error) {
	if !r.waiting {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		r.timer.Reset(r.timeout)
		r.waiting = true
	}
	n, err := r.body.Read(p)
	if n == 0 && err == nil && r.ctx.Err() == nil {
		return 0, nil // No progress. Keep the current window running.
	}
	r.waiting = false
	if waitErr := r.finishWait(); waitErr != nil {
		return 0, waitErr
	}
	return n, err
}
