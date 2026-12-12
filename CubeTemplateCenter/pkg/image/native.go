// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/archive"
	"github.com/containerd/containerd/archive/compression"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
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
)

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

	// Schedule concurrent downloads.
	for i, l := range layers {
		layerIdx := i
		layer := l

		eg.Go(func() error {
			select {
			case sem <- struct{}{}:
			case <-egCtx.Done():
				return egCtx.Err()
			}
			defer func() { <-sem }()

			// Resolve the layer's digest for the content-addressed cache. Layers
			// are shared across images, so caching by digest lets repeated builds
			// of related images skip the network entirely for shared blobs.
			digest, derr := layer.Digest()
			var cacheKey string
			if derr == nil {
				cacheKey = digest.String()
			}

			// Try the layer cache first: a hit means we copy from local disk
			// instead of downloading from the registry.
			var src io.ReadCloser
			fromCache := false
			if cache != nil && cacheKey != "" {
				if rc, _, err := cache.Get(egCtx, cacheKey); err == nil && rc != nil {
					src = rc
					fromCache = true
				}
			}

			if src == nil {
				// Cache miss (or cache disabled): open the network stream.
				rc, err := layer.Compressed()
				if err != nil {
					err = fmt.Errorf("failed to open compressed stream for layer %d: %w", layerIdx, err)
					fetches[layerIdx].err = err
					close(fetches[layerIdx].done)
					return err
				}
				src = rc
			}
			var closeOnce sync.Once
			closeSrc := func() { closeOnce.Do(func() { _ = src.Close() }) }
			defer closeSrc()

			// Bridge context to explicitly abort network read if context cancels early.
			stopWatch := context.AfterFunc(egCtx, closeSrc)
			defer stopWatch()

			f, err := os.CreateTemp(prefetchDir, fmt.Sprintf("layer-%03d-*.tar", layerIdx))
			if err != nil {
				err = fmt.Errorf("failed to create temp file for layer %d: %w", layerIdx, err)
				fetches[layerIdx].err = err
				close(fetches[layerIdx].done)
				return err
			}
			path := f.Name()

			buf := nativeCopyBufferPool.Get().([]byte)
			defer nativeCopyBufferPool.Put(buf)

			pr := &progressReader{
				Reader: src,
				onRead: func(n int) {
					atomic.AddInt64(&downloadedBytes, int64(n))
					reportProgress(false)
				},
			}

			// On a cache miss, tee the stream into the cache as we write the
			// prefetch file, so the next build of a related image hits the cache.
			// On a hit we skip re-caching (the blob is already there).
			var writers []io.Writer
			writers = append(writers, f)
			var cacheWriter *layerCacheTeeWriter
			if !fromCache && cache != nil && cacheKey != "" {
				cacheWriter = newLayerCacheTeeWriter(egCtx, cache, cacheKey)
				writers = append(writers, cacheWriter)
			}
			dest := io.MultiWriter(writers...)

			if _, err := io.CopyBuffer(dest, pr, buf); err != nil {
				_ = f.Close()
				if cacheWriter != nil {
					cacheWriter.Abort()
				}
				if ctxErr := egCtx.Err(); ctxErr != nil {
					err = fmt.Errorf("failed to download layer %d: %v (context canceled: %w)", layerIdx, err, ctxErr)
				} else {
					err = fmt.Errorf("failed to download layer %d: %w", layerIdx, err)
				}
				fetches[layerIdx].err = err
				close(fetches[layerIdx].done)
				return err
			}

			if err := f.Close(); err != nil {
				if cacheWriter != nil {
					cacheWriter.Abort()
				}
				err = fmt.Errorf("failed to close temp file for layer %d: %w", layerIdx, err)
				fetches[layerIdx].err = err
				close(fetches[layerIdx].done)
				return err
			}

			// Commit the cache entry (tmp -> final rename) now that the layer is
			// fully written. Failure only loses this caching opportunity.
			if cacheWriter != nil {
				if err := cacheWriter.Commit(); err != nil {
					log.G(egCtx).Warnf("layer cache commit %s fail (build continues): %v", cacheKey, err)
				}
			}

			atomic.AddInt32(&completedLayers, 1)
			reportProgress(true)

			fetches[layerIdx].path = path
			close(fetches[layerIdx].done)
			return nil
		})
	}

	// Step 2: Sequentially apply and immediately delete layers as they finish downloading.
	eg.Go(func() error {
		var br *bufio.Reader

		buildstep.Report(egCtx, StepApplyLayers, buildstep.UnitLayers, 0, int64(len(layers)))
		for i := 0; i < len(layers); i++ {
			select {
			case <-egCtx.Done():
				return egCtx.Err()
			case <-fetches[i].done:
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
				return fmt.Errorf("native export failed to decompress layer %d: %w", i, err)
			}
			// WithNoSameOwner,it squashes all uid/gid to the
			// unpacking user (root), breaking images with non-root-owned files.
			stripped := stripSelinuxXattrs(decompressed, f, decompressed)
			_, applyErr := archive.Apply(egCtx, destDir, stripped)
			// Close drains the whole chain deterministically (pipe → layer
			// file → join the filter goroutine → decompress stream) so an
			// early-exiting Apply cannot race the decoder's buffer. On the
			// success path the goroutine has already emitted the tar trailer,
			// so the join returns immediately and Close only releases the
			// file and decoder resources.
			_ = stripped.Close()
			_ = f.Close() // safe to double close, ensures FD is freed immediately

			if applyErr != nil {
				return fmt.Errorf("native export failed to apply layer %d to %q (Hint: this might require root privileges, CAP_MKNOD, or a destination filesystem that supports xattrs/capabilities): %w", i, destDir, applyErr)
			}

			// TODO: Cache layers securely per-tenant.
			// Delete temp file immediately to save disk space.
			_ = os.Remove(path)
			buildstep.Report(egCtx, StepApplyLayers, buildstep.UnitLayers, int64(i+1), int64(len(layers)))
		}
		return nil
	})

	return eg.Wait()
}

