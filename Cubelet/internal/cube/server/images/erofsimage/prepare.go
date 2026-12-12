// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package erofsimage prepares the rootfs of a layered EROFS artifact on a
// node. It fetches the rootfs manifest through CubeMaster, downloads the
// blobs the node lacks, verifies them and stores them uncompressed, and
// reflinks them into one composite image that is mapped into the guest as a
// read-only erofs pmem device.
//
// Layout on the node (one filesystem, so that FICLONERANGE can share
// extents between the blobs and the images):
//
//	<image base>/.erofs-blobs/<sha256 hex>              one verified blob (0444)
//	<image base>/<id>/<id>.ext4                         the composite image
//	<image base>/<id>/<id>.ext4.rootfs.json             format record (pmem.RootfsRecord)
//	<image base>/<id>/<id>.ext4.rootfs.manifest.json    the manifest it was built from
//
// The composite keeps the historical <id>.ext4 name so every path helper and
// the artifact destroy path stay unchanged; its format comes from the record,
// cross-checked against the superblock (pmem.ImageFsType).
package erofsimage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// BlobDirName is the directory, inside an instance type's image base path,
// that holds the verified blobs of every EROFS artifact.
const BlobDirName = ".erofs-blobs"

// Defaults of a Preparer.
const (
	// DefaultConcurrency is how many objects of one artifact download at once.
	DefaultConcurrency = 4
	// DefaultRetryAttempts bounds the requests for one object when the store
	// throttles (429), fails (5xx) or the connection drops.
	DefaultRetryAttempts = 8
	// DefaultRetryBackoff is the first wait between attempts; it doubles up
	// to DefaultMaxRetryBackoff, with jitter.
	DefaultRetryBackoff    = time.Second
	DefaultMaxRetryBackoff = 30 * time.Second
	// DefaultIdleTimeout aborts a transfer whose body stops arriving.
	DefaultIdleTimeout = 30 * time.Second
)

// Request names the artifact to prepare and where its image goes.
type Request struct {
	// ManifestURL is CubeMaster's manifest address for the artifact. Object
	// URLs derive from it (rootfsmanifest.ObjectURL). When Token is set, a
	// token in its query is dropped so the token never appears in a URL.
	ManifestURL string
	// Token is the artifact download token. It is sent in
	// rootfsmanifest.DownloadTokenHeader to CubeMaster only, never to the
	// object store a redirect points at.
	Token string
	// ExpectedDigest, when set, is the manifest digest CubeMaster
	// distributed; a different manifest is refused.
	ExpectedDigest string
	// ImagePath is the composite image to produce.
	ImagePath string
	// InUse reports whether a sandbox maps ImagePath. An image without a
	// record (an interrupted compose or destroy) is only removed and rebuilt
	// when it is known to be unused; nil or an error keeps it.
	InUse func() (bool, error)
}

// Preparer prepares layered EROFS composite images. The zero value plus
// BlobDir is usable.
type Preparer struct {
	// BlobDir holds verified uncompressed blobs named by their sha256 hex. It
	// must be on the filesystem of the images.
	BlobDir string
	// Client sends requests to CubeMaster. Redirects are never followed with
	// it: an object redirect is fetched with DirectClient. nil means a client
	// with bounded connect and response-header times.
	Client *http.Client
	// DirectClient fetches the object store URL an object request was
	// redirected to. nil means a client with bounded connect and
	// response-header times.
	DirectClient *http.Client
	// Cloner places blobs in the composite image; nil means FICloneRange.
	Cloner Cloner
	// Concurrency bounds the object downloads of one artifact; 0 means
	// DefaultConcurrency.
	Concurrency int
	// RetryAttempts, RetryBackoff and MaxRetryBackoff shape the retries of
	// one object; 0 means the defaults.
	RetryAttempts   int
	RetryBackoff    time.Duration
	MaxRetryBackoff time.Duration
	// IdleTimeout aborts a response body that stops arriving; 0 means
	// DefaultIdleTimeout.
	IdleTimeout time.Duration
	// StallTimeout gives up on a prepare that makes no progress for this
	// long, whatever attempt its objects are on; 0 means EnvStallTimeout or
	// DefaultStallTimeout, less than 0 turns it off. See progressWatch.
	StallTimeout time.Duration
	// Reserve reserves disk space for the missing blobs before they are
	// downloaded; nil means ReserveDisk. The returned release runs when
	// Prepare returns.
	Reserve func(dir string, bytes int64) (release func(), err error)
	// Warnf receives reclaim warnings; nil writes them to the Cubelet log.
	Warnf func(format string, args ...any)
}

