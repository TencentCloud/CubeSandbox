// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/containerd/containerd/archive"
	"github.com/containerd/containerd/archive/compression"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/errgroup"
)

const (
	defaultNativeExportConcurrency = 6
	maxNativeExportConcurrency     = 32
	nativeExportJobsEnv            = "CUBEMASTER_NATIVE_ROOTFS_EXPORT_JOBS"
	// nativeCopyBufferSize is the buffer size for I/O operations. 1MB is chosen as a
	// good balance between memory usage and read/write system call overhead.
	nativeCopyBufferSize = 1024 * 1024

	// layerDownloadMaxRetries is the maximum number of retry attempts per layer
	// (not counting the initial attempt).
	layerDownloadMaxRetries = 3
	// layerDownloadBaseDelay is the initial backoff delay before the first retry.
	// Subsequent retries use exponential backoff (2s → 4s → 8s) with 50% jitter.
	layerDownloadBaseDelay = 2 * time.Second

	// nativeExportWallClockTimeout is the floor for the whole download + apply
	// phase (see nativeExportTimeout). It guards against dead registry
	// connections, which neither layer.Compressed() nor go-containerregistry's
	// transport bound on their own.
	nativeExportWallClockTimeout = 30 * time.Minute
	// nativeExportFloorThroughputBytesPerSec (1 MiB/s) is the pessimistic rate
	// used to size the wall-clock budget for large images: even a slow link
	// gets enough time, but a stalled one still hits a ceiling.
	nativeExportFloorThroughputBytesPerSec = 1 << 20
)

// ErrCircuitTripped is returned when the global circuit breaker trips due to
// too many concurrent layer download failures. Use errors.Is to check.
var ErrCircuitTripped = errors.New("circuit breaker tripped")

// errCircuitTripped wraps the root cause of a circuit breaker trip with
// diagnostic information about the failure state at the moment of tripping.
type errCircuitTripped struct {
	concurrentFailures int32
	threshold          int32
	cause              error
}

func (e *errCircuitTripped) Error() string {
	return fmt.Sprintf("circuit breaker tripped: %d/%d layers failed concurrently: %v",
		e.concurrentFailures, e.threshold, e.cause)
}

func (e *errCircuitTripped) Unwrap() error { return e.cause }

func (e *errCircuitTripped) Is(target error) bool {
	return target == ErrCircuitTripped
}

// isRetryableLayerError classifies an error as transient (retryable) or permanent.
// Uses type-first, string-fallback principle: structured error types are preferred
// over message string matching since error strings can change across Go versions,
// platforms, and TLS implementations.
func isRetryableLayerError(err error) bool {
	if err == nil {
		return false
	}
	// Type / sentinel checks (preferred).
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	// Registry HTTP errors: 429 (rate limit) and 5xx (transient server errors)
	// are exactly the cases retry exists for. go-containerregistry wraps these
	// in *transport.Error, whose Temporary() reports the same set.
	var tErr *transport.Error
	if errors.As(err, &tErr) && tErr.Temporary() {
		return true
	}
	// String fallback (only when type checks miss).
	msg := err.Error()
	if strings.Contains(msg, "unexpected EOF") {
		return true
	}
	if strings.Contains(msg, "connection reset by peer") {
		return true
	}
	if strings.Contains(msg, "i/o timeout") {
		return true
	}
	if strings.Contains(msg, "tls: use of closed connection") {
		return true
	}
	return false
}

var nativeCopyBufferPool = sync.Pool{
	New: func() any {
		return make([]byte, nativeCopyBufferSize)
	},
}

var (
	googleDefaultTokenSource                = google.DefaultTokenSource
	defaultKeychain          authn.Keychain = authn.DefaultKeychain // seam for tests
)

