// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package ext4image

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

var pmemFileLocks = utils.NewResourceLocks()

func EnsurePmemFile(ctx context.Context, instanceType, imageRef string) error {
	if err := EnsurePmemRootfs(ctx, instanceType, imageRef); err != nil {
		return err
	}
	return ensureArtifactRuntimeFiles(ctx, instanceType, imageRef)
}

// EnsurePmemRootfs ensures the rootfs artifact exists locally. When this
// node cannot obtain a missing artifact (transfer error, 5xx, digest mismatch,
// disk full), the error carries ErrorCode_RootfsUnavailable (see
// IsRootfsUnavailable): another node may still succeed, so the scheduler
// should try one. A failure every node would hit (no source in the spec, the
// source answers 404 or 410) and a caller that gave up stay plain errors.
//
// A spec whose format annotation is erofs is prepared from its rootfs
// manifest (ensureEROFSRootfs) under the same image lock, and never through
// the ext4 download. A spec without annotations, such as a node distribution
// task, only accepts an image that is already in place.
func EnsurePmemRootfs(ctx context.Context, instanceType, imageRef string) error {
	if instanceType == "" || imageRef == "" {
		return fmt.Errorf("instanceType or imageRef is empty")
	}
	if err := pathutil.ValidateSafeID(instanceType); err != nil {
		return fmt.Errorf("invalid instanceType: %w", err)
	}
	if err := pathutil.ValidateSafeID(imageRef); err != nil {
		return fmt.Errorf("invalid imageRef: %w", err)
	}
	imagePath := pmem.GetRawImageFilePath(instanceType, imageRef)
	// CreateImage and node-distribution requests may legitimately reuse the
	// same artifact. Lock at this shared entry point so every writer of the
	// fixed .download path is serialized and waiters recheck the final file.
	unlock, err := pmemFileLocks.LockContext(ctx, imagePath)
	if err != nil {
		return err
	}
	defer unlock()

	spec := constants.GetImageSpec(ctx)
	if isEROFSRootfs(spec) {
		return ensureEROFSRootfs(ctx, instanceType, imagePath, spec)
	}
	exist, err := utils.FileExistAndValid(imagePath)
	if err != nil {
		log.G(ctx).Warnf("pmem file %s validation failed, try download: %v", imagePath, err)
	}
	if !exist {
		if spec == nil {
			return fmt.Errorf("pmem file %s not exist", imagePath)
		}
		if err := tryDownloadPmemFile(ctx, imagePath, spec); err != nil {
			if ctx.Err() != nil || artifactUnobtainable(err) {
				// The caller gave up, or no node can fetch this artifact:
				// neither says anything about this node.
				return fmt.Errorf("pmem file %s not exist and download failed: %v", imagePath, err)
			}
			return rootfsUnavailable("pmem file %s not exist and download failed: %v", imagePath, err)
		}
		exist, err = utils.FileExistAndValid(imagePath)
		if err != nil {
			return rootfsUnavailable("downloaded pmem file %s validation failed: %v", imagePath, err)
		}
		if !exist {
			return rootfsUnavailable("downloaded pmem file %s not exist", imagePath)
		}
	}
	return nil
}

// rootfsUnavailable reports a rootfs this node could not obtain. The message
// is unchanged from the plain error it replaces.
func rootfsUnavailable(format string, a ...any) error {
	return ret.Errorf(errorcode.ErrorCode_RootfsUnavailable, format, a...)
}

// IsRootfsUnavailable reports whether err, or any error it wraps, carries
// ErrorCode_RootfsUnavailable.
func IsRootfsUnavailable(err error) bool {
	var coded *ret.Error
	return errors.As(err, &coded) && coded.GRPCStatus().Code() == errorcode.ErrorCode_RootfsUnavailable
}

var (
	errNoSpecAnnotations = errors.New("image spec annotations are empty")
	errNoDownloadURL     = errors.New("artifact download url is empty")
)

// downloadStatusError is a non-success HTTP answer from an artifact source.
type downloadStatusError struct{ status int }

func (e *downloadStatusError) Error() string {
	return fmt.Sprintf("download status code %d", e.status)
}

// artifactUnobtainable reports a download failure every node would hit: the
// spec names no source, or the source says the object does not exist.
func artifactUnobtainable(err error) bool {
	if errors.Is(err, errNoSpecAnnotations) || errors.Is(err, errNoDownloadURL) {
		return true
	}
	var status *downloadStatusError
	return errors.As(err, &status) && (status.status == http.StatusNotFound || status.status == http.StatusGone)
}

