// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package build

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
)

func TestBuildStepReportsOnlyTransitions(t *testing.T) {
	stubProgressCache(t, time.Now())
	got := make(chan bool, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/template/jobs/job/status" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var fields map[string]any
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || len(fields) != 2 || fields["build_step"] != basetypes.BuildStepUpload {
			t.Error("unexpected event payload")
		}
		got <- fields["step_complete"] == true
		w.WriteHeader(200)
	}))
	defer server.Close()
	sink := newPullProgressSink(context.Background(), "job").withReporter(&Reporter{masterURL: server.URL, httpClient: server.Client()})
	for _, n := range []int64{0, 1, 2, 3, 3} {
		sink.onBuildStep(buildstep.Progress{Step: basetypes.BuildStepUpload, Done: n, Total: 3})
	}
	if len(got) != 2 || <-got || !<-got {
		t.Error("want one start and one completion")
	}
}