// nativeRootfsExportEnabled checks if CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED is enabled.
// By default, it is enabled, which avoids using external CLI tools (docker, skopeo, umoci).
func nativeRootfsExportEnabled() bool {
	v, err := strconv.ParseBool(os.Getenv("CUBEMASTER_NATIVE_ROOTFS_EXPORT_ENABLED"))
	return err != nil || v
}

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// registryAuthenticator resolves registry auth for a pull. Explicit credentials
// always win. For Google Artifact Registry, the docker keychain wins when it
// has credentials; otherwise Application Default Credentials (including GKE
// Workload Identity) are used. Other registries retain the DefaultKeychain
// fallback.
func registryAuthenticator(ctx context.Context, ref name.Reference, auth *RegistryAuthConfig) (authn.Authenticator, error) {
	if auth != nil && (auth.Username != "" || auth.Password != "") {
		return authn.FromConfig(authn.AuthConfig{
			Username: auth.Username,
			Password: auth.Password,
		}), nil
	}
	registry := ref.Context()
	// Docker-config credentials win over ADC; keychain errors propagate.
	resolved, err := defaultKeychain.Resolve(registry)
	if err != nil {
		return nil, err
	}
	if resolved != authn.Anonymous {
		return resolved, nil
	}
	if isGoogleArtifactRegistry(registry.RegistryStr()) {
		source, err := googleDefaultTokenSource(ctx, cloudPlatformScope)
		if err == nil {
			return &tokenSourceAuthenticator{source: source}, nil
		}
		// ADC is unavailable (e.g. not on GCP, Workload Identity misconfigured).
		// Fall through to anonymous, but log so this is distinguishable from a
		// permission problem at the registry.
		log.G(ctx).Debugf("Artifact Registry ADC unavailable for %s: %v", registry.RegistryStr(), err)
	}
	return authn.Anonymous, nil
}

// tokenSourceAuthenticator presents an OAuth2 access token as the
// `oauth2accesstoken` username that Artifact Registry expects. Token() is
// invoked on every Authorization() so the underlying ReuseTokenSource can
// refresh the token if a pull outlives its ~1h lifetime.
type tokenSourceAuthenticator struct {
	source oauth2.TokenSource
}

func (a *tokenSourceAuthenticator) Authorization() (*authn.AuthConfig, error) {
	token, err := a.source.Token()
	if err != nil {
		return nil, err
	}
	if token.AccessToken == "" {
		return nil, errors.New("ADC returned empty access token for Artifact Registry")
	}
	return &authn.AuthConfig{
		Username: "oauth2accesstoken",
		Password: token.AccessToken,
	}, nil
}

func isGoogleArtifactRegistry(registry string) bool {
	return strings.HasSuffix(strings.ToLower(registry), ".pkg.dev")
}

type progressReader struct {
	io.Reader
	onRead func(n int)
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.Reader.Read(p)
	if n > 0 && pr.onRead != nil {
		pr.onRead(n)
	}
	return n, err
}