// directDownloadIdleTimeout aborts a direct download whose body stops
// arriving, so the CubeMaster fallback still has CreateImage time left.
var directDownloadIdleTimeout = 30 * time.Second

// directDownloadClient bounds connect, response-header and body-idle time so
// an unreachable or stalled object store fails over to CubeMaster instead of
// hanging the CreateImage call. A transfer that keeps making progress is not
// time-limited.
var directDownloadClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.ResponseHeaderTimeout = 10 * time.Second
	return &http.Client{Transport: idleTimeoutTransport{base: t}}
}()

// idleTimeoutTransport cancels a request when one read of its response body
// waits longer than directDownloadIdleTimeout. Time spent between reads (disk
// writes, hashing a resumed prefix) does not count. Only that request is
// canceled, not the caller's context.
type idleTimeoutTransport struct{ base http.RoundTripper }

func (t idleTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	body := &idleTimeoutBody{ReadCloser: resp.Body, idle: directDownloadIdleTimeout, cancel: cancel}
	body.timer = time.AfterFunc(body.idle, func() {
		body.fired.Store(true)
		cancel()
	})
	body.timer.Stop()
	resp.Body = body
	return resp, nil
}

type idleTimeoutBody struct {
	io.ReadCloser
	idle   time.Duration
	timer  *time.Timer
	fired  atomic.Bool
	cancel context.CancelFunc
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	if err != nil && b.fired.Load() {
		err = fmt.Errorf("no data from object store for %s: %w", b.idle, err)
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error {
	b.timer.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

// DownloadPmemToPath downloads and verifies an ext4 rootfs artifact to dstPath
// using the direct object-store URL when present and falling back to CubeMaster.
func DownloadPmemToPath(ctx context.Context, dstPath string, spec *cubeimages.ImageSpec) error {
	return tryDownloadPmemFile(ctx, dstPath, spec)
}

func tryDownloadPmemFile(ctx context.Context, imagePath string, spec *cubeimages.ImageSpec) error {
	if spec == nil || spec.Annotations == nil {
		return errNoSpecAnnotations
	}
	downloadURL := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactURL])
	if downloadURL == "" {
		return errNoDownloadURL
	}
	downloadURL = rewriteDownloadHost(downloadURL, cubeMasterHTTPAddr())
	expectedSHA := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactSHA256])
	if err := os.MkdirAll(filepath.Dir(imagePath), 0o755); err != nil {
		return err
	}
	// Try the presigned object-store URL first. It needs no Cube token, and the
	// sha256 check is what makes bytes from it trustworthy. Any failure,
	// including a stalled body, falls back to CubeMaster once; a partial file
	// left behind is resumed there.
	if directURL := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactDirectURL]); directURL != "" && expectedSHA != "" {
		err := downloadArtifact(ctx, directDownloadClient, imagePath, directURL, "", expectedSHA, spec)
		if err == nil {
			log.G(ctx).Infof("downloaded rootfs artifact %s from object store", filepath.Base(imagePath))
			return nil
		}
		log.G(ctx).Warnf("object store download of %s failed, falling back to CubeMaster: %v", filepath.Base(imagePath), withoutURLQuery(err))
	}
	token := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactToken])
	if err := downloadArtifact(ctx, http.DefaultClient, imagePath, downloadURL, token, expectedSHA, spec); err != nil {
		return withoutURLQuery(err)
	}
	log.G(ctx).Infof("downloaded rootfs artifact %s from CubeMaster", filepath.Base(imagePath))
	return nil
}

// withoutURLQuery drops the query from a transport error's URL: it holds the
// presigned signature or the CubeMaster artifact token, and the error reaches
// logs and the replica status.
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

