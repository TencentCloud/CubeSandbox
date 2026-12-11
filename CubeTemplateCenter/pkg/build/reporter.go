// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// reportMaxAttempts bounds the retry loop. With reportBaseBackoff=500ms and
	// doubling, 6 attempts span ~15s of wall time — long enough to ride out a
	// CubeMaster rolling restart without holding the build goroutine forever.
	reportMaxAttempts = 6
	// terminalReportMaxAttempts is used for terminal reports (BUILT / FAILED).
	// Losing a terminal report leaves the job stuck in RUNNING until the
	// reconciler times it out, so it is worth retrying much harder.
	terminalReportMaxAttempts = 12
)

// terminalReportCancelGrace bounds how long a terminal report keeps retrying
// after the build context is cancelled (TemplateCenter shutdown), so the FAILED
// report still reaches CubeMaster without holding shutdown for minutes.
var terminalReportCancelGrace = 10 * time.Second

// Backoff schedule. These are variables rather than constants purely so tests
// can shrink them; nothing in production reassigns them.
var (
	reportBaseBackoff = 500 * time.Millisecond
	reportMaxBackoff  = 5 * time.Second
)

// Reporter reports build status back to CubeMaster.
// CubeMaster receives the callback and writes DB.
type Reporter struct {
	masterURL  string
	token      string
	httpClient *http.Client

	mu             sync.Mutex
	phase          string
	progress       int
	phaseChangedAt time.Time
	phaseDirty     bool
	terminalSent   bool

	// sendMu orders HTTP sends across Report and sendHeartbeat without being
	// held across retry backoff sleeps, so a retrying non-terminal report
	// neither blocks progress flushes nor lands after a terminal report.
	sendMu sync.Mutex
}

// heartbeatRepairWindow is how long after a phase change the heartbeat keeps
// re-sending an unacknowledged phase. Long enough to repair a lost phase
// report; short enough that a step stuck in one phase still goes stale for
// the reconciler.
var heartbeatRepairWindow = 10 * time.Minute

// CurrentPhase returns the last RUNNING phase and progress this reporter sent.
func (r *Reporter) CurrentPhase() (string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.phase, r.progress
}