// stripSelinuxXattrs streams the layer tar through a pipe that removes
// security.selinux PAX records. Images built on SELinux-enabled hosts carry
// build-host security contexts that are invalid (EINVAL on setxattr) on the
// importing node; the guest manages its own security labels, so the build
// environment's selinux xattrs must not be applied.
//
// The returned stripResult owns the shutdown order: Close drains the
// pipeline deterministically (pipe → underlying file → join the filter
// goroutine → decompress stream) so that closing the decompress stream can
// never race the goroutine's in-flight read. The 1 MiB write buffer lets
// the goroutine read ahead of what archive.Apply consumed, so it may still
// be blocked reading the decompressor when Apply returns early (apply
// error, cancelled context): PipeReader.Close alone does not unblock that
// read, and closing the decoder underneath it would race the shared peek
// buffer. Consumers must call Close in every path.
func stripSelinuxXattrs(r io.Reader, f *os.File, dc io.Closer) *stripResult {
	res := &stripResult{done: make(chan struct{}), f: f, dc: dc}
	pr, pw := io.Pipe()
	res.r = pr
	go func() {
		defer close(res.done)
		defer pw.Close()
		// Buffer the pipe so the tar writer hands off ~1 MiB chunks instead
		// of io.Copy's 32 KiB default, matching the buffer size the rest of
		// this export path already uses.
		bw := bufio.NewWriterSize(pw, 1<<20)
		tr := tar.NewReader(r)
		tw := tar.NewWriter(bw)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			if hdr.PAXRecords != nil {
				for k := range hdr.PAXRecords {
					if k == "SCHILY.xattr.security.selinux" {
						delete(hdr.PAXRecords, k)
					}
				}
				if len(hdr.PAXRecords) == 0 {
					hdr.PAXRecords = nil
				}
			}
			if hdr.Xattrs != nil {
				delete(hdr.Xattrs, "security.selinux")
				if len(hdr.Xattrs) == 0 {
					hdr.Xattrs = nil
				}
			}
			if err := tw.WriteHeader(hdr); err != nil {
				pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(tw, tr); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		// Close (not Flush) so the two zero-block tar trailer is written;
		// Go's tar.Reader tolerates its absence, but other consumers may not.
		if err := tw.Close(); err != nil {
			pw.CloseWithError(err)
			return
		}
		if err := bw.Flush(); err != nil {
			pw.CloseWithError(err)
			return
		}
	}()
	return res
}

// stripResult is the reader archive.Apply consumes, paired with the
// resources the filter goroutine runs on.
type stripResult struct {
	r      *io.PipeReader
	done   chan struct{}
	f      *os.File
	dc     io.Closer
	closed bool
}

func (s *stripResult) Read(p []byte) (int, error) { return s.r.Read(p) }

// Close drains the pipeline in a deterministic order:
//
//  1. the pipe reader — unblocks the goroutine's pending pipe writes;
//  2. the underlying layer file — *os.File closes are concurrent-safe and
//     unblock a goroutine still stuck reading through the decompressor;
//  3. join the goroutine — nobody touches the decoder after this point;
//  4. the decompress stream — its readCloser mutates decoder state (and may
//     recycle its pooled peek buffer), so it must be closed last.
//
// Idempotent: a second call is a no-op, so a consumer that both defers and
// explicitly closes cannot double-close the decoder.
func (s *stripResult) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.r.Close()
	if s.f != nil {
		_ = s.f.Close()
	}
	<-s.done
	if s.dc != nil {
		return s.dc.Close()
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

func defaultPlatform() v1.Platform {
	return v1.Platform{OS: "linux", Architecture: runtime.GOARCH}
}