// downloadArtifact fetches one source into imagePath, resuming a partial
// <imagePath>.download when expectedSHA can validate the assembled file.
func downloadArtifact(ctx context.Context, client *http.Client, imagePath, downloadURL, token, expectedSHA string, spec *cubeimages.ImageSpec) error {
	tmpPath := imagePath + ".download"
	// imagePath is keyed by artifact ID, not by content: leftover bytes may
	// come from an older build and cannot be trusted without a digest to
	// check the assembled file against. Without one, discard and re-download.
	resumeFrom := int64(0)
	havePartial := false
	if st, err := os.Stat(tmpPath); err == nil && st.Size() > 0 && expectedSHA != "" {
		resumeFrom = st.Size()
		havePartial = true
	}
	resp, err := fetchArtifactResp(ctx, client, downloadURL, token, havePartial, resumeFrom)
	if err != nil {
		return err
	}

	restart := false
	verifyOnly := false
	appendMode := false
	switch {
	case havePartial && resp.StatusCode == http.StatusPartialContent:
		// A 206 body starts where Content-Range says, not where we asked:
		// a hop answering from a different offset would make the append
		// below produce partial||body.
		if cr, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && cr.start == resumeFrom {
			appendMode = true
		} else {
			restart = true
		}
	case havePartial && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// 416 only says resumeFrom is at/past EOF. That is "already
		// complete" only when the partial length equals the artifact
		// length: a stale partial from an older build also yields 416.
		var total int64
		ok := false
		if cr, crOK := parseContentRange(resp.Header.Get("Content-Range")); crOK && cr.total >= 0 {
			total, ok = cr.total, true
		}
		if !ok {
			total, ok = artifactSizeFromSpec(spec)
		}
		if ok && total == resumeFrom {
			verifyOnly = true
		} else {
			restart = true
		}
	case resp.StatusCode == http.StatusOK:
		// Full body: no partial, or the server ignored Range.
	default:
		resp.Body.Close()
		return &downloadStatusError{status: resp.StatusCode}
	}
	if restart {
		// The answer is not a suffix of the partial we hold. Re-fetch
		// without Range in the same call so the caller sees no failure.
		resp.Body.Close()
		_ = os.Remove(tmpPath)
		resp, err = fetchArtifactResp(ctx, client, downloadURL, token, false, 0)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return &downloadStatusError{status: resp.StatusCode}
		}
	}
	defer resp.Body.Close()

	hasher := sha256.New()
	if !verifyOnly {
		// Not O_APPEND: it would defeat sparseCopy's relative zero-run
		// seeks and materialise every hole.
		flag := os.O_WRONLY | os.O_CREATE
		if !appendMode {
			// Full-body path: discard any stale partial first.
			flag |= os.O_TRUNC
		}
		// The streaming hash state cannot span the resume boundary, so feed
		// the prefix first and let the streamed suffix continue from it --
		// the digest then covers the whole artifact.
		if appendMode {
			pf, err := os.Open(tmpPath) // NOCC:Path Traversal()
			if err != nil {
				return err
			}
			_, err = io.Copy(hasher, pf)
			_ = pf.Close()
			if err != nil {
				return err
			}
		}
		f, err := os.OpenFile(tmpPath, flag, 0o666) // NOCC:Path Traversal()
		if err != nil {
			return err
		}
		startOffset := int64(0)
		if appendMode {
			startOffset = resumeFrom
		}
		const sparseBufSize = 1024 * 1024 // 1 MiB
		// Hash only when there is a digest to compare against; otherwise
		// the streaming pass would be pure CPU.
		var copyHasher hash.Hash
		if expectedSHA != "" {
			copyHasher = hasher
		}
		if _, err := sparseCopy(f, copyHasher, resp.Body, sparseBufSize, startOffset); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	if verifyOnly && expectedSHA != "" {
		// Nothing was transferred, so the digest can only come from disk.
		pf, err := os.Open(tmpPath) // NOCC:Path Traversal()
		if err != nil {
			return err
		}
		hasher.Reset()
		_, err = io.Copy(hasher, pf)
		_ = pf.Close()
		if err != nil {
			return err
		}
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA != "" {
		if !strings.EqualFold(gotSHA, expectedSHA) {
			// A corrupt partial has no salvage value; drop it so the next
			// attempt starts clean.
			_ = os.Remove(tmpPath)
			return fmt.Errorf("artifact sha256 mismatch, got %s want %s", gotSHA, expectedSHA)
		}
	}
	if err := os.Rename(tmpPath, imagePath); err != nil {
		return err
	}
	return nil
}

// countLeadingZeros returns the number of leading zero bytes in buf.
func countLeadingZeros(buf []byte) int {
	i := 0
	for i+8 <= len(buf) {
		if binary.LittleEndian.Uint64(buf[i:]) != 0 {
			break
		}
		i += 8
	}
	for i < len(buf) && buf[i] == 0 {
		i++
	}
	return i
}

// countTrailingZeros returns the number of trailing zero bytes in buf.
func countTrailingZeros(buf []byte) int {
	end := len(buf)
	for end >= 8 {
		if binary.LittleEndian.Uint64(buf[end-8:]) != 0 {
			break
		}
		end -= 8
	}
	for end > 0 && buf[end-1] == 0 {
		end--
	}
	return len(buf) - end
}

const sparseHoleThreshold = int64(1024 * 1024)

// sparseFile is the subset of *os.File used by sparseCopy.
type sparseFile interface {
	io.Writer
	io.Seeker
	Truncate(size int64) error
}

// sparseCopy copies from src to dst while leaving zero runs of at least 1 MiB
// sparse. Zero runs may start at any offset and may cross read-buffer boundaries.
// It simultaneously feeds all read bytes into hasher (if non-nil) to
// preserve hash integrity. startOffset positions the write; dst.Truncate is
// called at the end so the file's apparent size matches startOffset plus
// the total bytes read from src.
func sparseCopy(dst sparseFile, hasher hash.Hash, src io.Reader, bufSize int, startOffset int64) (totalBytes int64, err error) {
	if bufSize <= 0 {
		bufSize = 1024 * 1024
	}
	if startOffset > 0 {
		if _, err := dst.Seek(startOffset, io.SeekStart); err != nil {
			return 0, err
		}
	}
	buf := make([]byte, bufSize)
	// Coalesce short network reads and boundary zero flushes into bufSize writes
	// so dst receives fewer write syscalls. The buffer must be flushed before
	// any direct operation on dst (Seek, Truncate).
	writer := bufio.NewWriterSize(dst, bufSize)
	// Flush on the error paths too: the caller resumes from the partial's
	// length, so dropping buffered bytes would re-fetch the whole artifact.
	defer func() {
		if err != nil {
			_ = writer.Flush()
		}
	}()
	zeroBuf := make([]byte, min(bufSize, int(sparseHoleThreshold)))
	var pendingZeros int64

	flushZeros := func() error {
		if pendingZeros == 0 {
			return nil
		}
		if pendingZeros >= sparseHoleThreshold {
			if err := writer.Flush(); err != nil {
				return err
			}
			_, err := dst.Seek(pendingZeros, io.SeekCurrent)
			pendingZeros = 0
			return err
		}
		remaining := pendingZeros
		for remaining > 0 {
			n := min(int64(len(zeroBuf)), remaining)
			if _, err := writer.Write(zeroBuf[:n]); err != nil {
				return err
			}
			remaining -= n
		}
		pendingZeros = 0
		return nil
	}

	// Process each read in blocks of at most sparseHoleThreshold bytes.
	// A non-zero block of length <= sparseHoleThreshold cannot contain an
	// interior zero run of length >= sparseHoleThreshold: only its leading
	// zeros (extending pendingZeros) and trailing zeros (starting a new run)
	// can participate in a sparse hole, so the middle is written verbatim
	// without splitting on every 0x00 byte.
	const maxBlockSize = int(sparseHoleThreshold)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if hasher != nil {
				if _, err := hasher.Write(chunk); err != nil {
					return totalBytes, err
				}
			}
			for len(chunk) > 0 {
				block := chunk[:min(len(chunk), maxBlockSize)]
				chunk = chunk[len(block):]

				lead := countLeadingZeros(block)
				if lead == len(block) {
					pendingZeros += int64(len(block))
					continue
				}
				start := 0
				if pendingZeros > 0 {
					pendingZeros += int64(lead)
					if err := flushZeros(); err != nil {
						return totalBytes, err
					}
					start = lead
				}
				trail := countTrailingZeros(block)
				if _, err := writer.Write(block[start : len(block)-trail]); err != nil {
					return totalBytes, err
				}
				pendingZeros = int64(trail)
			}
			totalBytes += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return totalBytes, readErr
		}
	}
	if err := flushZeros(); err != nil {
		return totalBytes, err
	}
	if err := writer.Flush(); err != nil {
		return totalBytes, err
	}
	if err := dst.Truncate(startOffset + totalBytes); err != nil {
		return totalBytes, err
	}
	return totalBytes, nil
}

