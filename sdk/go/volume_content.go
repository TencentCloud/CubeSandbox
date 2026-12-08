// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	posixpath "path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// volumeStreamIdleTimeout matches e2b's idle read timeout for streamed
	// volume downloads; it resets on every Read that produces bytes.
	volumeStreamIdleTimeout = 60 * time.Second
	maxVolumeListDepth      = 3
	maxVolumeListKeys       = 10000
	// Stops a store that keeps returning empty truncated pages; the s3 plugin
	// lists 1000 keys per page, so maxVolumeListKeys needs 10.
	maxVolumeListPages = 20
)

var volumeEpoch = time.Unix(0, 0).UTC()

// VolumeFileType identifies the kind of entry inside a volume (e2b VolumeFileType).
type VolumeFileType string

const (
	VolumeFileTypeDirectory VolumeFileType = "directory"
	VolumeFileTypeFile      VolumeFileType = "file"
	VolumeFileTypeSymlink   VolumeFileType = "symlink"
	VolumeFileTypeUnknown   VolumeFileType = "unknown"
)

// VolumeEntryStat describes a file or directory inside a volume (e2b VolumeEntryStat).
//
// An object store keeps no POSIX mode, owner, or access time for a key; s3fs
// records them as x-amz-meta-* headers on keys written through a sandbox mount,
// and ListObjectsV2 returns none of them. Defaulted contains the name of every
// field filled with a default instead of a stored value: mode 0640 for a file
// and 0750 for a directory, uid and gid 0, atime and ctime equal to mtime, and
// the Unix epoch as the mtime of a directory that exists only as a key prefix.
type VolumeEntryStat struct {
	Name      string
	Type      VolumeFileType
	Path      string
	Size      int64
	Mode      int
	UID       int
	GID       int
	Atime     time.Time
	Mtime     time.Time
	Ctime     time.Time
	Target    string
	Defaulted map[string]bool
}

// VolumeListOptions configures Volume.List.
type VolumeListOptions struct {
	// Depth controls directory recursion (1-3). Zero defaults to 1.
	Depth int
}

// Volume is a handle to a CubeSandbox persistent volume for reading content
// directly from the object store without starting a sandbox.
type Volume struct {
	VolumeInfo
	client *Client
}

// String masks Token so credentials never leak into logs or error output.
func (v Volume) String() string {
	return strings.Replace(v.VolumeInfo.String(), "VolumeInfo", "Volume", 1)
}

// GoString masks Token for %#v formatting as well.
func (v Volume) GoString() string { return v.String() }

// Volume returns a handle bound to this client for volumeID without making a
// network call. Use ConnectVolume to verify the volume exists first.
func (c *Client) Volume(volumeID string) *Volume {
	return &Volume{VolumeInfo: VolumeInfo{VolumeID: volumeID, Name: volumeID}, client: c}
}

