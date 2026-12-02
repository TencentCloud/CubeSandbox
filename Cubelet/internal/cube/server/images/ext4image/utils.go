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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/pkgs/artifactsource"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

var pmemFileLocks = utils.NewResourceLocks()

func EnsurePmemFile(ctx context.Context, instanceType, imageRef string) error {
	if err := EnsurePmemRootfs(ctx, instanceType, imageRef); err != nil {
		return err
	}
	return ensureArtifactRuntimeFiles(ctx, instanceType, imageRef)
}

// EnsurePmemRootfs ensures the ext4 rootfs artifact exists locally.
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

	exist, err := utils.FileExistAndValid(imagePath)
	if err != nil {
		log.G(ctx).Warnf("pmem file %s validation failed, try download: %v", imagePath, err)
	}
	if !exist {
		spec := constants.GetImageSpec(ctx)
		if spec == nil {
			return fmt.Errorf("pmem file %s not exist", imagePath)
		}
		if err := tryDownloadPmemFile(ctx, imagePath, spec); err != nil {
			return fmt.Errorf("pmem file %s not exist and download failed: %v", imagePath, err)
		}
		exist, err = utils.FileExistAndValid(imagePath)
		if err != nil {
			return fmt.Errorf("downloaded pmem file %s validation failed: %v", imagePath, err)
		}
		if !exist {
			return fmt.Errorf("downloaded pmem file %s not exist", imagePath)
		}
	}
	return nil
}

// artifactDownloadAttempt is one fully resolved download source. Resolving up
// front keeps the URL, source kind and credential consistent for the whole
// attempt, so a fallback cannot accidentally send one source's credential to
// another endpoint.
type artifactDownloadAttempt struct {
	url    string
	source artifactsource.Source
	token  string
}

// artifactSourceError marks a failure attributable to the endpoint that was
// asked for the artifact -- unreachable, unauthorized, absent or failing --
// rather than to the artifact's bytes or to local disk. Only these make
// another source worth trying.
type artifactSourceError struct{ err error }

func (e *artifactSourceError) Error() string { return e.err.Error() }
func (e *artifactSourceError) Unwrap() error { return e.err }

func artifactSourceFailure(format string, args ...any) error {
	return &artifactSourceError{err: fmt.Errorf(format, args...)}
}

// artifactStatusIsSourceFailure reports whether a response status means "this
// source cannot serve the artifact" -- a missing object or route (including a
// CubeMaster that predates the direct route), a rejected or expired
// capability, throttling, or a server-side error. A different source may still
// hold the same artifact, so these are retried elsewhere. Other 4xx codes
// indicate a malformed request, which every source would reject the same way.
func artifactStatusIsSourceFailure(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return status >= http.StatusInternalServerError
}

// resolveArtifactDownloadAttempts orders the sources to try for this artifact.
//
// A usable direct source comes first, with the stable CubeMaster URL kept as a
// fallback. That fallback is the only way a node whose egress to S3/TC is
// blocked, or whose capability has expired, can still pull an artifact without
// rolling the whole deployment back.
func resolveArtifactDownloadAttempts(ctx context.Context, spec *cubeimages.ImageSpec,
	expectedSHA string, expectedSize int64) ([]artifactDownloadAttempt, error) {
	legacyURL := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactURL])
	directURL := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactDirectURL])

	var attempts []artifactDownloadAttempt
	if directURL != "" {
		source := artifactsource.Source(strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactSource]))
		if !source.Valid() || source == artifactsource.Legacy {
			return nil, fmt.Errorf("direct artifact source %q is missing or unsupported", source)
		}
		token := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactDirectToken])
		expiresAt, expiryErr := strconv.ParseInt(
			strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactExpiresAt]), 10, 64)
		if source.RequiresIntegrityCheck() {
			if expectedSHA == "" || expectedSize <= 0 || expiryErr != nil || expiresAt <= 0 {
				return nil, fmt.Errorf("direct artifact source requires sha256, positive size, and expires_at annotations")
			}
			if source.RequiresToken() && token == "" {
				return nil, fmt.Errorf("direct HTTP artifact source requires a short-lived token")
			}
		}
		// Check expiry here rather than letting the endpoint reject the
		// request: a spent capability otherwise surfaces as an opaque 403, or
		// as a size mismatch once an error page is counted as artifact bytes.
		if expiresAt > 0 && time.Now().Unix() >= expiresAt {
			if legacyURL == "" {
				return nil, fmt.Errorf("direct artifact capability for source %q expired at %d and no fallback download url is available", source, expiresAt)
			}
			log.G(ctx).Warnf("direct artifact capability for source %s expired at %d; using the stable CubeMaster url instead", source, expiresAt)
		} else {
			attempts = append(attempts, artifactDownloadAttempt{url: directURL, source: source, token: token})
		}
	}
	if legacyURL != "" {
		// The artifact row's MasterNodeIP is not reachable from every node,
		// while the node-local cubemaster_http_addr always is.
		attempts = append(attempts, artifactDownloadAttempt{
			url:    rewriteDownloadHost(legacyURL, cubeMasterHTTPAddr()),
			source: artifactsource.Legacy,
			token:  strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactToken]),
		})
	}
	if len(attempts) == 0 {
		return nil, fmt.Errorf("artifact download url is empty")
	}
	return attempts, nil
}