// StreamRegistryToDir fetches and applies OCI layers directly into destDir.
func StreamRegistryToDir(ctx context.Context, source *PreparedSource, destDir string) error {
	img, err := nativeImageForSource(ctx, source)
	if err != nil {
		return err
	}

	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("native export failed to get layers: %w", err)
	}

	// Bound the whole download + apply phase so a dead registry connection
	// (half-open TCP, a server that never closes the body) cannot hang the
	// build forever. layer.Compressed() takes no context and
	// go-containerregistry sets no whole-request timeout, so without this the
	// only ceiling is the caller's deadline — which the build executor does not
	// set (rootCtx is cancel-only). If the caller already set an earlier
	// deadline, WithTimeout keeps the earlier one.
	ctx, cancel := context.WithTimeout(ctx, nativeExportTimeout(source.CompressedSizeBytes))
	defer cancel()

	var (
		downloadedBytes int64
		completedLayers int32
		totalBytes      = source.CompressedSizeBytes
		totalLayers     = len(layers)

		progressMu sync.Mutex
		lastTime   time.Time
		lastBytes  int64
	)

	reportProgress := func(force bool) {
		if source.OnPullProgress == nil {
			return
		}

		progressMu.Lock()
		defer progressMu.Unlock()

		now := time.Now()
		if !force && !lastTime.IsZero() && now.Sub(lastTime) < 800*time.Millisecond {
			return
		}

		downloaded := atomic.LoadInt64(&downloadedBytes)
		completed := int(atomic.LoadInt32(&completedLayers))

		var speed int64
		if !lastTime.IsZero() {
			dt := now.Sub(lastTime).Seconds()
			if dt > 0 {
				speed = int64(float64(downloaded-lastBytes) / dt)
			}
		}

		var percent float64
		if totalBytes > 0 {
			percent = float64(downloaded) / float64(totalBytes) * 100
			if percent > 100 {
				percent = 100
			}
		} else if totalLayers > 0 {
			percent = float64(completed) / float64(totalLayers) * 100
		}

		source.OnPullProgress(PullProgress{
			TotalBytes:      totalBytes,
			DownloadedBytes: downloaded,
			TotalLayers:     totalLayers,
			CompletedLayers: completed,
			SpeedBPS:        speed,
			Percent:         percent,
		})

		lastTime = now
		lastBytes = downloaded
	}

	reportProgress(true)

	// Step 1: Concurrently prefetch layers to disk to maximize network throughput.
	// Temp directory is created in destDir's workspace to utilize the same fast disk.
	prefetchDir, err := os.MkdirTemp(filepath.Dir(destDir), "native-prefetch-*")
	if err != nil {
		return fmt.Errorf("native export failed to create prefetch dir: %w", err)
	}
	defer os.RemoveAll(prefetchDir)

	// Layer cache (optional): shared blobs across related images are served
	// from local disk instead of re-downloading. Nil when disabled.
	cache := getLayerCache(ctx)

	jobs := nativeExportConcurrency()
	sem := make(chan struct{}, jobs)

	type layerFetch struct {
		path string
		err  error
		done chan struct{}
	}
	fetches := make([]*layerFetch, len(layers))
	for i := range fetches {
		fetches[i] = &layerFetch{done: make(chan struct{})}
	}

	eg, egCtx := errgroup.WithContext(ctx)

	// Circuit breaker state: shared across all layer download goroutines.
	retryCtx, retryCancel := context.WithCancel(egCtx)
	defer retryCancel()

	var (
		concurrentFailures atomic.Int32
		firstFailure       atomic.Value
		firstFailureOnce   sync.Once
		circuitTripped     atomic.Bool
		tripSnapshot       atomic.Int32
	)

	// Threshold is relative to in-flight concurrency (the semaphore bounds it),
	// not to len(layers): with a large image the counter can never exceed
	// `jobs`, so a len(layers)-based threshold would be unreachable. Half the
	// slots failing concurrently is a strong signal of a global outage. Small
	// images simply never trip and rely on per-layer retry alone.
	circuitThreshold := int32(jobs / 2)
	if circuitThreshold < 2 {
		circuitThreshold = 2
	}

	recordFirstFailure := func(err error) {
		firstFailureOnce.Do(func() { firstFailure.Store(err) })
	}

	checkCircuit := func() {
		n := concurrentFailures.Load()
		if n >= circuitThreshold && circuitTripped.CompareAndSwap(false, true) {
			tripSnapshot.Store(n)
			log.G(ctx).Warnf("circuit breaker tripped: %d/%d layers failed concurrently",
				n, circuitThreshold)
			retryCancel()
		}
	}

	buildCircuitError := func() error {
		var cause error
		if v := firstFailure.Load(); v != nil {
			cause = v.(error)
		}
		n := tripSnapshot.Load()
		if n == 0 {
			n = concurrentFailures.Load()
		}
		return &errCircuitTripped{
			concurrentFailures: n,
			threshold:          circuitThreshold,
			cause:              cause,
		}
	}

	// Schedule concurrent downloads.
	for i, l := range layers {
		layerIdx := i
		layer := l

		eg.Go(func() (derr error) {
			defer func() {
				if derr != nil {
					fetches[layerIdx].err = derr
				}
				close(fetches[layerIdx].done)
			}()

			select {
			case sem <- struct{}{}:
			case <-retryCtx.Done():
				if circuitTripped.Load() {
					return buildCircuitError()
				}
				return retryCtx.Err()
			}
			holdingSem := true
			releaseSem := func() {
				if holdingSem {
					holdingSem = false
					<-sem
				}
			}
			defer releaseSem()
			// reacquireSem re-takes a slot after a backoff sleep. It returns a
			// non-nil error only when the circuit tripped or the caller canceled
			// while we were waiting, so the caller can return it directly.
			reacquireSem := func() error {
				if holdingSem {
					return nil
				}
				select {
				case sem <- struct{}{}:
					holdingSem = true
					return nil
				case <-retryCtx.Done():
					if circuitTripped.Load() {
						return buildCircuitError()
					}
					return retryCtx.Err()
				}
			}

			// Track concurrent failure state for the circuit breaker.
			inFailedState := false
			defer func() {
				if inFailedState {
					inFailedState = false
					concurrentFailures.Add(-1)
				}
			}()
			enterFailedState := func() {
				if !inFailedState {
					inFailedState = true
					concurrentFailures.Add(1)
				}
			}

			// Resolve the layer's digest for the content-addressed cache.
			digest, digestErr := layer.Digest()
			var cacheKey string
			if digestErr == nil {
				cacheKey = digest.String()
			}

			// writeLayer copies one compressed layer stream into a fresh prefetch
			// file, optionally teeing it into the layer cache. It returns the temp
			// file path and the number of bytes copied. The byte count lets the
			// caller roll back progress when a retry discards a partial download.
			writeLayer := func(reader io.ReadCloser, cacheWriter *layerCacheTeeWriter) (string, int64, error) {
				f, err := os.CreateTemp(prefetchDir, fmt.Sprintf("layer-%03d-*.tar", layerIdx))
				if err != nil {
					return "", 0, fmt.Errorf("failed to create temp file for layer %d: %w", layerIdx, err)
				}
				buf := nativeCopyBufferPool.Get().([]byte)
				pr := &progressReader{
					Reader: reader,
					onRead: func(n int) {
						atomic.AddInt64(&downloadedBytes, int64(n))
						reportProgress(false)
					},
				}
				writers := []io.Writer{f}
				if cacheWriter != nil {
					writers = append(writers, cacheWriter)
				}
				written, copyErr := io.CopyBuffer(io.MultiWriter(writers...), pr, buf)
				_ = f.Close()
				nativeCopyBufferPool.Put(buf)
				if copyErr != nil {
					if cacheWriter != nil {
						cacheWriter.Abort()
					}
					_ = os.Remove(f.Name())
					return "", written, copyErr
				}
				return f.Name(), written, nil
			}

			var path string

			// Try the layer cache first: a hit copies from local disk with no
			// network, no retry, and no circuit-breaker accounting.
			var cacheSrc io.ReadCloser
			if cache != nil && cacheKey != "" {
				if rc, _, err := cache.Get(egCtx, cacheKey); err == nil && rc != nil {
					cacheSrc = rc
				} else if err != nil {
					log.G(egCtx).Debugf("layer cache get %s miss: %v", cacheKey, err)
				}
			}

			if cacheSrc != nil {
				// Cache hit: still materialize a prefetch file so the apply stage
				// has something to open. No cache tee (the blob is already there).
				p, _, err := writeLayer(cacheSrc, nil)
				_ = cacheSrc.Close()
				if err != nil {
					if retryCtx.Err() != nil {
						if circuitTripped.Load() {
							return buildCircuitError()
						}
						return retryCtx.Err()
					}
					return fmt.Errorf("failed to copy cached layer %d: %w", layerIdx, err)
				}
				path = p
			} else {
				// Cache miss (or cache disabled): download with retry.
				// Strict ordering on failure: recordFirstFailure → enterFailedState → checkCircuit.
				var lastErr error
				for attempt := 0; attempt <= layerDownloadMaxRetries; attempt++ {
					// Check for cancellation before each attempt.
					if retryCtx.Err() != nil {
						if circuitTripped.Load() {
							return buildCircuitError()
						}
						return retryCtx.Err()
					}

					if attempt > 0 {
						delay := layerDownloadBaseDelay * time.Duration(1<<uint(attempt-1))
						jitter := time.Duration(rand.Int63n(int64(delay/2) + 1))
						sleep := delay + jitter
						log.G(retryCtx).Warnf("retrying layer %d download (attempt %d/%d) after %v: %v",
							layerIdx, attempt+1, layerDownloadMaxRetries+1, sleep, lastErr)
						// Release the download slot while sleeping so a failed
						// layer does not starve healthy layers of concurrency.
						releaseSem()
						select {
						case <-time.After(sleep):
						case <-retryCtx.Done():
							if circuitTripped.Load() {
								return buildCircuitError()
							}
							return retryCtx.Err()
						}
						if err := reacquireSem(); err != nil {
							return err
						}
					}

					// Open network stream.
					rc, err := layer.Compressed()
					if err != nil {
						if retryCtx.Err() != nil {
							if circuitTripped.Load() {
								return buildCircuitError()
							}
							return retryCtx.Err()
						}
						if isRetryableLayerError(err) {
							lastErr = err
							recordFirstFailure(err)
							enterFailedState()
							checkCircuit()
							continue
						}
						return fmt.Errorf("failed to open compressed stream for layer %d: %w", layerIdx, err)
					}
					// Use a local copy so the closure captures this attempt's reader,
					// eliminating any theoretical cross-attempt contamination.
					attemptSrc := rc
					var closeOnce sync.Once
					closeSrc := func() { closeOnce.Do(func() { _ = attemptSrc.Close() }) }

					// Bridge context to explicitly abort network read if context cancels early.
					stopWatch := context.AfterFunc(retryCtx, closeSrc)

					var cacheWriter *layerCacheTeeWriter
					if cache != nil && cacheKey != "" {
						cacheWriter = newLayerCacheTeeWriter(retryCtx, cache, cacheKey)
					}

					p, written, copyErr := writeLayer(attemptSrc, cacheWriter)
					stopWatch()
					closeSrc()

					if copyErr != nil {
						// The partial download is discarded; roll back its bytes
						// so a retry does not inflate the reported progress.
						if written > 0 {
							atomic.AddInt64(&downloadedBytes, -written)
						}
						if retryCtx.Err() != nil {
							if circuitTripped.Load() {
								return buildCircuitError()
							}
							return retryCtx.Err()
						}
						if isRetryableLayerError(copyErr) {
							lastErr = copyErr
							recordFirstFailure(copyErr)
							enterFailedState()
							checkCircuit()
							continue
						}
						return fmt.Errorf("failed to download layer %d: %w", layerIdx, copyErr)
					}

					// Download succeeded.
					path = p

					// Commit the cache entry (tmp -> final rename).
					if cacheWriter != nil {
						if err := cacheWriter.Commit(); err != nil {
							log.G(retryCtx).Warnf("layer cache commit %s fail (build continues): %v", cacheKey, err)
						}
					}
					break
				}

				// All retries exhausted.
				if path == "" {
					return fmt.Errorf("failed to download layer %d after %d attempts: %w",
						layerIdx, layerDownloadMaxRetries+1, lastErr)
				}
			}

			atomic.AddInt32(&completedLayers, 1)
			reportProgress(true)

			fetches[layerIdx].path = path
			return nil
		})
	}

	// Step 2: Sequentially apply and immediately delete layers as they finish downloading.
	eg.Go(func() error {
		var br *bufio.Reader

		buildstep.Report(egCtx, StepApplyLayers, buildstep.UnitLayers, 0, int64(len(layers)))
		for i := 0; i < len(layers); i++ {
			select {
			case <-fetches[i].done:
			case <-retryCtx.Done():
				// If circuit breaker tripped, return the circuit error so
				// eg.Wait() propagates ErrCircuitTripped to the caller.
				if circuitTripped.Load() {
					return buildCircuitError()
				}
				return retryCtx.Err()
			}

			if fetches[i].err != nil {
				return fetches[i].err
			}

			path := fetches[i].path
			f, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("native export failed to open prefetched layer %d: %w", i, err)
			}

			// Reuse the same large buffer across all layers since extraction is strictly sequential.
			if br == nil {
				br = bufio.NewReaderSize(f, nativeCopyBufferSize)
			} else {
				br.Reset(f)
			}

			decompressed, err := compression.DecompressStream(br)
			if err != nil {
				_ = f.Close()
				if retryCtx.Err() != nil && circuitTripped.Load() {
					return buildCircuitError()
				}
				return fmt.Errorf("native export failed to decompress layer %d: %w", i, err)
			}
			// WithNoSameOwner,it squashes all uid/gid to the
			// unpacking user (root), breaking images with non-root-owned files.
			_, applyErr := archive.Apply(retryCtx, destDir, decompressed)
			_ = decompressed.Close()
			_ = f.Close() // safe to double close, ensures FD is freed immediately

			if applyErr != nil {
				if retryCtx.Err() != nil && circuitTripped.Load() {
					return buildCircuitError()
				}
				return fmt.Errorf("native export failed to apply layer %d to %q (Hint: this might require root privileges, CAP_MKNOD, or a destination filesystem that supports xattrs/capabilities): %w", i, destDir, applyErr)
			}

			// TODO: Cache layers securely per-tenant.
			// Delete temp file immediately to save disk space.
			_ = os.Remove(path)
			buildstep.Report(egCtx, StepApplyLayers, buildstep.UnitLayers, int64(i+1), int64(len(layers)))
		}
		return nil
	})

	if err := eg.Wait(); err != nil {
		// When our own wall-clock budget expired (not user cancellation and not
		// the circuit breaker), surface it as a timeout rather than a bare
		// context.Canceled so the failure reason is obvious.
		if ctxErr := ctx.Err(); ctxErr != nil && !circuitTripped.Load() && errors.Is(ctxErr, context.DeadlineExceeded) {
			return fmt.Errorf("native export exceeded its %s download budget: %w", nativeExportTimeout(source.CompressedSizeBytes), ctxErr)
		}
		return err
	}
	return nil
}

