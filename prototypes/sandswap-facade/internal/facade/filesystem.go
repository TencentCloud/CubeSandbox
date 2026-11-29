// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package facade

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/connect"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

// The Sandswap file API is relative to the SandFS workspace (/workspace in
// the guest). envd paths are absolute inside the sandbox, so the facade maps
// /workspace/<rel> -> <rel> and refuses everything else in Phase 0 (other
// paths stay reachable through commands.run).
const workspaceRoot = "/workspace"

// workspaceRel maps a sandbox-absolute path to the Sandswap workspace-relative
// path and returns the canonical sandbox-absolute form for responses.
func workspaceRel(p string) (rel, abs string, err error) {
	if p == "" {
		p = workspaceRoot
	}
	if !strings.HasPrefix(p, "/") {
		return "", "", fmt.Errorf("path must be absolute inside the sandbox, got %q", p)
	}
	clean := path.Clean(p)
	if clean == workspaceRoot {
		return ".", workspaceRoot, nil
	}
	if !strings.HasPrefix(clean, workspaceRoot+"/") {
		return "", "", fmt.Errorf("only %s paths are supported by the sandswap file API, got %q", workspaceRoot, clean)
	}
	return strings.TrimPrefix(clean, workspaceRoot+"/"), clean, nil
}

// Entry is envd's filesystem.EntryInfo in proto3 JSON.
type Entry struct {
	Name         string `json:"name"`
	Type         string `json:"type"` // FILE_TYPE_FILE | FILE_TYPE_DIRECTORY | FILE_TYPE_SYMLINK
	Path         string `json:"path"`
	Size         int64  `json:"size,string,omitempty"`
	Mode         uint32 `json:"mode,omitempty"`
	Permissions  string `json:"permissions"`
	Owner        string `json:"owner"`
	Group        string `json:"group"`
	ModifiedTime string `json:"modifiedTime,omitempty"`
}

func envdEntry(e sandswap.Entry, absPath string) Entry {
	typ := "FILE_TYPE_UNSPECIFIED"
	first := "-"
	switch e.FileType {
	case "file":
		typ = "FILE_TYPE_FILE"
	case "dir":
		typ = "FILE_TYPE_DIRECTORY"
		first = "d"
	case "symlink":
		typ = "FILE_TYPE_SYMLINK"
		first = "l"
	}
	return Entry{
		Name:         e.Name,
		Type:         typ,
		Path:         absPath,
		Size:         int64(e.Size),
		Mode:         e.Mode,
		Permissions:  permString(e.Mode, first),
		Owner:        "root",
		Group:        "root",
		ModifiedTime: e.ModifiedTime,
	}
}

// permString renders the rwx bits of a mode the way envd's permissions string
// does (e.g. "-rwxr-xr-x").
func permString(mode uint32, first string) string {
	bits := []rune{'r', 'w', 'x'}
	var sb strings.Builder
	sb.WriteString(first)
	for i := 0; i < 9; i++ {
		if mode>>(8-uint(i))&1 == 1 {
			sb.WriteRune(bits[i%3])
		} else {
			sb.WriteRune('-')
		}
	}
	return sb.String()
}

