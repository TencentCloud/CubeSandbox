// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cube

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
)

func TestSourceTrainingProxyUsesCatalogAndSecret(t *testing.T) {
	old := resolveTrainingSource
	defer func() { resolveTrainingSource = old }()
	resolveTrainingSource = func(ctx context.Context, r sourcetraining.Request, start bool) (sourcetraining.Request, string, error) {
		r.Kind = "template"
		r.TemplateID = r.SourceID
		return r, "127.0.0.1", nil
	}
	called := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.Header.Get("Authorization") != "Bearer private" {
			t.Error("missing private auth")
		}
		var req sourcetraining.NodeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.SourceID != "tpl-test" || req.TemplateID != "tpl-test" || req.NodeIP != "127.0.0.1" {
			t.Errorf("unexpected %+v", req)
		}
		_ = json.NewEncoder(w).Encode(sourcetraining.Result{SourceID: req.SourceID, Status: "TRAINED", TrainingDir: "/data/training", ManifestPath: "/data/training/manifest.json"})
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	t.Setenv("CUBE_SOURCE_TRAINING_TOKEN", "private")
	t.Setenv("CUBE_SOURCE_TRAINING_NODE_PORT", port)
	got := proxySourceTraining(context.Background(), http.MethodPost, sourcetraining.Request{SourceID: "tpl-test"})
	if got.Status != "TRAINED" || called != 1 {
		t.Fatalf("%+v called%d", got, called)
	}
	resolveTrainingSource = func(_ context.Context, r sourcetraining.Request, start bool) (sourcetraining.Request, string, error) {
		if start {
			return r, "", errors.New("snapshot storage metrics unavailable for node node-1")
		}
		r.TemplateID = r.SourceID
		return r, "127.0.0.1", nil
	}
	got = proxySourceTraining(context.Background(), http.MethodPost, sourcetraining.Request{SourceID: "tpl-test"})
	if got.Status != "FAILED" || !strings.Contains(got.Warning, "metrics unavailable") || called != 1 {
		t.Fatalf("storage rejection reached the worker: %+v calls=%d", got, called)
	}
	got = proxySourceTraining(context.Background(), http.MethodGet, sourcetraining.Request{SourceID: "tpl-test"})
	if got.Status != "TRAINED" || called != 2 {
		t.Fatalf("read-only status: %+v calls=%d", got, called)
	}
	t.Setenv("CUBE_SOURCE_TRAINING_TOKEN", "")
	got = proxySourceTraining(context.Background(), http.MethodPost, sourcetraining.Request{SourceID: "tpl-test"})
	if got.Status != "FAILED" || called != 2 {
		t.Fatalf("unconfigured dispatched: %+v", got)
	}
}

// Exercise the HTTP envelope, rather than calling the proxy directly: the
// formal creation/train CLI accepts ret_code=200, including optional training
// warnings after the source itself was created successfully.
func TestSourceTrainingHandlerReturnsCLICompatibleSuccessEnvelope(t *testing.T) {
	old := resolveTrainingSource
	t.Cleanup(func() { resolveTrainingSource = old })
	resolveTrainingSource = func(ctx context.Context, r sourcetraining.Request, start bool) (sourcetraining.Request, string, error) {
		r.Kind = "template"
		r.TemplateID = r.SourceID
		return r, "127.0.0.1", nil
	}
	for _, status := range []string{"TRAINED", "REUSED", "BUSY", "FAILED"} {
		t.Run(status, func(t *testing.T) {
			expected := sourcetraining.Result{SourceID: "tpl-test", Status: status}
			if status == "TRAINED" || status == "REUSED" {
				expected.TrainingDir = "/data/training"
				expected.ManifestPath = "/data/training/training-manifest.json"
			} else {
				expected.Warning = "source retained; training unavailable"
			}
			called := 0
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called++
				var req sourcetraining.NodeRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NodeIP != "127.0.0.1" {
					t.Errorf("node placement must come from catalog, got %+v (%v)", req, err)
				}
				_ = json.NewEncoder(w).Encode(expected)
			}))
			defer node.Close()
			_, port, err := net.SplitHostPort(node.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CUBE_SOURCE_TRAINING_TOKEN", "test-private")
			t.Setenv("CUBE_SOURCE_TRAINING_NODE_PORT", port)
			response := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(response)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/cube/source-training",
				strings.NewReader(`{"source_id":"tpl-test","kind":"template","node_ip":"192.0.2.10"}`))
			handleSourceTraining(ctx)
			var got sourceTrainingResponse
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusOK || got.Ret == nil || got.Ret.RetCode != http.StatusOK {
				t.Fatalf("CLI-incompatible success envelope: HTTP=%d body=%s", response.Code, response.Body.String())
			}
			if called != 1 || got.Training != expected {
				t.Fatalf("training result changed: got=%+v expected=%+v calls=%d", got.Training, expected, called)
			}
		})
	}
}
