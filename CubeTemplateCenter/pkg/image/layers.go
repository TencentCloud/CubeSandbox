// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/archive/compression"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

// ErrNoPerLayerAccess reports an image source that cannot be read layer by
// layer: the docker engine source only exposes the merged rootfs.
var ErrNoPerLayerAccess = errors.New("the image source cannot be read layer by layer")

// SupportsPerLayerAccess reports whether the image of source can be read one
// layer at a time, which a layered EROFS rootfs build needs. The native
// exporter reads each layer from the registry and the dockerless exporter
// from the OCI layout skopeo writes; the docker engine exporter cannot.
func SupportsPerLayerAccess(mode ExportMode) bool {
	return mode == ExportModeNative || mode == ExportModeDockerless
}

// SourceLayer is one layer of a prepared image, as the layered EROFS build
// consumes it: identified by its diffID and read as an uncompressed tar.
type SourceLayer struct {
	index    int
	diffID   string
	layer    v1.Layer
	cache    bool
	progress *layerPullProgress
}

// DiffID is the digest of the uncompressed layer tar ("sha256:<hex>").
func (l SourceLayer) DiffID() string { return l.diffID }

// LayeredImage is the image of a prepared source opened layer by layer.
// Close releases what opening it kept on disk.
type LayeredImage struct {
	// Layers are the image layers, bottom first.
	Layers  []SourceLayer
	cleanup func()
}

// Close removes what OpenLayeredImage kept on disk (the dockerless OCI
// layout). It is safe to call more than once.
func (i *LayeredImage) Close() {
	if i != nil && i.cleanup != nil {
		i.cleanup()
		i.cleanup = nil
	}
}

// OpenLayeredImage opens the image of source layer by layer, with the
// diff_ids of its config. Native sources read every layer from the registry
// (through the layer cache); dockerless sources first copy the image into an
// OCI layout under workDir with skopeo and read the layers from there,
// without unpacking them.
func OpenLayeredImage(ctx context.Context, source *PreparedSource, workDir string) (*LayeredImage, error) {
	if source == nil {
		return nil, errors.New("resolved source image is nil")
	}
	switch source.ExportMode {
	case ExportModeNative:
		img, err := nativeImageForSource(ctx, source)
		if err != nil {
			return nil, err
		}
		layers, err := imageLayers(img, true, newLayerPullProgress(source))
		if err != nil {
			return nil, err
		}
		return &LayeredImage{Layers: layers}, nil
	case ExportModeDockerless:
		return openDockerlessLayeredImage(ctx, source, workDir)
	default:
		return nil, fmt.Errorf("%w (export mode %s)", ErrNoPerLayerAccess, source.ExportMode.Name())
	}
}

// openDockerlessLayeredImage copies the image into an OCI layout with
// skopeo, exactly as the dockerless rootfs export does, and keeps the layout
// until the image is closed instead of unpacking it.
func openDockerlessLayeredImage(ctx context.Context, source *PreparedSource, workDir string) (*LayeredImage, error) {
	if err := ValidateImageRef(source.LocalRef); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(workDir, ".dockerless-layout-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	ociDir := filepath.Join(dir, "image")
	args := []string{"copy"}
	if source.SkopeoAuthFile != "" {
		args = append(args, "--authfile", source.SkopeoAuthFile)
	}
	args = append(args, skopeoDockerImageRef(source.LocalRef), "oci:"+ociLayoutImageRef(ociDir, source.LocalRef))
	if err := skopeoCopy(ctx, args, source.OnPullProgress, source.CompressedSizeBytes); err != nil {
		cleanup()
		return nil, fmt.Errorf("skopeo copy %s failed: %w", source.LocalRef, err)
	}
	img, err := ociLayoutImage(ociDir)
	if err != nil {
		cleanup()
		return nil, err
	}
	layers, err := imageLayers(img, false, nil)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &LayeredImage{Layers: layers, cleanup: cleanup}, nil
}

// ociLayoutImage returns the one image of the OCI layout at dir.
func ociLayoutImage(dir string) (v1.Image, error) {
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return nil, fmt.Errorf("read OCI layout %s: %w", dir, err)
	}
	manifest, err := idx.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("read OCI layout index %s: %w", dir, err)
	}
	if len(manifest.Manifests) != 1 {
		return nil, fmt.Errorf("OCI layout %s holds %d manifests, want exactly one image", dir, len(manifest.Manifests))
	}
	img, err := idx.Image(manifest.Manifests[0].Digest)
	if err != nil {
		return nil, fmt.Errorf("read image of OCI layout %s: %w", dir, err)
	}
	return img, nil
}

// imageLayers returns the layers of img, bottom first, with the diff_ids of
// its config.
func imageLayers(img v1.Image, cache bool, progress *layerPullProgress) ([]SourceLayer, error) {
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("list image layers: %w", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read image config: %w", err)
	}
	if len(cfg.RootFS.DiffIDs) != len(layers) {
		return nil, fmt.Errorf("image config lists %d diff_ids for %d layers", len(cfg.RootFS.DiffIDs), len(layers))
	}
	if len(layers) == 0 {
		return nil, errors.New("image has no layers")
	}
	if progress != nil {
		progress.totalLayers = len(layers)
	}
	out := make([]SourceLayer, len(layers))
	for i, l := range layers {
		out[i] = SourceLayer{index: i, diffID: cfg.RootFS.DiffIDs[i].String(), layer: l, cache: cache, progress: progress}
	}
	return out, nil
}

