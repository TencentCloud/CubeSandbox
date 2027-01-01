// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// CodeContext describes a stateful interpreter kernel within a sandbox.
// Kernels have separate variables but share the sandbox's filesystem.
type CodeContext struct {
	ID       string `json:"id"`
	Language string `json:"language"`
	Cwd      string `json:"cwd"`
}

// CreateCodeContextOptions lets the interpreter choose defaults for omitted fields.
type CreateCodeContextOptions struct {
	Language string `json:"language,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
}

// CreateCodeContext starts a kernel on an interpreter that supports /contexts.
// Call RemoveCodeContext when the kernel is no longer needed. If the interpreter
// returns an ID that fails validation, an error is returned and that kernel keeps running.
func (s *Sandbox) CreateCodeContext(ctx context.Context, opts CreateCodeContextOptions) (*CodeContext, error) {
	raw, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	var result CodeContext
	if err := s.doCodeContext(ctx, http.MethodPost, "/contexts", bytes.NewReader(raw), &result); err != nil {
		return nil, err
	}
	if err := validateCodeContextID(result.ID); err != nil {
		return nil, err
	}
	return &result, nil
}

// ListCodeContexts returns the interpreter's current kernels, including its default.
func (s *Sandbox) ListCodeContexts(ctx context.Context) ([]CodeContext, error) {
	var contexts []CodeContext
	if err := s.doCodeContext(ctx, http.MethodGet, "/contexts", nil, &contexts); err != nil {
		return nil, err
	}
	if contexts == nil {
		return nil, errors.New("expected an array of code contexts")
	}
	for _, k := range contexts {
		if err := validateCodeContextID(k.ID); err != nil {
			return nil, err
		}
	}
	return contexts, nil
}

// RunCodeInContext runs code in an existing kernel. Its language was selected
// at creation. An empty ID is an error, never a request to use the default.
func (s *Sandbox) RunCodeInContext(ctx context.Context, id, code string, opts RunCodeOptions) (*Execution, error) {
	if err := validateCodeContextID(id); err != nil {
		return nil, err
	}
	if opts.Language != "" {
		return nil, errors.New("cannot specify both a code context and a language")
	}
	return s.runCode(ctx, code, opts, id)
}

// RestartCodeContext resets a kernel's state while retaining its ID.
func (s *Sandbox) RestartCodeContext(ctx context.Context, id string) error {
	if err := validateCodeContextID(id); err != nil {
		return err
	}
	return s.doCodeContext(ctx, http.MethodPost, "/contexts/"+url.PathEscape(id)+"/restart", nil, nil)
}

// RemoveCodeContext releases a kernel. The interpreter may protect its default kernel.
func (s *Sandbox) RemoveCodeContext(ctx context.Context, id string) error {
	if err := validateCodeContextID(id); err != nil {
		return err
	}
	return s.doCodeContext(ctx, http.MethodDelete, "/contexts/"+url.PathEscape(id), nil, nil)
}

func validateCodeContextID(id string) error {
	if id == "" || id != strings.TrimSpace(id) || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return errors.New("invalid code context ID")
	}
	return nil
}

func (s *Sandbox) newInterpreterRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.client.config.ProxyScheme+"://"+s.GetHost(JupyterPort)+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	s.addTrafficTokenHeaders(req)
	return req, nil
}

func (s *Sandbox) doCodeContext(ctx context.Context, method, path string, body io.Reader, out any) error {
	if err := s.ensureClient(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.client.config.RequestTimeout)
	defer cancel()
	req, err := s.newInterpreterRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := s.client.dataHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := checkCodeContextResponse(resp); err != nil {
		return err
	}
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// checkCodeContextResponse rejects responses that did not come from the code
// interpreter. A text/html Content-Type is enough on its own. A portal page may
// also arrive as text/plain or with no header at all, so for those two the body
// is checked too. The bytes it peeks are put back into resp.Body, so callers
// must close the original body.
func checkCodeContextResponse(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		switch responseMediaType(resp) {
		case "text/html":
			// Decided by the header alone: execution has no request timeout,
			// so waiting for a body that never comes would hang the caller.
			return codeContextHTMLError(0, resp)
		case "", "text/plain":
			start, err := peekBodyStart(resp)
			if err != nil {
				return err
			}
			if hasHTMLPrefix(start) {
				return codeContextHTMLError(0, resp)
			}
		}
		return nil
	}
	// An HTML error page came from a gateway or portal, not the interpreter.
	// Report that instead of putting the page into the error message.
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, maxRoutingPagePeekBytes))
	trimmed := bytes.TrimSpace(peek)
	// As in isRoutingPage, a JSON error cut off by the peek limit is not
	// evidence of HTML, whatever the Content-Type says.
	truncatedJSON := len(trimmed) > 0 && trimmed[0] == '{' && !json.Valid(trimmed)
	if !truncatedJSON && (responseMediaType(resp) == "text/html" || hasHTMLPrefix(trimmed)) && !looksLikeJSONErrorDocument(trimmed) {
		return codeContextHTMLError(resp.StatusCode, resp)
	}
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(peek), resp.Body))
	// An interpreter 404 can mean a removed kernel or an unsupported
	// /contexts route. Neither proves that the sandbox has disappeared.
	if resp.StatusCode == http.StatusNotFound {
		msg := readErrorMessage(resp)
		if msg == "" {
			msg = "code context or interpreter endpoint not found"
		}
		if isRoutingPage(resp.StatusCode, responseMediaType(resp), trimmed) {
			msg += "; check whether CUBE_PROXY_NODE_IP is configured or if the data-plane endpoint points to a web service"
		}
		return &APIError{StatusCode: resp.StatusCode, Kind: apiErrorKindAPI, Message: msg}
	}
	return apiErrorFromResponse(resp)
}

// peekBodyStart reads the first non-space bytes of resp.Body, enough to tell
// whether it starts like an HTML page, and puts them back. It stops at the
// first non-space byte that cannot begin an HTML tag, so a streamed execution
// is not held back waiting for a larger prefix.
func peekBodyStart(resp *http.Response) ([]byte, error) {
	var buf []byte
	chunk := make([]byte, 512)
	emptyReads := 0
	for len(buf) < maxRoutingPagePeekBytes {
		n, err := resp.Body.Read(chunk)
		if n == 0 && err == nil {
			// As in bufio.Reader, tolerate a few empty reads but do not spin
			// on a custom transport's body that never makes progress.
			if emptyReads++; emptyReads >= 100 {
				return nil, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
		buf = append(buf, chunk[:n]...)
		if err != nil && err != io.EOF {
			return nil, err
		}
		trimmed := bytes.TrimSpace(buf)
		if err == io.EOF || len(trimmed) >= len("<!doctype") || (len(trimmed) > 0 && trimmed[0] != '<') {
			break
		}
	}
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(buf), resp.Body))
	return bytes.TrimSpace(buf), nil
}

func codeContextHTMLError(statusCode int, resp *http.Response) *APIError {
	kind := apiErrorKindAPI
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		kind = apiErrorKindAuthentication
	}
	return &APIError{
		StatusCode: statusCode,
		Kind:       kind,
		Message: fmt.Sprintf("received HTML instead of a code interpreter response (content-type %q); check whether CUBE_PROXY_NODE_IP is configured or if the data-plane endpoint points to a web service",
			resp.Header.Get("Content-Type")),
	}
}
