// SPDX-License-Identifier: Apache-2.0

package image

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// Per-layer download retry policy. These are variables rather than constants
// purely so tests can shrink them; nothing in production reassigns them.
var (
	// layerDownloadMaxAttempts is the total number of tries for one layer:
	// the initial attempt plus layerDownloadMaxAttempts-1 retries. Retries
	// cover the complete download of one layer; the stream is reopened from
	// the start on each attempt because the registry blob API does not
	// guarantee resumable streams.
	layerDownloadMaxAttempts = 4
	// layerDownloadBaseBackoff doubles on every consecutive failure of the
	// same layer and is capped by layerDownloadMaxBackoff.
	layerDownloadBaseBackoff = 500 * time.Millisecond
	layerDownloadMaxBackoff  = 8 * time.Second
	// layerDownloadJitterFraction caps the random jitter added on top of the
	// backoff so many layers failing together do not all retry on the same
	// instant and overload the registry.
	layerDownloadJitterFraction = 0.25
)

// errLayerDownloadAborted is returned by individual layer goroutines once the
// circuit breaker has tripped; StreamRegistryToDir replaces the build's error
// with the breaker's preserved root cause, so this never reaches callers as
// the final error.
var errLayerDownloadAborted = errors.New("layer download aborted: too many concurrent layer failures (circuit breaker)")

// permanentDownloadErrorMarkers is checked before transientDownloadErrorMarkers
// in the message-matching fallback: an error that both reads permanent and
// transient must not burn retries.
var permanentDownloadErrorMarkers = []string{
	"connection refused", // service not listening
	"no space left",
	"unauthorized",
	"authentication required",
	"access denied",
	"denied",
	"forbidden",
	"not found",
	"blob unknown",
	"manifest unknown",
	"name unknown",
	"digest mismatch",
	"digest verification",
	"invalid digest",
}

var transientDownloadErrorMarkers = []string{
	"unexpected eof",
	"connection reset",
	"broken pipe",
	"timeout",
	"temporarily unavailable",
}

// isTransientDownloadError reports whether a fresh attempt at the same layer
// download plausibly succeeds: err looks like a transient network failure
// (connection dropped mid-transfer, connection reset, timeouts) rather than a
// permanent one (authentication/authorization, missing image or layer, digest
// mismatch, service not listening).
//
// Classification prefers structured error types over message matching; message
// matching is only a fallback because error strings can change across Go
// versions, platforms, and TLS implementations. Errors that cannot be
// classified default to transient: they are overwhelmingly network-related on
// a blob download path, the retry count bounds the cost of being wrong, and
// the circuit breaker bounds the cost of being wrong about many layers at
// once.
func isTransientDownloadError(err error) bool {
	if err == nil {
		return false
	}
	// A canceled build is never retried; the caller aborts on context
	// cancellation before this result can matter, but classification itself
	// must not turn a user cancellation into a retry.
	if errors.Is(err, context.Canceled) {
		return false
	}

	// Structured registry protocol errors: go-containerregistry reports HTTP
	// failures as *transport.Error and already encodes which statuses and
	// registry error codes are worth retrying (408/429/5xx vs 401/403/404).
	var terr *transport.Error
	if errors.As(err, &terr) {
		return terr.Temporary()
	}

	// Network-level timeouts.
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}

	// Kernel socket errors. ECONNREFUSED means nothing is listening (retrying
	// cannot help); ENOSPC is a local disk failure, not a network blip.
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE,
			syscall.ETIMEDOUT, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
			syscall.ENETDOWN, syscall.ENETRESET:
			return true
		case syscall.ECONNREFUSED, syscall.ENOSPC:
			return false
		}
	}

	// Stream-level truncation: the connection closed mid-transfer. This is
	// the "unexpected EOF" shape reported on large-image pulls.
	if errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, io.ErrShortWrite) {
		return true
	}

	// An inner per-request deadline (HTTP client timeout) is transient. The
	// overall build deadline is observed by the caller before retrying.
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	// Fallback: message matching.
	msg := strings.ToLower(err.Error())
	for _, marker := range permanentDownloadErrorMarkers {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	for _, marker := range transientDownloadErrorMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return true
}