func (r *Reporter) recordPhase(fields map[string]any) (phase string, progress int, tracked bool) {
	status, _ := fields["status"].(string)
	phase, _ = fields["phase"].(string)
	if !strings.EqualFold(status, "RUNNING") || phase == "" {
		return "", 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if phase != r.phase {
		r.phaseChangedAt = time.Now()
	}
	r.phase = phase
	if p, ok := fields["progress"].(int); ok {
		r.progress = p
	}
	r.phaseDirty = true
	return r.phase, r.progress, true
}

func (r *Reporter) ackPhase(phase string, progress int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phase == phase && r.progress == progress {
		r.phaseDirty = false
	}
}

// StartHeartbeat re-sends the current phase every interval, for up to
// heartbeatRepairWindow after each phase change, whenever that phase has not
// yet been acknowledged by CubeMaster, until stop is called or a terminal
// report has been sent. A non-terminal report that exhausted its retries is
// otherwise never repaired, and the job shows the previous phase until the
// next one arrives.
func (r *Reporter) StartHeartbeat(ctx context.Context, jobID string, interval time.Duration) (stop func()) {
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				r.sendHeartbeat(hbCtx, jobID)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (r *Reporter) sendHeartbeat(ctx context.Context, jobID string) {
	if ctx.Err() != nil || !r.sendMu.TryLock() {
		return
	}
	defer r.sendMu.Unlock()

	r.mu.Lock()
	terminal, dirty := r.terminalSent, r.phaseDirty
	phase, progress, changedAt := r.phase, r.progress, r.phaseChangedAt
	r.mu.Unlock()
	if terminal || !dirty || phase == "" || time.Since(changedAt) > heartbeatRepairWindow {
		return
	}
	body, err := json.Marshal(map[string]any{"status": "RUNNING", "phase": phase, "progress": progress})
	if err != nil {
		return
	}
	url := fmt.Sprintf("%s/internal/template/jobs/%s/status", r.masterURL, jobID)
	if _, err := r.postOnce(ctx, url, body); err != nil {
		log.G(ctx).Warnf("heartbeat for job %s failed: %v", jobID, err)
		return
	}
	r.ackPhase(phase, progress)
}

// NewReporter creates a new status reporter. The CubeMaster base URL comes from
// CUBE_MASTER_ADDR (default http://localhost:8089, which is correct for the
// single-host one-click layout). The retired CUBE_TEMPLATE_CENTER_MASTER_ENDPOINT
// and CUBE_MASTER_ENDPOINT spellings still work; see pkg/tcconfig.
//
// The callback token (CUBE_TEMPLATE_CALLBACK_TOKEN) authenticates the report:
// CubeMaster rejects callbacks without it once the variable is set there.
func NewReporter() *Reporter {
	return &Reporter{
		masterURL: tcconfig.MasterEndpoint(),
		token:     tcconfig.CallbackToken(),
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// Report sends a status update to CubeMaster, retrying with exponential
// backoff on transport errors and 5xx responses.
//
// CubeMaster's POST /internal/template/jobs/:job_id/status handler receives
// this. Terminal reports (BUILT / FAILED) get a larger retry budget because
// dropping one leaves the job stuck in RUNNING until the reconciler
// (pkg/reconcile) times it out.
func (r *Reporter) Report(ctx context.Context, jobID string, fields map[string]any) error {
	body, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("marshal status: %w", err)
	}

	attempts := reportMaxAttempts
	terminal := isTerminalReport(fields)
	var trackedPhase string
	var trackedProgress int
	var tracked bool
	if terminal {
		r.mu.Lock()
		r.terminalSent = true
		r.mu.Unlock()
		attempts = terminalReportMaxAttempts
		// Losing the terminal report leaves the job RUNNING until the
		// reconciler sweeps it, so it must outlive the build context.
		grace := terminalReportCancelGrace
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), grace)
			defer cancel()
		} else {
			detached, cancel := context.WithCancel(context.WithoutCancel(ctx))
			defer cancel()
			stop := context.AfterFunc(ctx, func() {
				time.AfterFunc(grace, cancel)
			})
			defer stop()
			ctx = detached
		}
	} else {
		trackedPhase, trackedProgress, tracked = r.recordPhase(fields)
	}

	url := fmt.Sprintf("%s/internal/template/jobs/%s/status", r.masterURL, jobID)

	log.G(ctx).Infof("report status to master: job_id=%s url=%s fields=%+v", jobID, url, fields)

	backoff := reportBaseBackoff
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		attemptCtx := ctx
		var attemptSpan trace.Span
		if terminal {
			attemptCtx, attemptSpan = telemetry.StartIfTraced(ctx, telemetry.SpanTemplateArtifactReportAttempt,
				trace.WithSpanKind(trace.SpanKindClient),
				trace.WithAttributes(
					attribute.String(telemetry.AttrJobID, jobID),
					attribute.Int(telemetry.AttrAttempt, attempt),
				))
		}
		r.sendMu.Lock()
		if !terminal {
			r.mu.Lock()
			done := r.terminalSent
			r.mu.Unlock()
			if done {
				r.sendMu.Unlock()
				telemetry.End(attemptSpan, nil)
				return nil
			}
		}
		retryable, err := r.postOnce(attemptCtx, url, body)
		if err == nil && tracked {
			r.ackPhase(trackedPhase, trackedProgress)
		}
		r.sendMu.Unlock()
		if err == nil {
			telemetry.End(attemptSpan, nil)
			if attempt > 1 {
				log.G(ctx).Infof("report status succeeded on attempt %d: job_id=%s", attempt, jobID)
			}
			return nil
		}
		telemetry.End(attemptSpan, err)
		lastErr = err
		if !retryable {
			return err
		}
		if attempt == attempts {
			break
		}
		log.G(ctx).Warnf("report status attempt %d/%d failed (retrying in %s): job_id=%s err=%v",
			attempt, attempts, backoff, jobID, err)

		// Use a timer rather than time.Sleep so a canceled context aborts
		// the wait immediately.
		waitCtx := ctx
		var backoffSpan trace.Span
		if terminal {
			waitCtx, backoffSpan = telemetry.StartIfTraced(ctx, telemetry.SpanTemplateArtifactReportBackoff,
				trace.WithAttributes(
					attribute.String(telemetry.AttrJobID, jobID),
					attribute.Int(telemetry.AttrAttempt, attempt),
					attribute.Int64(telemetry.AttrWaitMS, backoff.Milliseconds()),
				))
		}
		timer := time.NewTimer(backoff)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			telemetry.End(backoffSpan, waitCtx.Err())
			return fmt.Errorf("report status aborted: %w (last error: %v)", waitCtx.Err(), lastErr)
		case <-timer.C:
			telemetry.End(backoffSpan, nil)
		}
		if backoff = backoff * 2; backoff > reportMaxBackoff {
			backoff = reportMaxBackoff
		}
	}
	return fmt.Errorf("report status gave up after %d attempts: %w", attempts, lastErr)
}

// postOnce performs one POST. retryable is true for transport errors, 429 and
// 5xx; it is false for 4xx (other than 429), which indicate a payload/routing
// bug that retrying cannot fix.
func (r *Reporter) postOnce(ctx context.Context, url string, body []byte) (retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if r.token != "" {
		req.Header.Set(constants.TemplateCallbackTokenHeader, r.token)
	}
	telemetry.InjectHTTP(ctx, req.Header)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		// Never retry once the caller's context is done.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, fmt.Errorf("http post: %w", err)
		}
		return true, fmt.Errorf("http post: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return false, nil
	}

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	err = fmt.Errorf("master returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return true, err
	}
	return false, err
}

// isTerminalReport reports whether fields carry a terminal job status.
func isTerminalReport(fields map[string]any) bool {
	status, _ := fields["status"].(string)
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "BUILT", "FAILED", "READY":
		return true
	}
	return false
}

// Close cleans up the reporter.
func (r *Reporter) Close() {
	r.httpClient.CloseIdleConnections()
}
