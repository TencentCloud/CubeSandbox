// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// maxManifestBytes bounds the manifest response (manifests are a few KiB).
const maxManifestBytes = 16 << 20

// maxRetryAfter caps how long a Retry-After header can make an attempt wait.
const maxRetryAfter = time.Minute

// MaxDecoderWindow bounds the zstd window an object may ask for, and with it
// the memory one decoder holds. CubeTemplateCenter compresses in independent
// 8 MiB frames; 32 MiB leaves room and refuses anything far larger.
const MaxDecoderWindow = 32 << 20

// downloadTempPrefix names the temporary file a blob is downloaded into.
const downloadTempPrefix = ".download-"

// syncFile flushes a stored blob; tests swap it to make it slow.
var syncFile = func(f *os.File) error { return f.Sync() }

// StatusError is a non-success HTTP answer from CubeMaster or the object
// store.
type StatusError struct {
	Code       int
	Body       string
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("status %d", e.Code)
	}
	return fmt.Sprintf("status %d: %s", e.Code, e.Body)
}

// Unobtainable reports a failure every node would hit: the source says the
// artifact or one of its objects does not exist (404, 410). Retrying on
// another node cannot help.
func Unobtainable(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusGone)
}

// errStalled reports a response body that stopped arriving.
var errStalled = errors.New("transfer stalled")

// retryable reports whether asking again can succeed: the source throttled
// or failed (429, 5xx), or the transfer broke off. A missing object, a
// refused token or content that does not match the manifest does not change.
func retryable(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code == http.StatusTooManyRequests || se.Code >= http.StatusInternalServerError
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, errStalled) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// transportFailure reports an error that says the endpoint could not be
// talked to at all, as opposed to an answer it gave.
func transportFailure(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return false
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, errStalled)
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return min(time.Duration(secs)*time.Second, maxRetryAfter)
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), maxRetryAfter)
	}
	return 0
}

var (
	defaultMasterClient = &http.Client{
		Transport: boundedTransport(60 * time.Second),
		// An object request may be redirected to the object store. It is
		// fetched with the direct client, without the artifact token.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defaultDirectClient = &http.Client{Transport: boundedTransport(10 * time.Second)}
)

// boundedTransport bounds connect and response-header time; a body that
// keeps arriving is not time limited (see idleBody).
func boundedTransport(headerTimeout time.Duration) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.ResponseHeaderTimeout = headerTimeout
	return t
}

