// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// resumeRetryBudget caps how long Connect and Resume keep calling while
	// the server finishes a resume in the background. It applies only when
	// ctx has no deadline of its own, and outlasts the server's resume
	// budget (create_timeout_insec, 600s by default, starting once the
	// per-sandbox lock is acquired) plus a lock wait (one in-flight resume
	// or pause, at most that same budget) and bookkeeping. An operator who
	// raises create_timeout_insec above ~600s should pass their own ctx
	// deadline of about twice that value.
	resumeRetryBudget = 12 * time.Minute
	// lifecycleRequestTimeout outlasts CubeAPI's 110s resume budget. After
	// that budget CubeAPI answers resume with 202 and connect with 503 +
	// Retry-After while the resume continues on the server.
	lifecycleRequestTimeout = 130 * time.Second
	// defaultRetryAfter applies when Retry-After is missing or unusable.
	defaultRetryAfter = 2 * time.Second
	// maxRetryAfter caps the delay a server can ask for.
	maxRetryAfter = 60 * time.Second
)

// postUntilSettled POSTs path until the answer is not a "still working" one,
// then decodes it like doJSON. A 503 with Retry-After is retried after that
// delay; so is a 202 when retryAccepted is set. When the delay would not fit
// in ctx's remaining time, the last answer is returned as is. sawAccepted
// reports whether the server answered 202 at least once.
func (c *Client) postUntilSettled(ctx context.Context, path string, body any, out any, retryAccepted bool, okStatuses ...int) (sawAccepted bool, err error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, resumeRetryBudget)
		defer cancel()
	}
	httpClient := *c.controlHTTP
	if httpClient.Timeout > 0 && httpClient.Timeout < lifecycleRequestTimeout {
		httpClient.Timeout = lifecycleRequestTimeout
	}
	for {
		req, err := c.newRequest(ctx, http.MethodPost, path, body)
		if err != nil {
			return sawAccepted, err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return sawAccepted, err
		}
		if resp.StatusCode == http.StatusAccepted {
			sawAccepted = true
		}
		wait, again := retryDelay(resp, retryAccepted, time.Now())
		deadline, _ := ctx.Deadline()
		if !again || time.Until(deadline) <= wait {
			return sawAccepted, decodeJSONResponse(resp, out, okStatuses)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return sawAccepted, fmt.Errorf("cubesandbox: sandbox is still resuming on the server: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// retryDelay reports whether resp asks the caller to come back, and when.
func retryDelay(resp *http.Response, retryAccepted bool, now time.Time) (time.Duration, bool) {
	switch {
	case retryAccepted && resp.StatusCode == http.StatusAccepted:
	case resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "":
	default:
		return 0, false
	}
	return parseRetryAfter(resp.Header.Get("Retry-After"), now), true
}

// parseRetryAfter reads Retry-After as seconds (fractions allowed) or an
// HTTP date, capped at maxRetryAfter. Missing, invalid, negative or past
// values fall back to defaultRetryAfter.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if secs, err := strconv.ParseFloat(value, 64); err == nil {
		if math.IsNaN(secs) || secs <= 0 {
			return defaultRetryAfter
		}
		if secs >= maxRetryAfter.Seconds() {
			return maxRetryAfter
		}
		return time.Duration(secs * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil {
		wait := at.Sub(now)
		switch {
		case wait <= 0:
			return defaultRetryAfter
		case wait > maxRetryAfter:
			return maxRetryAfter
		default:
			return wait
		}
	}
	return defaultRetryAfter
}

// decodeJSONResponse closes resp after checking its status and decoding the
// body into out (when out is set and there is a body).
func decodeJSONResponse(resp *http.Response, out any, okStatuses []int) error {
	defer resp.Body.Close()
	if !statusOK(resp.StatusCode, okStatuses) {
		return apiErrorFromResponse(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