func tryDownloadPmemFile(ctx context.Context, imagePath string, spec *cubeimages.ImageSpec) error {
	if spec == nil || spec.Annotations == nil {
		return fmt.Errorf("image spec annotations are empty")
	}
	expectedSHA := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactSHA256])
	var expectedSize int64
	if expectedSizeRaw := strings.TrimSpace(spec.Annotations[constants.MasterAnnotationRootfsArtifactSizeBytes]); expectedSizeRaw != "" {
		parsed, err := strconv.ParseInt(expectedSizeRaw, 10, 64)
		if err != nil || parsed <= 0 {
			return fmt.Errorf("invalid artifact size annotation %q", expectedSizeRaw)
		}
		expectedSize = parsed
	}
	attempts, err := resolveArtifactDownloadAttempts(ctx, spec, expectedSHA, expectedSize)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(imagePath), 0o755); err != nil {
		return err
	}

	var lastErr error
	for i, attempt := range attempts {
		startedAt := time.Now()
		err := downloadArtifactFromSource(ctx, imagePath, attempt, expectedSHA, expectedSize)
		if err == nil {
			// The source actually used is otherwise unobservable: it is chosen
			// by CubeMaster, carried in annotations, and a silent fallback to
			// the legacy URL looks exactly like a successful direct download.
			// Without this line a direct-vs-proxy measurement cannot attribute
			// its own numbers, and "direct is no faster" is indistinguishable
			// from "direct was never used".
			elapsed := time.Since(startedAt)
			var rate string
			if expectedSize > 0 && elapsed > 0 {
				rate = fmt.Sprintf(", %.1f MiB/s",
					float64(expectedSize)/(1024*1024)/elapsed.Seconds())
			}
			log.G(ctx).Infof("artifact downloaded from source %s in %s (%d bytes%s)",
				attempt.source, elapsed.Truncate(time.Millisecond), expectedSize, rate)
			return nil
		}
		lastErr = err
		// Only an endpoint-attributable failure is retried, and only against a
		// source we have not tried yet. A wrong digest or size means the bytes
		// were served but do not match the artifact, so another source would
		// not help and retrying would mask the corruption.
		var sourceErr *artifactSourceError
		if i+1 < len(attempts) && errors.As(err, &sourceErr) {
			log.G(ctx).Warnf("artifact download from source %s failed (%v); retrying with source %s",
				attempt.source, err, attempts[i+1].source)
			continue
		}
		return err
	}
	return lastErr
}

func downloadArtifactFromSource(ctx context.Context, imagePath string, attempt artifactDownloadAttempt,
	expectedSHA string, expectedSize int64) error {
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
	resp, err := fetchArtifactResp(ctx, attempt, havePartial, resumeFrom)
	if err != nil {
		// Unreachable endpoint, DNS or TLS failure: the artifact may still be
		// available elsewhere.
		return artifactSourceFailure("fetch artifact from source %s: %w", attempt.source, err)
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
		if !ok && expectedSize > 0 {
			total, ok = expectedSize, true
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
		if artifactStatusIsSourceFailure(resp.StatusCode) {
			return artifactSourceFailure("source %s returned download status code %d", attempt.source, resp.StatusCode)
		}
		return fmt.Errorf("download status code %d", resp.StatusCode)
	}
	if restart {
		// The answer is not a suffix of the partial we hold. Re-fetch
		// without Range in the same call so the caller sees no failure.
		resp.Body.Close()
		_ = os.Remove(tmpPath)
		resp, err = fetchArtifactResp(ctx, attempt, false, 0)
		if err != nil {
			return artifactSourceFailure("refetch artifact from source %s: %w", attempt.source, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			if artifactStatusIsSourceFailure(resp.StatusCode) {
				return artifactSourceFailure("source %s returned download status code %d", attempt.source, resp.StatusCode)
			}
			return fmt.Errorf("download status code %d", resp.StatusCode)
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
	if expectedSize > 0 {
		st, err := os.Stat(tmpPath)
		if err != nil {
			return err
		}
		if st.Size() != expectedSize {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("artifact size mismatch, got %d want %d", st.Size(), expectedSize)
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

func fetchArtifactResp(ctx context.Context, attempt artifactDownloadAttempt, withRange bool, resumeFrom int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, attempt.url, nil)
	if err != nil {
		return nil, err
	}
	if withRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeFrom))
	}
	// Send a credential only to a source that authenticates with one. An S3
	// presigned URL carries its own authorization, so forwarding a Cube token
	// there would hand a Cube credential to the object store.
	if attempt.token != "" && (attempt.source == artifactsource.Legacy || attempt.source.RequiresToken()) {
		req.Header.Set("X-Cube-Artifact-Token", attempt.token)
	}
	client := *http.DefaultClient
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many artifact download redirects")
		}
		next.Header.Del("X-Cube-Artifact-Token")
		return nil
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