func fetchArtifactResp(ctx context.Context, client *http.Client, downloadURL, token string, withRange bool, resumeFrom int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	if withRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeFrom))
	}
	if token != "" {
		req.Header.Set("X-Cube-Artifact-Token", token)
	}
	return client.Do(req)
}

// contentRange is a parsed Content-Range header value. start and end are -1
// for the unsatisfied form ("bytes */<total>"); total is -1 when the server
// sent "*" instead of a length.
type contentRange struct {
	start int64
	end   int64
	total int64
}

// parseContentRange parses "bytes <start>-<end>/<total>" and the
// unsatisfied "bytes */<total>". Being strict is deliberate: an
// unparseable range must restart the download rather than seed the partial.
func parseContentRange(v string) (contentRange, bool) {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(v)), "bytes ")
	if !ok {
		return contentRange{}, false
	}
	rangePart, totalPart, ok := strings.Cut(rest, "/")
	if !ok {
		return contentRange{}, false
	}
	cr := contentRange{start: -1, end: -1, total: -1}
	if totalPart != "*" {
		n, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || n < 0 {
			return contentRange{}, false
		}
		cr.total = n
	}
	if rangePart == "*" {
		if cr.total < 0 {
			return contentRange{}, false
		}
		return cr, true
	}
	startPart, endPart, ok := strings.Cut(rangePart, "-")
	if !ok {
		return contentRange{}, false
	}
	start, err := strconv.ParseInt(startPart, 10, 64)
	if err != nil || start < 0 {
		return contentRange{}, false
	}
	end, err := strconv.ParseInt(endPart, 10, 64)
	if err != nil || end < start {
		return contentRange{}, false
	}
	if cr.total >= 0 && end >= cr.total {
		return contentRange{}, false
	}
	cr.start, cr.end = start, end
	return cr, true
}

