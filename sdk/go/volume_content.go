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
	"time"
)

const (
	maxVolumeListDepth = 3
	maxVolumeListKeys  = 10000
	// Stops a store that keeps returning empty truncated pages; the s3 plugin
	// lists 1000 keys per page, so maxVolumeListKeys needs 10.
	maxVolumeListPages = 20
)

var (
	// volumeStreamIdleTimeout matches e2b's idle read timeout for streamed
	// volume downloads; it resets on every Read that produces bytes.
	volumeStreamIdleTimeout = 60 * time.Second
	volumeEpoch             = time.Unix(0, 0).UTC()
)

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
			return nil, &APIError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("decode content-url response: %v", err), Kind: apiErrorKindVolume}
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
		return nil, &APIError{StatusCode: resp.StatusCode, Message: msg, Kind: apiErrorKindVolume}
	}
}

// fetchStore sends one presigned request directly to the object store without
// CubeAPI auth headers and without leaking the signed URL on transport errors.
func (v *Volume) fetchStore(ctx context.Context, httpClient *http.Client, method, rawURL, path string, missingOK bool) (*http.Response, error) {
	if rawURL == "" {
		return nil, &APIError{Message: "control plane returned no presigned URL", Kind: apiErrorKindVolume}
	}
	host := urlHost(rawURL)
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, &APIError{Message: fmt.Sprintf("invalid presigned URL for host %s", host), Kind: apiErrorKindVolume}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &APIError{Message: fmt.Sprintf("cannot reach the object store at %s: %s", host, errTypeName(err)), Kind: apiErrorKindVolume}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}

	code := resp.StatusCode
	msg := fmt.Sprintf("HTTP %d", code)
	if method != http.MethodHead {
		if raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes)); rerr == nil && len(raw) > 0 {
			var parsed struct {
				Message string `xml:"Message"`
			}
			if xml.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Message) != "" {
				msg = strings.TrimSpace(parsed.Message)
			}
		}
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
		return nil, &APIError{StatusCode: code, Message: "object store error: " + msg, Kind: apiErrorKindVolume}
	}
}

func (v *Volume) storeIdleTimeout() time.Duration {
	if v.client.controlHTTP.Timeout > 0 {
		return v.client.controlHTTP.Timeout
	}
	return volumeStreamIdleTimeout
}

// openStoreBody opens a GET response from the object store without a total
// http.Client.Timeout, bounding both header receipt and subsequent body reads
// with idleTimeout (in addition to any deadline on ctx).
func (v *Volume) openStoreBody(ctx context.Context, rawURL, path string, idleTimeout time.Duration) (io.ReadCloser, error) {
	httpClient := *v.client.controlHTTP
	httpClient.Timeout = 0

	streamCtx, cancel := context.WithCancel(ctx)
	headerTimer := time.AfterFunc(idleTimeout, cancel)
	resp, err := v.fetchStore(streamCtx, &httpClient, http.MethodGet, rawURL, path, false)
	if !headerTimer.Stop() && err == nil {
		resp.Body.Close()
		cancel()
		return nil, &APIError{Message: fmt.Sprintf("cannot reach the object store at %s: %s", urlHost(rawURL), errTypeName(context.DeadlineExceeded)), Kind: apiErrorKindVolume}
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return &volumeStreamReader{
		body:    resp.Body,
		cancel:  cancel,
		timer:   time.AfterFunc(idleTimeout, cancel),
		timeout: idleTimeout,
		path:    path,
		host:    urlHost(rawURL),
	}, nil
}

func (v *Volume) fetchBytes(ctx context.Context, rawURL, path string) ([]byte, error) {
	rc, err := v.openStoreBody(ctx, rawURL, path, v.storeIdleTimeout())
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func (v *Volume) fetchListPage(ctx context.Context, rawURL, path string) (s3ListResult, error) {
	body, err := v.fetchBytes(ctx, rawURL, path)
	if err != nil {
		return s3ListResult{}, err
	}
	var page s3ListResult
	if err := xml.Unmarshal(body, &page); err != nil {
		return s3ListResult{}, &APIError{Message: fmt.Sprintf("invalid object store listing response: %v", err), Kind: apiErrorKindVolume}
	}
	return page, nil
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
// store. The caller must Close the returned reader. Reads are bounded by a
// 60-second idle timeout (in addition to any deadline on ctx) that resets on
// every Read that produces bytes.
func (v *Volume) ReadFileStream(ctx context.Context, path string) (io.ReadCloser, error) {
	signed, err := v.sign(ctx, volumeContentRequest{Op: "read", Path: path})
	if err != nil {
		return nil, err
	}
	return v.openStoreBody(ctx, signed.URLs["file"], path, volumeStreamIdleTimeout)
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
		page, err := v.fetchListPage(ctx, listURL, path)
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
		return nil, &APIError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("depth must be between 1 and %d", maxVolumeListDepth), Kind: apiErrorKindVolume}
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
	for range maxVolumeListPages {
		signed, err := v.sign(ctx, volumeContentRequest{Op: "list", Path: path, Recursive: depth > 1, Continuation: continuation})
		if err != nil {
			return nil, err
		}
		page, err := v.fetchListPage(ctx, signed.URLs["list"], path)
		if err != nil {
			return nil, err
		}
		scanned += len(page.Contents) + len(page.CommonPrefixes)
		if scanned > maxVolumeListKeys {
			return nil, &APIError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("%s has more than %d keys; list a subdirectory or a lower depth", path, maxVolumeListKeys), Kind: apiErrorKindVolume}
		}

		prefix := signed.Prefix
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
				kind, size := VolumeFileTypeFile, obj.Size
				if strings.HasSuffix(rel, "/") {
					kind, size = VolumeFileTypeDirectory, 0
				}
				var mod *time.Time
				if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(obj.LastModified)); err == nil {
					utc := t.UTC()
					mod = &utc
				}
				entries[p] = buildVolumeEntry(p, kind, size, mod, nil)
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
			return nil, &APIError{Message: "object store repeated a listing continuation token", Kind: apiErrorKindVolume}
		}
		continuation = nextToken
		if continuation == "" {
			break
		}
	}
	if continuation != "" {
		return nil, &APIError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("%s needs more than %d listing pages", path, maxVolumeListPages), Kind: apiErrorKindVolume}
	}

	if len(entries) == 0 && base != "" {
		info, err := v.GetInfo(ctx, path)
		if err != nil {
			return nil, err
		}
		if info.Type != VolumeFileTypeDirectory {
			return nil, &APIError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("Path %s is not a directory", path), Kind: apiErrorKindVolume}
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
	return nil, fmt.Errorf("Volume.WriteFile is not supported yet: volume content is read-only: %w", errors.ErrUnsupported)
}