func (p *Preparer) masterClient() *http.Client {
	if p.Client == nil {
		return defaultMasterClient
	}
	c := *p.Client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func (p *Preparer) directClient() *http.Client {
	if p.DirectClient == nil {
		return defaultDirectClient
	}
	return p.DirectClient
}

func (p *Preparer) idleTimeout() time.Duration {
	if p.IdleTimeout > 0 {
		return p.IdleTimeout
	}
	return DefaultIdleTimeout
}

// get sends one GET. A 2xx answer, or a redirect when client does not follow
// redirects, is returned with its body; any other answer becomes a
// StatusError. The body aborts with errStalled when it stops arriving for the
// idle timeout. URLs in transport errors lose their query: it may hold a
// token or an object store signature.
func (p *Preparer) get(ctx context.Context, client *http.Client, rawURL, token string) (*http.Response, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	if token != "" {
		req.Header.Set(rootfsmanifest.DownloadTokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, withoutURLQuery(err)
	}
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	if !success && !isRedirect(resp.StatusCode) {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		cancel()
		return nil, &StatusError{
			Code:       resp.StatusCode,
			Body:       strings.TrimSpace(string(body)),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	body := &idleBody{ReadCloser: resp.Body, idle: p.idleTimeout(), cancel: cancel}
	body.timer = time.AfterFunc(body.idle, func() {
		body.fired.Store(true)
		cancel()
	})
	body.timer.Stop()
	resp.Body = body
	return resp, nil
}

func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// idleBody cancels its request when one read waits longer than idle, and
// reports that as errStalled. Time between reads does not count.
type idleBody struct {
	io.ReadCloser
	idle   time.Duration
	timer  *time.Timer
	fired  atomic.Bool
	cancel context.CancelFunc
}

func (b *idleBody) Read(buf []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(buf)
	b.timer.Stop()
	if err != nil && b.fired.Load() {
		err = fmt.Errorf("%w: no data for %s", errStalled, b.idle)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

func withoutURLQuery(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if u, parseErr := url.Parse(urlErr.URL); parseErr == nil {
			u.RawQuery = ""
			urlErr.URL = u.String()
		}
	}
	return err
}

// withRetry runs attempt until it succeeds, fails for good, the attempts
// run out or ctx ends, waiting with jittered exponential backoff (or the
// source's Retry-After) in between.
func (p *Preparer) withRetry(ctx context.Context, what string, attempt func() error) error {
	attempts := p.RetryAttempts
	if attempts <= 0 {
		attempts = DefaultRetryAttempts
	}
	wait := p.RetryBackoff
	if wait <= 0 {
		wait = DefaultRetryBackoff
	}
	maxWait := p.MaxRetryBackoff
	if maxWait <= 0 {
		maxWait = DefaultMaxRetryBackoff
	}
	for n := 1; ; n++ {
		err := attempt()
		if err == nil || n >= attempts || !retryable(err) || ctx.Err() != nil {
			if err != nil && n > 1 {
				err = fmt.Errorf("%w (after %d attempts)", err, n)
			}
			return err
		}
		delay := wait + time.Duration(rand.Int64N(int64(wait)/2+1))
		var se *StatusError
		if errors.As(err, &se) && se.RetryAfter > delay {
			delay = se.RetryAfter
		}
		log.G(ctx).Warnf("%s: %v; retrying in %s (attempt %d of %d)", what, err, delay, n+1, attempts)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return err
		}
		wait = min(wait*2, maxWait)
	}
}

// fetchManifest downloads, parses and identifies the manifest, and checks
// its digest against the one CubeMaster announced in the response and the
// one the request expects.
func (p *Preparer) fetchManifest(ctx context.Context, req Request, watch *progressWatch) (*rootfsmanifest.Manifest, string, error) {
	var (
		data         []byte
		headerDigest string
	)
	err := p.withRetry(ctx, "fetch rootfs manifest", func() error {
		resp, err := p.get(ctx, p.masterClient(), req.ManifestURL, req.Token)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return &StatusError{Code: resp.StatusCode, Body: "unexpected answer to a manifest request"}
		}
		headerDigest = strings.TrimSpace(resp.Header.Get(rootfsmanifest.ManifestDigestHeader))
		data, err = io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("fetch rootfs manifest: %w", err)
	}
	watch.mark()
	if len(data) > maxManifestBytes {
		return nil, "", fmt.Errorf("rootfs manifest exceeds %d bytes", maxManifestBytes)
	}
	m, err := rootfsmanifest.Parse(data)
	if err != nil {
		return nil, "", err
	}
	digest, err := m.Digest()
	if err != nil {
		return nil, "", err
	}
	if headerDigest != "" && headerDigest != digest {
		return nil, "", fmt.Errorf("rootfs manifest digest is %s, the response says %s", digest, headerDigest)
	}
	if req.ExpectedDigest != "" && digest != req.ExpectedDigest {
		return nil, "", fmt.Errorf("rootfs manifest digest is %s, want %s", digest, req.ExpectedDigest)
	}
	return m, digest, nil
}

// downloadState is shared by the object downloads of one Prepare.
type downloadState struct {
	// watch records the progress the downloads make.
	watch *progressWatch
	// proxyOnly is set once a redirect to the object store could not be
	// reached: the remaining objects go straight through CubeMaster instead
	// of paying for the same failure again.
	proxyOnly atomic.Bool
}

func (p *Preparer) downloadAll(ctx context.Context, req Request, blobs []rootfsmanifest.Blob, watch *progressWatch) error {
	if len(blobs) == 0 {
		return nil
	}
	limit := p.Concurrency
	if limit <= 0 {
		limit = DefaultConcurrency
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	state := &downloadState{watch: watch}
	var stored atomic.Int32
	sem := make(chan struct{}, limit)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for _, b := range blobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			what := "download rootfs object " + b.ObjectKey
			err := p.withRetry(ctx, what, func() error { return p.downloadObject(ctx, req, state, b) })
			if err == nil {
				stored.Add(1)
			}
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", what, err)
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	// Every blob in place is success, even if the watch gave up meanwhile:
	// the last one may have been syncing to disk when the window closed.
	if int(stored.Load()) == len(blobs) {
		return nil
	}
	if firstErr == nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

// downloadObject makes one attempt at one object. CubeMaster answers the
// object request with the object, or with a redirect to the object store
// when direct download is enabled. A redirect that fails for any reason is
// retried once through CubeMaster with the proxy parameter set, which is
// always streamed.
func (p *Preparer) downloadObject(ctx context.Context, req Request, state *downloadState, b rootfsmanifest.Blob) error {
	objectURL, err := rootfsmanifest.ObjectURL(req.ManifestURL, b.ObjectKey)
	if err != nil {
		return err
	}
	if !state.proxyOnly.Load() {
		resp, err := p.get(ctx, p.masterClient(), objectURL, req.Token)
		if err != nil {
			return err
		}
		if !isRedirect(resp.StatusCode) {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return &StatusError{Code: resp.StatusCode, Body: "unexpected answer to an object request"}
			}
			return p.storeBlob(resp.Body, b, state.watch)
		}
		location, locErr := resp.Location()
		resp.Body.Close()
		if locErr == nil {
			err = p.downloadDirect(ctx, state, location.String(), b)
			if err == nil {
				return nil
			}
		} else {
			err = locErr
		}
		if ctx.Err() != nil {
			return err
		}
		if transportFailure(err) {
			state.proxyOnly.Store(true)
		}
		log.G(ctx).Warnf("rootfs object %s: object store download failed, using CubeMaster: %v", b.ObjectKey, err)
	}
	proxied, err := rootfsmanifest.ProxiedObjectURL(objectURL)
	if err != nil {
		return err
	}
	resp, err := p.get(ctx, p.masterClient(), proxied, req.Token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Code: resp.StatusCode, Body: "CubeMaster redirected a proxied object request"}
	}
	return p.storeBlob(resp.Body, b, state.watch)
}

// downloadDirect fetches one object from the presigned object store URL a
// redirect named. It carries no artifact token.
func (p *Preparer) downloadDirect(ctx context.Context, state *downloadState, location string, b rootfsmanifest.Blob) error {
	resp, err := p.get(ctx, p.directClient(), location, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Code: resp.StatusCode, Body: "unexpected answer from the object store"}
	}
	return p.storeBlob(resp.Body, b, state.watch)
}

// countingReader counts the compressed bytes read and keeps the first read
// error, so a broken transfer is reported as such rather than as whatever
// the decompressor makes of a truncated stream. Every byte read is progress.
type countingReader struct {
	r     io.Reader
	n     int64
	err   error
	watch *progressWatch
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	if n > 0 {
		c.watch.mark()
	}
	if err != nil && !errors.Is(err, io.EOF) && c.err == nil {
		c.err = err
	}
	return n, err
}

// storeBlob decompresses one object single-threaded into a temporary file in
// BlobDir while hashing it, checks the compressed size, the size and the
// sha256 against the manifest, makes it read-only and renames it into
// place.
func (p *Preparer) storeBlob(body io.Reader, b rootfsmanifest.Blob, watch *progressWatch) (err error) {
	compressed := &countingReader{r: io.LimitReader(body, b.CompressedSize+1), watch: watch}
	defer func() {
		if err != nil && compressed.err != nil && !errors.Is(err, compressed.err) {
			err = fmt.Errorf("%w (%v)", compressed.err, err)
		}
	}()
	// Decoder concurrency must be explicit: the library default scales with
	// the host's cores, and several objects decode at once.
	dec, err := zstd.NewReader(compressed, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(MaxDecoderWindow))
	if err != nil {
		return err
	}
	defer dec.Close()

	tmp, err := os.CreateTemp(p.BlobDir, downloadTempPrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	hasher := sha256.New()
	// Writing the decompressed blob is progress too: a highly compressible
	// blob arrives in few bytes and spends its time here.
	written, err := io.Copy(io.MultiWriter(progressWriter{w: tmp, watch: watch}, hasher), io.LimitReader(dec, b.Size+1))
	if err != nil {
		return err
	}
	if written != b.Size {
		return fmt.Errorf("decompressed %d bytes, manifest says %d", written, b.Size)
	}
	if got := "sha256:" + hex.EncodeToString(hasher.Sum(nil)); got != b.SHA256 {
		return fmt.Errorf("sha256 mismatch: got %s, manifest says %s", got, b.SHA256)
	}
	if _, err := io.Copy(io.Discard, compressed); err != nil {
		return err
	}
	if compressed.n != b.CompressedSize {
		return fmt.Errorf("received %d compressed bytes, manifest says %d", compressed.n, b.CompressedSize)
	}
	// Flushing a large blob can take longer than the window.
	if err := watch.whileBusy(func() error { return syncFile(tmp) }); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), p.blobPath(b.SHA256)); err != nil {
		return err
	}
	watch.mark()
	return nil
}