func artifactSizeFromSpec(spec *cubeimages.ImageSpec) (int64, bool) {
	v := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactSizeBytes])
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// RefreshArtifactRuntimeFiles rewrites runtime companion files from the current shared sources.
func RefreshArtifactRuntimeFiles(ctx context.Context, instanceType, imageRef string) error {
	return refreshKernelFile(ctx, instanceType, imageRef)
}

func validateArtifactRuntimeFilesPresent(ctx context.Context, instanceType, imageRef string) error {
	return ensureKernelFilePresent(ctx, instanceType, imageRef)
}

func ensureArtifactRuntimeFiles(ctx context.Context, instanceType, imageRef string) error {
	if err := ensureKernelFilePresent(ctx, instanceType, imageRef); err != nil {
		log.G(ctx).Warnf("artifact kernel file validation failed, refreshing from shared kernel: %v", err)
		if refreshErr := refreshKernelFile(ctx, instanceType, imageRef); refreshErr != nil {
			return fmt.Errorf("refresh artifact kernel file failed: %w", refreshErr)
		}
	}
	return nil
}

func ensureKernelFilePresent(ctx context.Context, instanceType, imageRef string) error {
	return pmem.EnsureKernelFilePresent(ctx, pmem.GetSharedKernelFilePath(), pmem.GetRawKernelFilePath(instanceType, imageRef))
}

func refreshKernelFile(ctx context.Context, instanceType, imageRef string) error {
	return pmem.RefreshKernelFile(ctx, pmem.GetSharedKernelFilePath(), pmem.GetRawKernelFilePath(instanceType, imageRef))
}

// isS3PresignedURL reports whether rawURL is an S3/MinIO presigned URL
// (AWS SigV4), identified by its X-Amz-Signature query parameter. TC's
// s3store.PresignedGetURL always signs with SigV4, so this covers every
// S3-backed artifact URL CubeMaster can hand out.
func isS3PresignedURL(u *url.URL) bool {
	return u.Query().Has("X-Amz-Signature")
}

// cubeMasterHTTPAddr returns the locally configured CubeMaster HTTP address
// used to rewrite CubeMaster's own download route, or "" when unset/unset up
// (rewriteDownloadHost then leaves the URL untouched).
func cubeMasterHTTPAddr() string {
	cfg := config.GetConfig()
	if cfg == nil || cfg.MetaServerConfig == nil {
		return ""
	}
	return strings.TrimSpace(cfg.MetaServerConfig.CubeMasterHTTPAddr)
}

// rewriteDownloadHost swaps rawURL's host for endpoint (the locally
// configured CubeMaster HTTP address). This exists because the artifact
// row's MasterNodeIP (used to build CubeMaster's own /cube/template/...
// download route) may not be reachable from every cubelet's network, while
// the cubelet-local cubemaster_http_addr config always is.
//
// S3/MinIO presigned URLs (artifact.ArtifactURL, set when TC uploads the
// artifact to S3) must be passed through unchanged: the signature is only
// valid for the original host, and CubeMaster has no route matching the S3
// object path/query anyway -- rewriting the host here used to silently turn
// a valid presigned URL into a 404 (Error: "download status code 404").
func rewriteDownloadHost(rawURL, endpoint string) string {
	if endpoint == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if isS3PresignedURL(u) {
		return rawURL
	}
	u.Host = endpoint
	return u.String()
}