// MakeDir is not supported yet; volume content is read-only.
func (v *Volume) MakeDir(context.Context, string) (*VolumeEntryStat, error) {
	return nil, fmt.Errorf("Volume.MakeDir is not supported yet: volume content is read-only: %w", errors.ErrUnsupported)
}

// UpdateMetadata is not supported yet; volume content is read-only.
func (v *Volume) UpdateMetadata(context.Context, string) (*VolumeEntryStat, error) {
	return nil, fmt.Errorf("Volume.UpdateMetadata is not supported yet: volume content is read-only: %w", errors.ErrUnsupported)
}

// Remove is not supported yet; volume content is read-only.
func (v *Volume) Remove(context.Context, string) error {
	return fmt.Errorf("Volume.Remove is not supported yet: volume content is read-only: %w", errors.ErrUnsupported)
}

func metaField[T any](meta map[string]string, defaulted map[string]bool, name string, def T, parse func(string) (T, bool)) T {
	if raw, ok := meta[name]; ok {
		if val, ok := parse(raw); ok {
			return val
		}
	}
	defaulted[name] = true
	return def
}

func parseMetaInt(raw string) (int, bool) {
	val, err := strconv.Atoi(strings.TrimSpace(raw))
	return val, err == nil
}

func parseMetaTime(raw string) (time.Time, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < -1e15 || f > 1e15 {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC(), true
}

func buildVolumeEntry(entryPath string, kind VolumeFileType, size int64, modified *time.Time, meta map[string]string) VolumeEntryStat {
	defaulted := map[string]bool{}
	fallbackMtime := volumeEpoch
	if modified != nil {
		fallbackMtime = modified.UTC()
	}
	mtime := metaField(meta, defaulted, "mtime", fallbackMtime, parseMetaTime)
	if modified != nil {
		delete(defaulted, "mtime")
	}

	defaultMode := 0o640
	if kind == VolumeFileTypeDirectory {
		defaultMode = 0o750
	}
	mode := metaField(meta, defaulted, "mode", defaultMode, func(raw string) (int, bool) {
		v, ok := parseMetaInt(raw)
		return v & 0o7777, ok
	})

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
		UID:       metaField(meta, defaulted, "uid", 0, parseMetaInt),
		GID:       metaField(meta, defaulted, "gid", 0, parseMetaInt),
		Atime:     metaField(meta, defaulted, "atime", mtime, parseMetaTime),
		Mtime:     mtime,
		Ctime:     metaField(meta, defaulted, "ctime", mtime, parseMetaTime),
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
	if t, err := http.ParseTime(headers.Get("Last-Modified")); err == nil {
		utc := t.UTC()
		modified = &utc
	}
	var size int64
	if kind == VolumeFileTypeFile {
		if n, err := strconv.ParseInt(headers.Get("Content-Length"), 10, 64); err == nil && n >= 0 {
			size = n
		}
	}
	return buildVolumeEntry(entryPath, kind, size, modified, meta)
}

func urlHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		return u.Host
	}
	return ""
}

func errTypeName(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	return fmt.Sprintf("%T", err)
}

type volumeStreamReader struct {
	body    io.ReadCloser
	cancel  context.CancelFunc
	timer   *time.Timer
	timeout time.Duration
	path    string
	host    string
}

func (r *volumeStreamReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err != nil {
		if r.timer != nil {
			r.timer.Stop()
		}
		if errors.Is(err, io.EOF) {
			return n, io.EOF
		}
		return n, &APIError{Message: fmt.Sprintf("reading %s from the object store at %s failed: %s", r.path, r.host, errTypeName(err)), Kind: apiErrorKindVolume}
	}
	if n > 0 && r.timer != nil {
		r.timer.Reset(r.timeout)
	}
	return n, nil
}

func (r *volumeStreamReader) Close() error {
	if r.timer != nil {
		r.timer.Stop()
	}
	r.cancel()
	return r.body.Close()
}