// Open streams the uncompressed layer tar. For a registry layer the
// compressed blob comes from the layer cache when present; otherwise it is
// downloaded and, once read to the end, added to the cache. The caller checks
// the stream against DiffID.
func (l SourceLayer) Open(ctx context.Context) (io.ReadCloser, error) {
	var cache *layerCache
	cacheKey := ""
	if l.cache {
		cache = getLayerCache(ctx)
		if digest, err := l.layer.Digest(); err == nil {
			cacheKey = digest.String()
		}
	}
	if cache != nil && cacheKey != "" {
		if rc, _, err := cache.Get(ctx, cacheKey); err == nil && rc != nil {
			return decompressLayer(rc, rc, func(complete bool) {
				if complete {
					l.progress.layerDone()
				}
			})
		}
	}
	compressed, err := l.layer.Compressed()
	if err != nil {
		return nil, fmt.Errorf("open layer %s: %w", l.diffID, err)
	}
	var src io.Reader = compressed
	if l.progress != nil {
		src = &progressReader{Reader: src, onRead: l.progress.read}
	}
	var tee *layerCacheTeeWriter
	if cache != nil && cacheKey != "" {
		tee = newLayerCacheTeeWriter(ctx, cache, cacheKey)
		src = io.TeeReader(src, tee)
	}
	return decompressLayer(src, compressed, func(complete bool) {
		if complete {
			l.progress.layerDone()
		}
		if tee == nil {
			return
		}
		if !complete {
			tee.Abort()
			return
		}
		if err := tee.Commit(); err != nil {
			log.G(ctx).Warnf("layer cache commit %s fail (build continues): %v", cacheKey, err)
		}
	})
}

// layerReader is an uncompressed layer stream. Closing it after reading to
// the end drains the compressed source, so a cache tee sees the whole blob.
type layerReader struct {
	io.ReadCloser
	src    io.Reader
	closer io.Closer
	eof    bool
	done   func(complete bool)
}

func decompressLayer(src io.Reader, closer io.Closer, done func(complete bool)) (io.ReadCloser, error) {
	dec, err := compression.DecompressStream(bufio.NewReaderSize(src, nativeCopyBufferSize))
	if err != nil {
		_ = closer.Close()
		if done != nil {
			done(false)
		}
		return nil, fmt.Errorf("decompress layer: %w", err)
	}
	return &layerReader{ReadCloser: dec, src: src, closer: closer, done: done}, nil
}

func (r *layerReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		r.eof = true
	}
	return n, err
}

func (r *layerReader) Close() error {
	complete := r.eof
	if complete {
		if _, err := io.Copy(io.Discard, r.src); err != nil {
			complete = false
		}
	}
	err := r.ReadCloser.Close()
	if cerr := r.closer.Close(); err == nil {
		err = cerr
	}
	if r.done != nil {
		r.done(complete)
	}
	return err
}

// layerPullProgress reports the registry download of the layers a layered
// build reads. Layers the build reuses from stored blobs are never
// downloaded, so the totals are upper bounds.
type layerPullProgress struct {
	onProgress  ProgressFunc
	totalBytes  int64
	totalLayers int

	downloaded atomic.Int64
	completed  atomic.Int32

	mu        sync.Mutex
	lastTime  time.Time
	lastBytes int64
}

func newLayerPullProgress(source *PreparedSource) *layerPullProgress {
	if source == nil || source.OnPullProgress == nil {
		return nil
	}
	return &layerPullProgress{onProgress: source.OnPullProgress, totalBytes: source.CompressedSizeBytes}
}

func (p *layerPullProgress) read(n int) {
	if p == nil {
		return
	}
	p.downloaded.Add(int64(n))
	p.report(false)
}

func (p *layerPullProgress) layerDone() {
	if p == nil {
		return
	}
	p.completed.Add(1)
	p.report(true)
}

func (p *layerPullProgress) report(force bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !force && !p.lastTime.IsZero() && now.Sub(p.lastTime) < 800*time.Millisecond {
		return
	}
	downloaded := p.downloaded.Load()
	completed := int(p.completed.Load())
	var speed int64
	if !p.lastTime.IsZero() {
		if dt := now.Sub(p.lastTime).Seconds(); dt > 0 {
			speed = int64(float64(downloaded-p.lastBytes) / dt)
		}
	}
	var percent float64
	if p.totalBytes > 0 {
		percent = clampPercent(float64(downloaded) / float64(p.totalBytes) * 100)
	} else if p.totalLayers > 0 {
		percent = clampPercent(float64(completed) / float64(p.totalLayers) * 100)
	}
	p.onProgress(PullProgress{
		TotalBytes:      p.totalBytes,
		DownloadedBytes: downloaded,
		TotalLayers:     p.totalLayers,
		CompletedLayers: completed,
		SpeedBPS:        speed,
		Percent:         percent,
	})
	p.lastTime, p.lastBytes = now, downloaded
}