// Prepare makes req.ImagePath the composite image of the artifact's
// manifest. An image already recorded as built from the expected manifest is
// used as is; only the small record is read, never the image. An image
// recorded for any other manifest is refused with
// pmem.ErrRootfsManifestMismatch and left untouched, because sandboxes and
// snapshots taken on it require exactly those bytes. On failure no temporary
// file, partial blob or partial image is left behind; a retry reuses the
// blobs that were verified.
func (p *Preparer) Prepare(ctx context.Context, req Request) error {
	if strings.TrimSpace(req.ImagePath) == "" {
		return errors.New("EROFS rootfs: image path is empty")
	}
	if req.Token != "" {
		req.ManifestURL = withoutTokenQuery(req.ManifestURL)
	}
	if req.ExpectedDigest != "" {
		ready, err := imageReady(ctx, req.ImagePath, req.ExpectedDigest)
		if err != nil || ready {
			return err
		}
	}
	// Reclaim must not delete a blob between the check that it is present
	// and its clone into the image.
	unlock, err := lockBlobDir(ctx, p.BlobDir, false)
	if err != nil {
		return err
	}
	defer unlock()

	if err := removeHalfBuiltImage(ctx, req); err != nil {
		return err
	}
	// From here on, giving up is a matter of progress, not of attempts: a
	// create has a short budget and must fail early enough to be placed on
	// another node.
	netCtx, watch := p.watchProgress(ctx)
	defer watch.stop()
	m, digest, err := p.fetchManifest(netCtx, req, watch)
	if err != nil {
		return watch.explain(err)
	}
	exists, err := existingImageMatches(req.ImagePath, digest)
	if err != nil {
		return err
	}
	if exists {
		// Built from this manifest earlier; keep a copy for Reclaim.
		return writeManifest(req.ImagePath, m)
	}
	if err := os.MkdirAll(p.BlobDir, 0o755); err != nil {
		return fmt.Errorf("create EROFS blob dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(req.ImagePath), 0o755); err != nil {
		return err
	}
	removeStaleCompositions(ctx, req.ImagePath)
	missing, missingBytes := p.missingBlobs(m)
	reserve := p.Reserve
	if reserve == nil {
		reserve = ReserveDisk
	}
	// The composite shares the blobs' extents, so the new space is what the
	// missing blobs take.
	release, err := reserve(p.BlobDir, missingBytes)
	if err != nil {
		return err
	}
	defer release()
	if len(missing) > 0 {
		log.G(ctx).Infof("EROFS rootfs %s: downloading %d of %d blobs (%d bytes)",
			filepath.Base(req.ImagePath), len(missing), len(m.Extents()), missingBytes)
	}
	if err := p.downloadAll(netCtx, req, missing, watch); err != nil {
		return watch.explain(err)
	}
	watch.stop()
	return p.compose(m, digest, req.ImagePath)
}

// imageReady reports whether imagePath is in place and recorded as built
// from the manifest with this digest. An image recorded for a different
// manifest is an error. A missing copy of the manifest does not make the
// image unusable: it only tells Reclaim which blobs the image came from, and
// the image does not need its blobs. It is logged and the image is used
// without asking CubeMaster again.
func imageReady(ctx context.Context, imagePath, digest string) (bool, error) {
	if _, err := os.Stat(imagePath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	rec, ok, err := pmem.ReadRootfsRecord(imagePath)
	if err != nil || !ok {
		// No record: a half-built image, handled under the blob lock.
		return false, err
	}
	if rec.ManifestDigest != digest {
		return false, fmt.Errorf("%w: %s was built from manifest %s, want %s",
			pmem.ErrRootfsManifestMismatch, imagePath, rec.ManifestDigest, digest)
	}
	if !manifestKept(imagePath) {
		log.G(ctx).Warnf("EROFS rootfs %s: the kept manifest %s is missing; using the image, its blobs are no longer protected from reclaim",
			imagePath, ManifestPath(imagePath))
	}
	return true, nil
}

// removeHalfBuiltImage deletes an image that has no record, once it is known
// that no sandbox maps it. A normal compose writes the record before it
// renames the image into place, so only an interrupted compose or destroy
// leaves this state; without the cleanup the artifact could never be
// prepared on this node again.
func removeHalfBuiltImage(ctx context.Context, req Request) error {
	if _, err := os.Stat(req.ImagePath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, ok, err := pmem.ReadRootfsRecord(req.ImagePath); err != nil || ok {
		return err
	}
	if req.InUse == nil {
		return nil
	}
	used, err := req.InUse()
	if err != nil {
		return fmt.Errorf("check whether half-built rootfs image %s is in use: %w", req.ImagePath, err)
	}
	if used {
		return nil
	}
	log.G(ctx).Warnf("EROFS rootfs %s: removing an image that has no format record", req.ImagePath)
	if err := os.Remove(ManifestPath(req.ImagePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(req.ImagePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove half-built rootfs image %s: %w", req.ImagePath, err)
	}
	return nil
}

// existingImageMatches reports whether imagePath exists, and if it does,
// that it is recorded as built from the manifest with this digest. A record
// without an image is what a crash during compose leaves; the image is then
// rebuilt.
func existingImageMatches(imagePath, digest string) (bool, error) {
	if _, err := os.Stat(imagePath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, pmem.VerifyRootfsManifestDigest(imagePath, digest)
}

// missingBlobs lists the distinct blobs not yet in BlobDir and their total
// uncompressed size. A stored blob is trusted when its size matches: it was
// verified before it was renamed into place, and the composite is verified
// again after compose.
func (p *Preparer) missingBlobs(m *rootfsmanifest.Manifest) ([]rootfsmanifest.Blob, int64) {
	var missing []rootfsmanifest.Blob
	var total int64
	seen := map[string]bool{}
	for _, e := range m.Extents() {
		if seen[e.Blob.SHA256] {
			continue
		}
		seen[e.Blob.SHA256] = true
		if st, err := os.Stat(p.blobPath(e.Blob.SHA256)); err == nil && st.Mode().IsRegular() && st.Size() == e.Blob.Size {
			continue
		}
		missing = append(missing, e.Blob)
		total += e.Blob.Size
	}
	return missing, total
}

// blobPath is where the verified blob with this sha256 is stored.
func (p *Preparer) blobPath(sha string) string {
	return filepath.Join(p.BlobDir, strings.TrimPrefix(sha, "sha256:"))
}

// withoutTokenQuery drops the token from a manifest URL; the token travels in
// a header instead, out of every access log and error message.
func withoutTokenQuery(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	query := u.Query()
	if !query.Has("token") {
		return rawURL
	}
	query.Del("token")
	u.RawQuery = query.Encode()
	return u.String()
}