// ConnectVolume fetches volumeID via GET /volumes/{volumeID} and returns a
// Volume handle bound to this client (e2b Volume.connect).
func (c *Client) ConnectVolume(ctx context.Context, volumeID string) (*Volume, error) {
	info, err := c.GetVolume(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	return &Volume{VolumeInfo: *info, client: c}, nil
}

type volumeContentRequest struct {
	Op           string `json:"op"`
	Path         string `json:"path"`
	Recursive    bool   `json:"recursive,omitempty"`
	Continuation string `json:"continuation,omitempty"`
}

type volumeContentURLs struct {
	URLs      map[string]string `json:"urls"`
	Prefix    string            `json:"prefix"`
	ExpiresAt int64             `json:"expiresAt"`
}

type s3ListResult struct {
	IsTruncated           string `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

func volumeErr(statusCode int, msg string) *APIError {
	return &APIError{StatusCode: statusCode, Message: msg, Kind: apiErrorKindVolume}
}

func (v *Volume) sign(ctx context.Context, req volumeContentRequest) (*volumeContentURLs, error) {
	if v == nil || v.client == nil {
		return nil, errors.New("volume is not attached to a client")
	}
	if err := validateVolumeID(v.VolumeID); err != nil {
		return nil, err
	}
	httpReq, err := v.client.newRequest(ctx, http.MethodPost, "/volumes/"+url.PathEscape(v.VolumeID)+"/content-url", req)
	if err != nil {
		return nil, err
	}
	resp, err := v.client.controlHTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var signed volumeContentURLs
		if err := json.NewDecoder(resp.Body).Decode(&signed); err != nil {
			return nil, volumeErr(resp.StatusCode, fmt.Sprintf("decode content-url response: %v", err))
		}
		return &signed, nil
	}

	msg := strings.TrimSpace(readErrorMessage(resp))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("Volume %s not found", v.VolumeID), Kind: apiErrorKindContentVolumeNotFound}
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, &APIError{StatusCode: resp.StatusCode, Message: msg, Kind: apiErrorKindAuthentication}
	default:
		return nil, volumeErr(resp.StatusCode, msg)
	}
}

// fetchStore sends one presigned request directly to the object store without
// CubeAPI auth headers and without leaking the signed URL on transport errors.
func (v *Volume) fetchStore(ctx context.Context, httpClient *http.Client, method, rawURL, path string, missingOK bool) (*http.Response, error) {
	if rawURL == "" {
		return nil, volumeErr(0, "control plane returned no presigned URL")
	}
	host := urlHost(rawURL)
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, volumeErr(0, fmt.Sprintf("invalid presigned URL for host %s", host))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, volumeErr(0, fmt.Sprintf("cannot reach the object store at %s: %s", host, sanitizeStoreErr(err)))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}

	code := resp.StatusCode
	msg := fmt.Sprintf("HTTP %d", code)
	if method != http.MethodHead {
		msg = parseStoreError(resp)
	}
	resp.Body.Close()

	switch code {
	case http.StatusNotFound:
		if missingOK {
			return nil, nil
		}
		return nil, &APIError{StatusCode: code, Message: fmt.Sprintf("Path %s not found", path), Kind: apiErrorKindVolumePathNotFound}
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, &APIError{StatusCode: code, Message: "object store rejected the request: " + msg, Kind: apiErrorKindAuthentication}
	default:
		return nil, volumeErr(code, "object store error: "+msg)
	}
}

func (v *Volume) fetchBytes(ctx context.Context, rawURL, path string) ([]byte, error) {
	resp, err := v.fetchStore(ctx, v.client.controlHTTP, http.MethodGet, rawURL, path, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, volumeStreamReadError(path, urlHost(rawURL), err)
	}
	return data, nil
}

// ReadFile reads a file from the volume as UTF-8 text, replacing invalid UTF-8
// byte sequences with U+FFFD (matching Python read_file(..., format="text")).
func (v *Volume) ReadFile(ctx context.Context, path string) (string, error) {
	data, err := v.ReadFileBytes(ctx, path)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), nil
}

// ReadFileBytes reads a file from the volume as raw bytes.
func (v *Volume) ReadFileBytes(ctx context.Context, path string) ([]byte, error) {
	signed, err := v.sign(ctx, volumeContentRequest{Op: "read", Path: path})
	if err != nil {
		return nil, err
	}
	return v.fetchBytes(ctx, signed.URLs["file"], path)
}

// ReadFileStream opens a streaming download of path directly from the object
// store. The caller must Close the returned reader. When ctx has no deadline,
// reads are bounded by a 60-second idle timeout that resets on every Read.
func (v *Volume) ReadFileStream(ctx context.Context, path string) (io.ReadCloser, error) {
	signed, err := v.sign(ctx, volumeContentRequest{Op: "read", Path: path})
	if err != nil {
		return nil, err
	}
	rawURL := signed.URLs["file"]
	httpClient := *v.client.controlHTTP
	httpClient.Timeout = 0

	streamCtx, cancel := context.WithCancel(ctx)
	var timer *time.Timer
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timer = time.AfterFunc(volumeStreamIdleTimeout, cancel)
	}
	resp, err := v.fetchStore(streamCtx, &httpClient, http.MethodGet, rawURL, path, false)
	if err != nil {
		if timer != nil {
			timer.Stop()
		}
		cancel()
		return nil, err
	}
	if timer != nil {
		timer.Reset(volumeStreamIdleTimeout)
	}
	return &volumeStreamReader{
		body:    resp.Body,
		cancel:  cancel,
		timer:   timer,
		timeout: volumeStreamIdleTimeout,
		path:    path,
		host:    urlHost(rawURL),
	}, nil
}

// GetInfo returns metadata for a file or directory inside the volume.
func (v *Volume) GetInfo(ctx context.Context, path string) (*VolumeEntryStat, error) {
	signed, err := v.sign(ctx, volumeContentRequest{Op: "stat", Path: path})
	if err != nil {
		return nil, err
	}
	entryPath := "/" + strings.Trim(path, "/")
	for _, check := range []struct {
		name string
		kind VolumeFileType
	}{{"file", VolumeFileTypeFile}, {"dir", VolumeFileTypeDirectory}} {
		if rawURL := signed.URLs[check.name]; rawURL != "" {
			resp, err := v.fetchStore(ctx, v.client.controlHTTP, http.MethodHead, rawURL, path, true)
			if err != nil {
				return nil, err
			}
			if resp != nil {
				entry := headVolumeEntry(entryPath, check.kind, resp.Header)
				resp.Body.Close()
				return &entry, nil
			}
		}
	}
	if listURL := signed.URLs["list"]; listURL != "" {
		body, err := v.fetchBytes(ctx, listURL, path)
		if err != nil {
			return nil, err
		}
		page, err := parseS3List(body)
		if err != nil {
			return nil, err
		}
		if len(page.Contents) == 0 && len(page.CommonPrefixes) == 0 {
			return nil, &APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("Path %s not found", path), Kind: apiErrorKindVolumePathNotFound}
		}
	}
	entry := buildVolumeEntry(entryPath, VolumeFileTypeDirectory, 0, nil, nil)
	return &entry, nil
}

// Exists reports whether path exists in the volume. Returns false on any 404
// (missing path or missing volume), matching e2b.
func (v *Volume) Exists(ctx context.Context, path string) (bool, error) {
	_, err := v.GetInfo(ctx, path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrVolumePathNotFound) {
		return false, nil
	}
	return false, err
}

// List lists entries in a directory inside the volume; opts.Depth (1-3, default
// 1) recurses into subdirectories.
func (v *Volume) List(ctx context.Context, path string, opts VolumeListOptions) ([]VolumeEntryStat, error) {
	depth := opts.Depth
	if depth == 0 {
		depth = 1
	}
	if depth < 1 || depth > maxVolumeListDepth {
		return nil, volumeErr(http.StatusBadRequest, fmt.Sprintf("depth must be between 1 and %d", maxVolumeListDepth))
	}

	base := ""
	if trimmed := strings.Trim(path, "/"); trimmed != "" {
		base = "/" + trimmed
	}
	entries := map[string]VolumeEntryStat{}
	addImplicitDir := func(parts []string) {
		p := base + "/" + strings.Join(parts, "/")
		if _, exists := entries[p]; !exists {
			entries[p] = buildVolumeEntry(p, VolumeFileTypeDirectory, 0, nil, nil)
		}
	}

	scanned := 0
	continuation := ""
	completed := false
	for range maxVolumeListPages {
		signed, err := v.sign(ctx, volumeContentRequest{
			Op:           "list",
			Path:         path,
			Recursive:    depth > 1,
			Continuation: continuation,
		})
		if err != nil {
			return nil, err
		}
		body, err := v.fetchBytes(ctx, signed.URLs["list"], path)
		if err != nil {
			return nil, err
		}
		page, err := parseS3List(body)
		if err != nil {
			return nil, err
		}
		prefix := signed.Prefix
		scanned += len(page.Contents) + len(page.CommonPrefixes)
		if scanned > maxVolumeListKeys {
			return nil, volumeErr(http.StatusBadRequest, fmt.Sprintf("%s has more than %d keys; list a subdirectory or a lower depth", path, maxVolumeListKeys))
		}

		for _, obj := range page.Contents {
			if !strings.HasPrefix(obj.Key, prefix) || len(obj.Key) == len(prefix) {
				continue
			}
			rel := obj.Key[len(prefix):]
			parts := strings.Split(strings.TrimRight(rel, "/"), "/")
			for i := 1; i < min(len(parts), depth+1); i++ {
				addImplicitDir(parts[:i])
			}
			if len(parts) <= depth {
				p := base + "/" + strings.Join(parts, "/")
				isDir := strings.HasSuffix(rel, "/")
				kind, size := VolumeFileTypeFile, obj.Size
				if isDir {
					kind, size = VolumeFileTypeDirectory, 0
				}
				entries[p] = buildVolumeEntry(p, kind, size, parseRFC3339(obj.LastModified), nil)
			}
		}
		for _, common := range page.CommonPrefixes {
			if strings.HasPrefix(common.Prefix, prefix) {
				if rel := strings.Trim(common.Prefix[len(prefix):], "/"); rel != "" {
					addImplicitDir(strings.Split(rel, "/"))
				}
			}
		}

		nextToken := ""
		if strings.TrimSpace(page.IsTruncated) == "true" {
			nextToken = page.NextContinuationToken
		}
		if nextToken != "" && nextToken == continuation {
			return nil, volumeErr(0, "object store repeated a listing continuation token")
		}
		continuation = nextToken
		if continuation == "" {
			completed = true
			break
		}
	}
	if !completed {
		return nil, volumeErr(http.StatusBadRequest, fmt.Sprintf("%s needs more than %d listing pages", path, maxVolumeListPages))
	}

	if len(entries) == 0 && base != "" {
		info, err := v.GetInfo(ctx, path)
		if err != nil {
			return nil, err
		}
		if info.Type != VolumeFileTypeDirectory {
			return nil, volumeErr(http.StatusBadRequest, fmt.Sprintf("Path %s is not a directory", path))
		}
	}

	result := make([]VolumeEntryStat, 0, len(entries))
	for _, entry := range entries {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result, nil
}

// WriteFile is not supported yet; volume content is read-only.
func (v *Volume) WriteFile(context.Context, string, []byte) (*VolumeEntryStat, error) {
	return nil, readOnlyVolumeError("WriteFile")
}

// MakeDir is not supported yet; volume content is read-only.
func (v *Volume) MakeDir(context.Context, string) (*VolumeEntryStat, error) {
	return nil, readOnlyVolumeError("MakeDir")
}

// UpdateMetadata is not supported yet; volume content is read-only.
func (v *Volume) UpdateMetadata(context.Context, string) (*VolumeEntryStat, error) {
	return nil, readOnlyVolumeError("UpdateMetadata")
}

// Remove is not supported yet; volume content is read-only.
func (v *Volume) Remove(context.Context, string) error {
	return readOnlyVolumeError("Remove")
}

func readOnlyVolumeError(method string) error {
	return fmt.Errorf("Volume.%s is not supported yet: volume content is read-only: %w", method, errors.ErrUnsupported)
}

func buildVolumeEntry(entryPath string, kind VolumeFileType, size int64, modified *time.Time, meta map[string]string) VolumeEntryStat {
	defaulted := map[string]bool{}
	intField := func(name string, def int) int {
		if raw, ok := meta[name]; ok {
			if val, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
				return val
			}
		}
		defaulted[name] = true
		return def
	}
	timeField := func(name string, def time.Time) time.Time {
		if raw, ok := meta[name]; ok {
			if t, ok := parseUnixTimestamp(raw); ok {
				return t
			}
		}
		defaulted[name] = true
		return def
	}

	fallbackMtime := volumeEpoch
	if modified != nil {
		fallbackMtime = modified.UTC()
	}
	mtime := timeField("mtime", fallbackMtime)
	if modified != nil {
		delete(defaulted, "mtime")
	}

	defaultMode := 0o640
	if kind == VolumeFileTypeDirectory {
		defaultMode = 0o750
	}
	mode := intField("mode", defaultMode)
	if !defaulted["mode"] {
		mode &= 0o7777
	}

	name := posixpath.Base(entryPath)
	if name == "" {
		name = "/"
	}
	return VolumeEntryStat{
		Name:      name,
		Type:      kind,
		Path:      entryPath,
		Size:      size,
		Mode:      mode,
		UID:       intField("uid", 0),
		GID:       intField("gid", 0),
		Atime:     timeField("atime", mtime),
		Mtime:     mtime,
		Ctime:     timeField("ctime", mtime),
		Defaulted: defaulted,
	}
}

func headVolumeEntry(entryPath string, kind VolumeFileType, headers http.Header) VolumeEntryStat {
	meta := map[string]string{}
	for key, values := range headers {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-amz-meta-") && len(values) > 0 {
			meta[lower[len("x-amz-meta-"):]] = values[0]
		}
	}
	var modified *time.Time
	if raw := headers.Get("Last-Modified"); raw != "" {
		if t, err := http.ParseTime(raw); err == nil {
			utc := t.UTC()
			modified = &utc
		}
	}
	var size int64
	if kind == VolumeFileTypeFile {
		if n, err := strconv.ParseInt(headers.Get("Content-Length"), 10, 64); err == nil && n >= 0 {
			size = n
		}
	}
	return buildVolumeEntry(entryPath, kind, size, modified, meta)
}

func parseRFC3339(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func parseUnixTimestamp(raw string) (time.Time, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < -1e15 || f > 1e15 {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC(), true
}

func parseS3List(body []byte) (s3ListResult, error) {
	var parsed s3ListResult
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return s3ListResult{}, volumeErr(0, fmt.Sprintf("invalid object store listing response: %v", err))
	}
	return parsed, nil
}

func parseStoreError(resp *http.Response) string {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err == nil && len(raw) > 0 {
		var parsed struct {
			Message string `xml:"Message"`
		}
		if xml.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Message) != "" {
			return strings.TrimSpace(parsed.Message)
		}
	}
	return fmt.Sprintf("HTTP %d", resp.StatusCode)
}

func urlHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Host
}

func sanitizeStoreErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	return fmt.Sprintf("%T", err)
}

func volumeStreamReadError(path, host string, err error) error {
	return volumeErr(0, fmt.Sprintf("reading %s from the object store at %s failed: %s", path, host, sanitizeStoreErr(err)))
}

type volumeStreamReader struct {
	body      io.ReadCloser
	cancel    context.CancelFunc
	mu        sync.Mutex
	timer     *time.Timer
	timeout   time.Duration
	closed    bool
	path      string
	host      string
	closeOnce sync.Once
}

func (r *volumeStreamReader) stopTimer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

func (r *volumeStreamReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 {
		r.mu.Lock()
		if !r.closed && r.timer != nil {
			r.timer.Reset(r.timeout)
		}
		r.mu.Unlock()
	}
	if err != nil {
		r.stopTimer()
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		return n, volumeStreamReadError(r.path, r.host, err)
	}
	return n, nil
}

func (r *volumeStreamReader) Close() error {
	var closeErr error
	r.closeOnce.Do(func() {
		r.stopTimer()
		if r.cancel != nil {
			r.cancel()
		}
		closeErr = r.body.Close()
	})
	return closeErr
}
