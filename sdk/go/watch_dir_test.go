// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func watchTestDir(t *testing.T, ctx context.Context, handler http.HandlerFunc) *Watcher {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test"})
	t.Cleanup(func() { _ = client.Close() })
	sb := &Sandbox{client: client, SandboxID: "sb-fs"}
	watcher, err := sb.Files().WatchDir(ctx, "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watcher.Close() })
	return watcher
}

func TestFilesWatchDirStreamEnd(t *testing.T) {
	next := connectEnvelope(0, `{"filesystem":{"name":"b.txt","type":"EVENT_TYPE_WRITE"}}`)
	failed := connectEnvelope(connectEndStreamFlag, `{"error":{"code":"unavailable","message":"stream interrupted"}}`)
	for _, tc := range []struct {
		name        string
		tail        []byte
		shortHTTP   bool
		wantErr     error
		wantMessage string
	}{
		{name: "between frames"},
		{name: "normal trailer", tail: connectEnvelope(connectEndStreamFlag, `{}`)},
		{name: "error trailer", tail: failed, wantMessage: "unavailable: stream interrupted"},
		{name: "partial header", tail: next[:3], wantErr: io.ErrUnexpectedEOF},
		{name: "missing payload", tail: next[:5], wantErr: io.ErrUnexpectedEOF},
		{name: "partial payload", tail: next[:12], wantErr: io.ErrUnexpectedEOF},
		{name: "short HTTP body", tail: next[:12], shortHTTP: true, wantErr: io.ErrUnexpectedEOF},
		{name: "short HTTP body between frames", shortHTTP: true, wantErr: io.ErrUnexpectedEOF},
		{name: "partial error trailer", tail: failed[:18], wantErr: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watcher := watchTestDir(t, context.Background(), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", connectContentType)
				body := connectEnvelope(0, `{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_CREATE"}}`)
				body = append(body, tc.tail...)
				if tc.shortHTTP {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
				}
				w.Write(body)
			})

			if ev := <-watcher.Events; ev.Name != "a.txt" || ev.Type != "EVENT_TYPE_CREATE" {
				t.Fatalf("first event = %+v, want create a.txt", ev)
			}
			if ev, ok := <-watcher.Events; ok {
				t.Fatalf("unexpected extra event: %+v", ev)
			}
			if tc.wantMessage != "" {
				if err := <-watcher.Errors; err == nil || err.Error() != tc.wantMessage {
					t.Fatalf("error = %v, want %q", err, tc.wantMessage)
				}
			} else if tc.wantErr != nil {
				if err := <-watcher.Errors; !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
			}
			if err, ok := <-watcher.Errors; ok {
				t.Fatalf("unexpected extra error: %v", err)
			}
		})
	}
}

func TestFilesWatchDirStopMidFrame(t *testing.T) {
	for _, stop := range []string{"close", "cancel"} {
		t.Run(stop, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			watcher := watchTestDir(t, ctx, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", connectContentType)
				w.Write(connectEnvelope(0, `{"filesystem":{"name":"a.txt"}}`))
				w.Write(connectEnvelope(0, `{"keepalive":{}}`)[:6])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			if ev := <-watcher.Events; ev.Name != "a.txt" {
				t.Fatalf("first event = %+v, want a.txt", ev)
			}
			if stop == "close" {
				if err := watcher.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			select {
			case ev, ok := <-watcher.Events:
				if ok {
					t.Fatalf("unexpected extra event: %+v", ev)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("watch did not stop")
			}
			if err, ok := <-watcher.Errors; ok {
				t.Fatalf("unexpected error after %s: %v", stop, err)
			}
		})
	}
}