type filesystemRequest struct {
	Path        string `json:"path"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

func (s *Server) handleFilesystem(w http.ResponseWriter, r *http.Request, b Binding) {
	method := strings.TrimPrefix(r.URL.Path, "/filesystem.Filesystem/")
	var req filesystemRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "decode request: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.maxTimeout())
	defer cancel()

	switch method {
	case "Stat":
		rel, abs, err := workspaceRel(req.Path)
		if err != nil {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
			return
		}
		out, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "stat", Path: rel})
		if err != nil {
			writeSandswapError(w, err)
			return
		}
		writeJSON(w, map[string]any{"entry": envdEntry(*out.Entry, abs)})
	case "ListDir":
		rel, _, err := workspaceRel(req.Path)
		if err != nil {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
			return
		}
		// envd ListDir lists one level; the warden's depth 0 is the flat
		// listing (depth 1 already includes one nested level).
		out, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "list_dir", Path: rel})
		if err != nil {
			writeSandswapError(w, err)
			return
		}
		entries, err := out.Entries()
		if err != nil {
			connect.WriteError(w, http.StatusInternalServerError, connect.CodeInternal, "decode list_dir: "+err.Error())
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		list := make([]Entry, 0, len(entries))
		for _, e := range entries {
			if e.FileType == "truncated" {
				continue
			}
			// The warden's path is workspace-relative; join it onto the
			// sandbox-absolute workspace root rather than the parent name.
			child := path.Join(workspaceRoot, e.Path)
			list = append(list, envdEntry(e, child))
		}
		writeJSON(w, map[string]any{"entries": list})
	case "MakeDir":
		rel, abs, err := workspaceRel(req.Path)
		if err != nil {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
			return
		}
		if _, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "mkdir", Path: rel, Mode: 0o755}); err != nil {
			writeSandswapError(w, err)
			return
		}
		s.respondEntry(w, ctx, b, rel, abs)
	case "Move":
		rel, _, err := workspaceRel(req.Source)
		if err != nil {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "source: "+err.Error())
			return
		}
		dstRel, dstAbs, err := workspaceRel(req.Destination)
		if err != nil {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "destination: "+err.Error())
			return
		}
		if _, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "rename", Path: rel, NewPath: dstRel}); err != nil {
			writeSandswapError(w, err)
			return
		}
		s.respondEntry(w, ctx, b, dstRel, dstAbs)
	case "Remove":
		rel, _, err := workspaceRel(req.Path)
		if err != nil {
			connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
			return
		}
		if _, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "remove", Path: rel, Recursive: true}); err != nil {
			writeSandswapError(w, err)
			return
		}
		writeJSON(w, map[string]any{})
	case "WatchDir", "CreateWatcher", "GetWatcherEvents", "RemoveWatcher":
		connect.WriteError(w, http.StatusNotImplemented, connect.CodeUnimplemented,
			"filesystem."+method+" is not supported by sandswap-backed sandboxes")
	default:
		connect.WriteError(w, http.StatusNotImplemented, connect.CodeUnimplemented, "unknown filesystem method "+method)
	}
}

func (s *Server) maxTimeout() time.Duration {
	return time.Duration(s.maxTimeoutSec+30) * time.Second
}

func (s *Server) respondEntry(w http.ResponseWriter, ctx context.Context, b Binding, rel, abs string) {
	out, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "stat", Path: rel})
	if err != nil {
		// The mutation succeeded; a stat failure must not turn into a client
		// error that invites a retry of the mutation.
		writeJSON(w, map[string]any{"entry": Entry{Name: path.Base(abs), Path: abs, Type: "FILE_TYPE_DIRECTORY"}})
		return
	}
	writeJSON(w, map[string]any{"entry": envdEntry(*out.Entry, abs)})
}

// fileWithRetry applies the same retry policy as execute to mount-bearing
// file operations.
func (s *Server) fileWithRetry(ctx context.Context, b Binding, req sandswap.FileRequest) (*sandswap.FileResponse, error) {
	req.SandfsID = b.SandfsID
	apiKey := b.APIKey
	deadline := s.now().Add(s.retryBudget)
	for {
		out, err := s.gw.File(ctx, apiKey, req)
		if err == nil || errors.Is(err, sandswap.ErrNotFound) || ctx.Err() != nil {
			return out, err
		}
		var apiErr *sandswap.APIError
		if !errors.As(err, &apiErr) || !apiErr.IsRetryable() || !s.now().Add(retryCap).Before(deadline) {
			return out, err
		}
		wait := time.Duration(apiErr.RetryAfterMS) * time.Millisecond
		if wait <= 0 || wait > retryCap {
			wait = retryCap
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// readPage is the chunk size used to read files through the gateway. The
// warden caps a single read at 16 MiB (warden.max_file_read_bytes) and the
// gateway's wire limit is of the same order; a page comfortably below both
// lets readAll page through files of any size instead of silently returning
// the first chunk.
const readPage = 8 << 20

// decodeFileData turns a read response into raw bytes (data_base64 for
// binary content, data for text).
func decodeFileData(out *sandswap.FileResponse) ([]byte, error) {
	if out.DataBase64 != "" {
		return base64.StdEncoding.DecodeString(out.DataBase64)
	}
	return []byte(out.Data), nil
}

// readAll reads the whole file by paging offset/length through the warden
// until a page comes back short.
func (s *Server) readAll(ctx context.Context, b Binding, rel string) ([]byte, error) {
	var out []byte
	for off := int64(0); ; off += readPage {
		res, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "read", Path: rel, Offset: off, Length: readPage})
		if err != nil {
			return nil, err
		}
		chunk, err := decodeFileData(res)
		if err != nil {
			return nil, fmt.Errorf("decode file data: %w", err)
		}
		out = append(out, chunk...)
		if len(chunk) < readPage {
			return out, nil
		}
	}
}

func (s *Server) handleFilesGet(w http.ResponseWriter, r *http.Request, b Binding) {
	rel, _, err := workspaceRel(r.URL.Query().Get("path"))
	if err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.maxTimeout())
	defer cancel()
	data, err := s.readAll(ctx, b, rel)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			connect.WriteError(w, http.StatusGatewayTimeout, connect.CodeDeadlineExceeded, "read timed out")
			return
		}
		writeSandswapError(w, err)
		return
	}
	w.Header().Set("Content-Type", connect.ContentTypeOctets)
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	_, _ = w.Write(data)
}

func (s *Server) handleFilesPost(w http.ResponseWriter, r *http.Request, b Binding) {
	rel, _, err := workspaceRel(r.URL.Query().Get("path"))
	if err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
		return
	}
	body, err := s.readUpload(r)
	if err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "read body: "+err.Error())
		return
	}
	if len(body) > maxUploadBytes {
		connect.WriteError(w, http.StatusRequestEntityTooLarge, connect.CodeResourceExhausted,
			fmt.Sprintf("file exceeds the %d MiB upload limit of the facade", maxUploadBytes>>20))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.maxTimeout())
	defer cancel()
	write := func() error {
		_, err := s.fileWithRetry(ctx, b, sandswap.FileRequest{
			Action: "write", Path: rel, DataBase64: base64.StdEncoding.EncodeToString(body),
		})
		return err
	}
	err = write()
	if err != nil && (errors.Is(err, sandswap.ErrNotFound) || isStatus(err, http.StatusBadRequest)) {
		// envd creates missing parent directories on write; the warden's
		// write does not. One mkdir of the parent (which creates intermediate
		// components) and one retry.
		if parent := path.Dir(rel); parent != "." && parent != "/" {
			if _, mkErr := s.fileWithRetry(ctx, b, sandswap.FileRequest{Action: "mkdir", Path: parent, Mode: 0o755}); mkErr == nil {
				err = write()
			}
		}
	}
	if err != nil {
		writeSandswapError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", connect.ContentTypeJSON)
	_ = json.NewEncoder(w).Encode(v)
}

// maxUploadBytes bounds one uploaded file. The gateway's own body limit
// (50 MB before base64) is the binding constraint for larger files and is
// reported as 413 rather than truncated.
const maxUploadBytes = 36 << 20

// readUpload returns the file content of a POST /files request: the raw body
// (application/octet-stream), or the "file" part when the SDK fell back to
// multipart/form-data. It reads one byte past the limit so an oversized
// upload is refused instead of silently truncated.
func (s *Server) readUpload(r *http.Request) ([]byte, error) {
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		file, _, err := r.FormFile("file")
		if err != nil {
			return nil, fmt.Errorf("multipart form: %w", err)
		}
		defer file.Close()
		return io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	}
	return io.ReadAll(io.LimitReader(r.Body, maxUploadBytes+1))
}
