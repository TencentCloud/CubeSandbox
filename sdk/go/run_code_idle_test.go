// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type idleReadFunc func([]byte) (int, error)

func (f idleReadFunc) Read(p []byte) (int, error) { return f(p) }

func idleSandbox(rt roundTripFunc) *Sandbox {
	client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: rt}))
	return &Sandbox{client: client, SandboxID: "sb-idle", Domain: "cube.test"}
}

func TestRunCodeIdleTimeout(t *testing.T) {
	for _, phase := range []string{"headers", "late response", "stalled stream", "empty reads"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			body := &trackingReadCloser{Reader: strings.NewReader("")}
			sb := idleSandbox(func(req *http.Request) (*http.Response, error) {
				switch phase {
				case "headers":
					<-req.Context().Done()
					return nil, req.Context().Err()
				case "late response":
					// A response can still arrive as cancellation wins.
					<-req.Context().Done()
				case "stalled stream":
					body.Reader = io.MultiReader(
						strings.NewReader(`{"type":"stdout","text":"started"}
{"type":"result","text":"unframed"}`),
						idleReadFunc(func([]byte) (int, error) {
							<-req.Context().Done()
							return 0, io.EOF // A canceled read can look like EOF.
						}),
					)
				case "empty reads":
					body.Reader = idleReadFunc(func([]byte) (int, error) {
						time.Sleep(5 * time.Millisecond)
						return 0, nil
					})
				}
				return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
			})
			var stdout string
			exec, err := sb.RunCode(ctx, "1", RunCodeOptions{
				IdleTimeout: 60 * time.Millisecond,
				OnStdout:    func(m OutputMessage) { stdout += m.Text },
				OnResult:    func(Result) { t.Fatal("flushed an unframed result on timeout") },
			})
			if exec != nil || !errors.Is(err, ErrRunCodeIdleTimeout) || ctx.Err() != nil {
				t.Fatalf("exec=%v err=%v parent=%v", exec, err, ctx.Err())
			}
			if phase == "stalled stream" && stdout != "started" {
				t.Fatalf("stdout before timeout=%q", stdout)
			}
			if phase != "headers" && body.closeCount != 1 {
				t.Fatalf("body closed %d times", body.closeCount)
			}
		})
	}
}

func TestRunCodeIdleTimeoutResetsOnFragmentsAndExcludesCallbacks(t *testing.T) {
	const idle = 300 * time.Millisecond
	// One event takes longer than the limit. No complete line arrives until
	// the final read, which also returns EOF without a trailing newline. Each
	// read uses 1/12 of the budget, so a slow runner has plenty of slack.
	chunks := []string{`{"type"`, `:`, `"result"`, `,`, `"text"`, `:`, `"hello`, ` world"`, `,`, `"is_main_result"`, `:`, " ", "true", " ", " ", "}"}
	var requestCtx context.Context
	body := &trackingReadCloser{Reader: idleReadFunc(func(p []byte) (int, error) {
		time.Sleep(idle / 12)
		n := copy(p, chunks[0])
		chunks = chunks[1:]
		if len(chunks) == 0 {
			return n, io.EOF
		}
		return n, nil
	})}
	sb := idleSandbox(func(req *http.Request) (*http.Response, error) {
		requestCtx = req.Context()
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})
	var results []string
	exec, err := sb.RunCode(context.Background(), "1", RunCodeOptions{
		IdleTimeout: idle,
		OnResult: func(r Result) {
			results = append(results, r.Text)
			select {
			case <-requestCtx.Done():
				t.Fatalf("timer ran during callback: %v", context.Cause(requestCtx))
			case <-time.After(2 * idle):
			}
		},
	})
	if err != nil || exec == nil || exec.Text != "hello world" || len(results) != 1 || results[0] != exec.Text {
		t.Fatalf("exec=%v callbacks=%v err=%v", exec, results, err)
	}
	if body.closeCount != 1 || requestCtx.Err() != context.Canceled {
		t.Fatalf("closes=%d context=%v", body.closeCount, requestCtx.Err())
	}
}

func TestRunCodeIdleTimeoutPreservesCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		idle time.Duration
		want error
	}{
		{"caller cancels", 10 * time.Second, context.Canceled},
		{"total deadline during active output", 10 * time.Second, context.DeadlineExceeded},
		{"zero disables", 0, context.DeadlineExceeded},
		{"negative disables", -time.Second, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			body := &trackingReadCloser{}
			sb := idleSandbox(func(req *http.Request) (*http.Response, error) {
				if tc.want == context.Canceled {
					body.Reader = strings.NewReader(strings.Repeat("{\"type\":\"stdout\",\"text\":\"working\"}\n", 2))
					return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
				}
				body.Reader = idleReadFunc(func(p []byte) (int, error) {
					select {
					case <-req.Context().Done():
						return 0, req.Context().Err()
					case <-time.After(5 * time.Millisecond):
						return copy(p, "{\"type\":\"stdout\",\"text\":\"working\"}\n"), nil
					}
				})
				return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
			})
			var calls int
			exec, err := sb.RunCode(ctx, "1", RunCodeOptions{
				IdleTimeout: tc.idle, Timeout: 200 * time.Millisecond,
				OnStdout: func(OutputMessage) {
					calls++
					if tc.want == context.Canceled {
						cancel()
					}
				},
			})
			if exec != nil || !errors.Is(err, tc.want) || errors.Is(err, ErrRunCodeIdleTimeout) {
				t.Fatalf("exec=%v err=%v, want %v", exec, err, tc.want)
			}
			if tc.want == context.DeadlineExceeded && ctx.Err() != nil {
				t.Fatal("parent deadline fired before the total request timeout")
			}
			if calls == 0 || (tc.want == context.Canceled && calls != 1) || body.closeCount != 1 {
				t.Fatalf("calls=%d closes=%d", calls, body.closeCount)
			}
		})
	}
}

func TestRunCodeIdleTimeoutFinishRace(t *testing.T) {
	// Race the timer against both response delivery and EOF. Either can
	// legitimately win. Every response delivered must be closed exactly once.
	for i := 0; i < 100; i++ {
		var body *trackingReadCloser
		sb := idleSandbox(func(*http.Request) (*http.Response, error) {
			body = &trackingReadCloser{Reader: strings.NewReader("")}
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		})
		exec, err := sb.RunCode(context.Background(), "1", RunCodeOptions{IdleTimeout: time.Microsecond})
		if (err == nil) != (exec != nil) || (err != nil && !errors.Is(err, ErrRunCodeIdleTimeout)) {
			t.Fatalf("exec=%v err=%v", exec, err)
		}
		if body != nil && body.closeCount != 1 {
			t.Fatalf("body closed %d times", body.closeCount)
		}
	}
}
