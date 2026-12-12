// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
