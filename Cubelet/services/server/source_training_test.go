// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package server

import (
	"context"
	"encoding/json"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSourceTrainingRejectsDisabledUnauthorizedAndClientPaths(t *testing.T) {
	for _, tc := range []struct {
		token, header, body string
		code                int
	}{
		{"", "", `{}`, 503}, {"token", "", `{}`, 401}, {"token", "Bearer token", `{"source_id":"../oops"}`, 400},
		{"token", "Bearer token", `{"source_id":"tpl-test","node_ip":"192.0.2.23","script":"/client/path"}`, 400},
		{"token", "Bearer token", `{"source_id":"tpl-test"}`, 400},
		{"token", "Bearer token", `{"source_id":"tpl-test","node_ip":"not-an-ip"}`, 400},
		{"token", "Bearer token", `{"source_id":"tpl-test","kind":"snapshot","node_ip":"192.0.2.23"}`, 400},
		{"token", "Bearer token", `{"source_id":"snap-test","node_ip":"192.0.2.23"}`, 400},
	} {
		t.Run(tc.body+tc.header, func(t *testing.T) {
			t.Setenv("CUBE_SOURCE_TRAINING_TOKEN", tc.token)
			r := httptest.NewRequest(http.MethodPost, "/v1/source-training", strings.NewReader(tc.body))
			r.Header.Set("Authorization", tc.header)
			w := httptest.NewRecorder()
			sourceTrainingHandler(w, r)
			if w.Code != tc.code {
				t.Fatalf("code=%d want%d body%s", w.Code, tc.code, w.Body)
			}
		})
	}
}
func TestSourceTrainingUsesTrustedWorkerAndReturnsTerminalResult(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "worker.sh")
	if err := os.WriteFile(script, []byte(`case " $* " in *" --training-node-ip 192.0.2.23 "*) ;; *) exit 1 ;; esac
printf '%s\n' '{"status":"TRAINED","source_id":"tpl-test","training_dir":"/data/training/test","manifest_path":"/data/training/test/training-manifest.json"}'`), 0600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config.json")
	data, _ := json.Marshal(sourceTrainingConfig{Python: "/bin/sh", Script: script, CubeBench: "/usr/bin/bench", RuntimeBinary: []string{"/usr/bin/runtime"}, RuntimeSHA256: strings.Repeat("a", 64), ExpectedKernel: "kernel", MasterIP: "127.0.0.1", MasterPort: 8089})
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUBE_SOURCE_TRAINING_CONFIG", config)
	got := executeSourceTraining(context.Background(), http.MethodPost, sourcetraining.NodeRequest{Request: sourcetraining.Request{SourceID: "tpl-test", Kind: "template"}, NodeIP: "192.0.2.23"})
	if got.Status != "TRAINED" || got.SourceID != "tpl-test" {
		t.Fatalf("%+v", got)
	}
	if err := os.Chmod(config, 0666); err != nil {
		t.Fatal(err)
	}
	got = executeSourceTraining(context.Background(), http.MethodPost, sourcetraining.NodeRequest{Request: sourcetraining.Request{SourceID: "tpl-test", Kind: "template"}, NodeIP: "192.0.2.23"})
	if got.Status != "FAILED" {
		t.Fatalf("unsafeconfig accepted: %+v", got)
	}
}