// layerRetryBackoff returns how long to wait after a failed attempt number
// (1-based) before the next attempt: roughly doubling with a random jitter so
// layers failing together do not retry in lockstep.
func layerRetryBackoff(attempt int) time.Duration {
	if layerDownloadBaseBackoff <= 0 {
		return 0
	}
	d := layerDownloadBaseBackoff
	for i := 1; i < attempt && d < layerDownloadMaxBackoff; i++ {
		d *= 2
	}
	if d > layerDownloadMaxBackoff {
		d = layerDownloadMaxBackoff
	}
	jitter := time.Duration(rand.Float64() * float64(d) * layerDownloadJitterFraction)
	return d + jitter
}

// waitLayerRetryBackoff waits out the backoff for a failed attempt number
// (1-based). It returns false if ctx was canceled first, so an aborted build
// does not keep layers sleeping.
func waitLayerRetryBackoff(ctx context.Context, attempt int) bool {
	d := layerRetryBackoff(attempt)
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// breakerThresholdForConcurrency returns how many layers must be failing at
// the same time before the whole build is aborted. The threshold is relative
// to the number of concurrent downloads rather than the total number of
// layers, since only a limited number of layers are ever in flight at once;
// half of them failing together is a strong signal that the network is
// globally down. It never drops below 2 so a single unlucky layer on a
// low-concurrency build still gets its per-layer retries instead of tripping
// the breaker.
func breakerThresholdForConcurrency(jobs int) int {
	if jobs < 4 {
		return 2
	}
	return jobs / 2
}

// layerFailureBreaker is a one-shot circuit breaker over per-layer download
// retries. Per-layer retry handles an isolated failure, but during a global
// outage every layer fails at once and each would independently burn through
// its retries, wasting time and adding load to an already-struggling network.
// A layer is counted as failing between a failed attempt and the start of its
// next attempt (i.e. while it is backing off). Once roughly
// breakerThresholdForConcurrency layers are failing together, the breaker
// trips: onTrip cancels the build context and no layer starts another attempt.
//
// The breaker is intentionally one-shot: once it trips, the build fails and
// the caller re-runs template create, which starts fresh. There is no
// half-open recovery, as that would add complexity without benefit for a
// single build. The cause is the underlying error of the failing attempt that
// tripped it (e.g. the unexpected EOF), so operators can tell a global
// network outage apart from a user cancellation.
type layerFailureBreaker struct {
	mu        sync.Mutex
	failing   int
	threshold int
	fired     bool
	cause     error
	onTrip    func()
}

func newLayerFailureBreaker(threshold int, onTrip func()) *layerFailureBreaker {
	if threshold < 1 {
		threshold = 1
	}
	return &layerFailureBreaker{threshold: threshold, onTrip: onTrip}
}

// recordFailure counts a layer whose download attempt just failed and that is
// about to back off and retry. If the concurrent-failure count reaches the
// threshold, the breaker trips (once) and invokes onTrip.
func (b *layerFailureBreaker) recordFailure(cause error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failing++
	if b.fired {
		return
	}
	if b.failing >= b.threshold {
		b.fired = true
		b.cause = cause
		if b.onTrip != nil {
			b.onTrip()
		}
	}
}

// recordResume marks a layer as having left its failed state: its backoff
// elapsed and its next attempt is starting (or it gave up for good).
func (b *layerFailureBreaker) recordResume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failing > 0 {
		b.failing--
	}
}

// tripped reports whether the breaker has fired; a tripped breaker forbids
// any further download attempts.
func (b *layerFailureBreaker) tripped() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fired
}

// failure returns the root-cause error that tripped the breaker, or nil if it
// never tripped.
func (b *layerFailureBreaker) failure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cause
}
