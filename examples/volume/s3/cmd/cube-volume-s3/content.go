// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/examples/volume/s3/internal/binding"
	"github.com/tencentcloud/CubeSandbox/examples/volume/s3/internal/config"
)

// presignTTL bounds how long a leaked URL stays usable. The store checks it
// when a request starts, so a longer download is not cut off.
const presignTTL = 15 * time.Minute

// presignResponse is the presign hook reply. urls holds "file" (GET or HEAD
// on the object), "dir" (HEAD on the directory marker) and "list"
// (ListObjectsV2), depending on the content op. prefix is the key prefix a
// list URL lists under.
type presignResponse struct {
	URLs      map[string]string `json:"urls"`
	Prefix    string            `json:"prefix,omitempty"`
	ExpiresAt int64             `json:"expires_at"`
	Error     string            `json:"error"`
}

// doPresign signs object-store requests for one volume path, so the SDK reads
// the bucket directly. Nothing is sent to the store.
func doPresign(ctx context.Context, opts *options) error {
	if opts.volumeID == "" {
		return fmt.Errorf("presign: --volume-id is required")
	}
	rel, err := contentPath(opts.path)
	if err != nil {
		return fmt.Errorf("presign: %w", err)
	}
	b, err := binding.ParseState(opts.privateData, opts.volumeID)
	if err != nil {
		return fmt.Errorf("presign: %w", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	volume, err := resolveVolume(cfg, b)
	if err != nil {
		return fmt.Errorf("presign: %w", err)
	}
	if volume.credentials.ContentEndpoint != "" {
		volume.credentials.Endpoint = volume.credentials.ContentEndpoint
	}
	client, err := volume.client(ctx, 0)
	if err != nil {
		return err
	}

	urls := map[string]string{}
	sign := func(name, method, key string, query url.Values) error {
		u, err := client.Presign(ctx, method, key, query, presignTTL)
		urls[name] = u
		return err
	}
	list := func(prefix string, maxKeys string) url.Values {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "max-keys": {maxKeys}}
		if !opts.recursive {
			q.Set("delimiter", "/")
		}
		if opts.continuation != "" {
			q.Set("continuation-token", opts.continuation)
		}
		return q
	}

	key := volume.state.Prefix + rel
	resp := presignResponse{URLs: urls, ExpiresAt: time.Now().Add(presignTTL).Unix()}
	switch opts.contentOp {
	case "read":
		if rel == "" {
			return fmt.Errorf("presign: the volume root is a directory")
		}
		err = sign("file", http.MethodGet, key, nil)
	case "stat":
		if rel == "" {
			err = sign("dir", http.MethodHead, volume.state.Prefix, nil)
			break
		}
		if err = sign("file", http.MethodHead, key, nil); err == nil {
			err = sign("dir", http.MethodHead, key+"/", nil)
		}
		if err == nil {
			err = sign("list", http.MethodGet, "", list(key+"/", "1"))
		}
	case "list":
		resp.Prefix = volume.state.Prefix
		if rel != "" {
			resp.Prefix = key + "/"
		}
		err = sign("list", http.MethodGet, "", list(resp.Prefix, "1000"))
	default:
		return fmt.Errorf("presign: unknown --content-op %q", opts.contentOp)
	}
	if err != nil {
		return err
	}
	log.Printf("presign volumeID=%s op=%s", opts.volumeID, opts.contentOp)
	emit(resp)
	return nil
}

// contentPath accepts a volume-relative path: no leading "/", and no empty,
// "." or ".." segment, so a key cannot leave the volume prefix.
func contentPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if strings.ContainsAny(p, "\\\x00") {
		return "", fmt.Errorf("invalid path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid path %q", p)
		}
	}
	return p, nil
}