func nativeImageForSource(ctx context.Context, source *PreparedSource) (v1.Image, error) {
	if source == nil {
		return nil, fmt.Errorf("native export source is nil")
	}
	if source.nativeImage != nil {
		return source.nativeImage, nil
	}
	return nil, fmt.Errorf("native export source image was not prepared")
}

func nativeExportConcurrency() int {
	raw := os.Getenv(nativeExportJobsEnv)
	if raw == "" {
		return defaultNativeExportConcurrency
	}
	jobs, err := strconv.Atoi(raw)
	if err != nil || jobs <= 0 {
		return defaultNativeExportConcurrency
	}
	if jobs > maxNativeExportConcurrency {
		return maxNativeExportConcurrency
	}
	return jobs
}

// nativeExportTimeout sizes the wall-clock budget for the download + apply
// phase. It is the larger of a fixed floor and a size-derived estimate at a
// pessimistic throughput, so a slow multi-GiB image still has room while a
// stalled connection is guaranteed to hit a ceiling. compressedSizeBytes may be
// 0 when unknown; the floor then applies.
func nativeExportTimeout(compressedSizeBytes int64) time.Duration {
	if compressedSizeBytes <= 0 {
		return nativeExportWallClockTimeout
	}
	bySize := time.Duration(compressedSizeBytes/nativeExportFloorThroughputBytesPerSec) * time.Second
	if bySize < nativeExportWallClockTimeout {
		return nativeExportWallClockTimeout
	}
	return bySize
}

func defaultPlatform() v1.Platform {
	return v1.Platform{OS: "linux", Architecture: runtime.GOARCH}
}
