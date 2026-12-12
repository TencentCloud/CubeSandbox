// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSandboxHTTPFailures(t *testing.T) {
	oldServers, oldPort := serverList, port
	defer func() { serverList, port = oldServers, oldPort }()
	for _, status := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/cube/sandbox/list" {
					_, _ = io.WriteString(w, `{"ret":{"ret_code":200},"data":[{"sandbox_id":"sb-fail"}]}`)
					return
				}
				w.WriteHeader(status)
			}))
			defer server.Close()
			host, serverPort := splitHostPort(t, server.URL)
			serverList, port = []string{host}, serverPort
			want := fmt.Sprintf("HTTP %d", status)
			t.Run("multirun", func(t *testing.T) {
				oldNorm, oldErrors := norm, totalRunErr
				defer func() { norm, totalRunErr = oldNorm, oldErrors }()
				norm = true
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				wg := &wrapWg{
					cliContext:         newCmdContext(t, MultiRun, []string{"--norm"}),
					doneCtx:            ctx,
					cancel:             cancel,
					cnt:                1,
					concurrentEveryReq: 2,
				}
				if status == http.StatusUnauthorized {
					wg.cnt, wg.concurrentEveryReq = 2, 1
				}
				doWork(wg, []byte(`{}`))
				if wg.firstErr == nil || !strings.Contains(wg.firstErr.Error(), want) {
					t.Fatalf("got %v, want %s error", wg.firstErr, want)
				}
				if got := totalRunErr - oldErrors; got != int64(wg.concurrentEveryReq) {
					t.Fatalf("got %d requests, want %d", got, wg.concurrentEveryReq)
				}
				if status == http.StatusUnauthorized && !strings.Contains(wg.firstErr.Error(), "CUBE_CONTROL_PLANE_TOKEN") {
					t.Fatalf("missing token hint: %v", wg.firstErr)
				}
			})
			for _, args := range [][]string{
				{"destroy", "sb-fail"},
				{"list", "--hostid", "host-1", "--quiet", "--delete"},
			} {
				t.Run(args[0], func(t *testing.T) {
					var logs bytes.Buffer
					defer log.SetOutput(log.Writer())
					log.SetOutput(&logs)
					app := newDestroyApp()
					app.Commands = append(app.Commands, ListCommand)
					err := app.Run(append([]string{"cubemastercli", "--address", host, "--port", serverPort}, args...))
					if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "sb-fail") {
						t.Fatalf("got %v, want sandbox ID and HTTP %d", err, status)
					}
					if strings.Contains(logs.String(), "destroyed:") || strings.Contains(logs.String(), "doDestroySandbox success:") {
						t.Fatalf("reported success on failure: %s", logs.String())
					}
				})
			}
		})
	}
}

func TestAsyncRetryQueueRecordsUnauthorized(t *testing.T) {
	oldServers, oldPort, oldMax := serverList, port, asyncRetryMax
	defer func() { serverList, port, asyncRetryMax = oldServers, oldPort, oldMax }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	host, serverPort := splitHostPort(t, server.URL)
	serverList, port, asyncRetryMax = []string{host}, serverPort, 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wg := &wrapWg{
		cliContext: newCmdContext(t, MultiRun, nil),
		doneCtx:    ctx,
		cancel:     cancel,
	}
	q := newAsyncRetryQueue(ctx)
	q.mu.Lock()
	q.tasks = append(q.tasks, &retryTask{
		containerID: "sb-async-401",
		wg:          wg,
		lastRetry:   time.Now().Add(-10 * time.Second),
	})
	q.mu.Unlock()

	drainRetryQueue(q, ctx)

	if !errors.Is(wg.firstErr, errUnauthorized) {
		t.Fatalf("got firstErr=%v, want errUnauthorized", wg.firstErr)
	}
	if !strings.Contains(wg.firstErr.Error(), "CUBE_CONTROL_PLANE_TOKEN") {
		t.Fatalf("missing token hint in %v", wg.firstErr)
	}
	if got := q.getQueueSize(); got != 0 {
		t.Fatalf("got queue size %d, want 0", got)
	}
	if ctx.Err() == nil {
		t.Fatalf("expected doneCtx to be cancelled on 401")
	}
}
