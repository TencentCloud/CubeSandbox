// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

func doTemplateJobBuiltCallback(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/template/jobs/job-1/status", strings.NewReader(body))
	c.Request.Header.Set(constants.TemplateCallbackTokenHeader, "s3cret")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "job_id", Value: "job-1"}}
	handleTemplateJobStatusCallback(c)
	return w
}

// A rejected BUILT report (the job is terminally FAILED and no replay can
// register it) must answer 409 so TC's terminal-report retry loop stops,
// instead of retrying for up to 12 attempts before giving up.
func TestTemplateJobBuiltCallbackRejectedReportAnswers409(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	oldApply := applyTemplateImageJobBuiltReport
	oldPrepare := prepareTemplateImageJobAfterRemoteBuildCallback
	t.Cleanup(func() {
		applyTemplateImageJobBuiltReport = oldApply
		prepareTemplateImageJobAfterRemoteBuildCallback = oldPrepare
	})
	applyTemplateImageJobBuiltReport = func(context.Context, string, map[string]any) (bool, error) { return true, nil }
	prepareTemplateImageJobAfterRemoteBuildCallback = func(context.Context, string, *templatecenter.RemoteBuildResult) (*templatecenter.RemoteBuildContinuation, error) {
		return nil, fmt.Errorf("register artifact: %w", templatecenter.ErrRemoteBuildResultRejected)
	}

	body := `{"status":"BUILT","phase":"READY","artifact_id":"rfs-1"}`
	w := doTemplateJobBuiltCallback(t, body)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
}

// Any other prepare failure must still answer 500, keeping the job BUILT so
// TC's retry (live callback) or the reconciler (replay) can try again.
func TestTemplateJobBuiltCallbackOtherErrorAnswers500(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	oldApply := applyTemplateImageJobBuiltReport
	oldPrepare := prepareTemplateImageJobAfterRemoteBuildCallback
	t.Cleanup(func() {
		applyTemplateImageJobBuiltReport = oldApply
		prepareTemplateImageJobAfterRemoteBuildCallback = oldPrepare
	})
	applyTemplateImageJobBuiltReport = func(context.Context, string, map[string]any) (bool, error) { return true, nil }
	prepareTemplateImageJobAfterRemoteBuildCallback = func(context.Context, string, *templatecenter.RemoteBuildResult) (*templatecenter.RemoteBuildContinuation, error) {
		return nil, fmt.Errorf("registration failed for an unrelated reason")
	}

	body := `{"status":"BUILT","phase":"READY","artifact_id":"rfs-1"}`
	w := doTemplateJobBuiltCallback(t, body)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
}
