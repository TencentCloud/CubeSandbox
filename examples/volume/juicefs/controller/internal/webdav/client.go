// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package webdav is the tiny WebDAV client the JuiceFS volume controller uses
// against its in-pod `juicefs webdav` server. It only needs MKCOL and DELETE.
package webdav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const maxBodyExcerpt = 512

// StatusError reports an unexpected HTTP status from the webdav server.
type StatusError struct {
	Method string
	Path   string
	Code   int
	Body   string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("%s %s: status %d", e.Method, e.Path, e.Code)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// Client talks to a JuiceFS WebDAV server bound to loopback.
type Client struct {
	baseURL string
	http    *http.Client
}

// New returns a WebDAV client for baseURL (for example http://127.0.0.1:19007).
func New(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{}}
}

// Mkdir creates a directory at path. An already existing collection (405) is
// success so repeated Create calls are idempotent.
func (c *Client) Mkdir(ctx context.Context, path string) error {
	return c.do(ctx, "MKCOL", path, 200, 201, 405)
}

// RemoveAll deletes path recursively in one WebDAV DELETE. A missing path
// (404) is success so repeated Destroy calls are idempotent.
func (c *Client) RemoveAll(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodDelete, path, 200, 204, 404)
}

func (c *Client) do(ctx context.Context, method, path string, accept ...int) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyExcerpt))
	for _, code := range accept {
		if resp.StatusCode == code {
			return nil
		}
	}
	return &StatusError{
		Method: method,
		Path:   path,
		Code:   resp.StatusCode,
		Body:   strings.TrimSpace(string(body)),
	}
}
