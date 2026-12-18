// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// hookMu serializes tests that install a process-global webhook publisher:
// other tests in this package run in parallel and some swap the volume/template
// publisher slots.
var hookMu sync.Mutex

func awaitCubeEvent(t *testing.T, bodies <-chan []byte, want string) map[string]any {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case raw := <-bodies:
			var payload map[string]any
			require.NoError(t, json.Unmarshal(raw, &payload))
			if payload["type"] == want {
				return payload
			}
		case <-deadline:
			t.Fatalf("event %s was not delivered", want)
		}
	}
}

// TestVolumeEventsFromHandlers drives the real HTTP create and delete handlers
// and decodes the delivered payloads: both events carry volume_id and the
// driver name, and a delete refused while the volume is still referenced
// publishes nothing.
func TestVolumeEventsFromHandlers(t *testing.T) {
	r, db, fake := newVolumeTestEngine(t)
	hookMu.Lock()
	defer hookMu.Unlock()
	rt, bodies := webhooktest.Runtime(t, webhook.TypeVolumeCreated, webhook.TypeVolumeDeleted)
	SetVolumeWebhookPublisher(rt.Publisher())
	t.Cleanup(func() { SetVolumeWebhookPublisher(nil) })

	const volumeID = "vol-webhook-1"
	_, created := doVolumeRequest(t, r, http.MethodPost, "/cube/volume", volumeCreateBody(t, volumeID, fake.Name(), ""))
	require.Zero(t, created.Ret.RetCode)

	createdPayload := awaitCubeEvent(t, bodies, webhook.TypeVolumeCreated)
	require.Equal(t, volumeID, createdPayload["volume_id"])
	require.Equal(t, "", createdPayload["sandbox_id"])
	createdData, _ := createdPayload["event_data"].(map[string]any)
	require.Equal(t, fake.Name(), createdData["volume_driver"])

	// A volume that is still referenced is refused before either step and
	// must not announce a deletion.
	require.NoError(t, db.Model(&models.VolumeRecord{}).Where("volume_id = ?", volumeID).Update("refcount", 1).Error)
	_, conflict := doVolumeRequest(t, r, http.MethodDelete, "/cube/volume/"+volumeID, "")
	require.NotZero(t, conflict.Ret.RetCode)
	select {
	case raw := <-bodies:
		t.Fatalf("refused delete must not publish, got %s", raw)
	case <-time.After(200 * time.Millisecond):
	}

	require.NoError(t, db.Model(&models.VolumeRecord{}).Where("volume_id = ?", volumeID).Update("refcount", 0).Error)
	_, deleted := doVolumeRequest(t, r, http.MethodDelete, "/cube/volume/"+volumeID, "")
	require.Zero(t, deleted.Ret.RetCode)

	deletedPayload := awaitCubeEvent(t, bodies, webhook.TypeVolumeDeleted)
	require.Equal(t, volumeID, deletedPayload["volume_id"])
	deletedData, _ := deletedPayload["event_data"].(map[string]any)
	require.Equal(t, fake.Name(), deletedData["volume_driver"])
}

// TestTemplateJobCallbackFailedPublishesOnce drives the real status-callback
// handler with a persisted job row. The FAILED transition itself publishes
// build.failed (it shares the conditional FAILED write with the local paths),
// and a retried FAILED callback must not publish a second event.
func TestTemplateJobCallbackFailedPublishesOnce(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	db := newTemplateCenterTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-cb-failed", TemplateID: "tpl-cb-failed", SourceImageRef: "registry/img:9",
		InstanceType: "SA2", Operation: templatecenter.JobOperationCreate, Status: templatecenter.JobStatusRunning,
		AnnouncedStarted: true,
	}).Error)
	hookMu.Lock()
	defer hookMu.Unlock()
	rt, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	templatecenter.SetWebhookPublisher(rt.Publisher())
	t.Cleanup(func() { templatecenter.SetWebhookPublisher(nil) })

	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/template/jobs/job-cb-failed/status",
			strings.NewReader(`{"status":"FAILED","error_message":"builder exploded"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set(constants.TemplateCallbackTokenHeader, "s3cret")
		c.Params = gin.Params{{Key: "job_id", Value: "job-cb-failed"}}
		handleTemplateJobStatusCallback(c)
		return w
	}

	require.Equal(t, http.StatusOK, post().Code)
	payload := awaitCubeEvent(t, bodies, webhook.TypeTemplateBuildFailed)
	require.Equal(t, "job-cb-failed", payload["sandbox_build_id"])
	data, _ := payload["event_data"].(map[string]any)
	require.Equal(t, "builder exploded", data["error_message"])
	require.Equal(t, "remote:SA2", data["build_mode"])

	require.Equal(t, http.StatusOK, post().Code)
	select {
	case raw := <-bodies:
		t.Fatalf("retried FAILED callback must not publish again, got %s", raw)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestTemplateJobCallbackFailedRejectsReadyJobWith409(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	db := newTemplateCenterTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-cb-ready", TemplateID: "tpl-cb-ready", SourceImageRef: "registry/img:9",
		InstanceType: "SA2", Operation: templatecenter.JobOperationCreate, Status: templatecenter.JobStatusReady,
		AnnouncedStarted: true,
	}).Error)
	hookMu.Lock()
	defer hookMu.Unlock()
	rt, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	templatecenter.SetWebhookPublisher(rt.Publisher())
	t.Cleanup(func() { templatecenter.SetWebhookPublisher(nil) })

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/template/jobs/job-cb-ready/status",
		strings.NewReader(`{"status":"FAILED","error_message":"late builder failure"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set(constants.TemplateCallbackTokenHeader, "s3cret")
	c.Params = gin.Params{{Key: "job_id", Value: "job-cb-ready"}}
	handleTemplateJobStatusCallback(c)

	require.Equal(t, http.StatusConflict, w.Code)
	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-cb-ready").First(&row).Error)
	require.Equal(t, templatecenter.JobStatusReady, row.Status)
	select {
	case raw := <-bodies:
		t.Fatalf("already-READY job must not publish build.failed, got %s", raw)
	case <-time.After(300 * time.Millisecond):
	}
}

func newTemplateCenterTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbName := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.TemplateImageJob{}))
	oldDB := templatecenter.SetStoreDBForTest(db)
	t.Cleanup(func() { templatecenter.SetStoreDBForTest(oldDB) })
	return db
}

// TestForwardBuildFailurePublishesStartedAndFailed drives the real forward path
// with a missing endpoint: build.started is announced at the accepted boundary,
// and the forward failure closes it with build.failed for the same build id.
func TestForwardBuildFailurePublishesStartedAndFailed(t *testing.T) {
	t.Setenv(config.EnvTemplateCenterAddr, "")
	db := newTemplateCenterTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-fwd-failed", TemplateID: "tpl-fwd-failed", SourceImageRef: "registry/img:10",
		InstanceType: "SA2", Operation: templatecenter.JobOperationCreate, Status: templatecenter.JobStatusPending,
	}).Error)

	hookMu.Lock()
	defer hookMu.Unlock()
	rt, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)
	templatecenter.SetWebhookPublisher(rt.Publisher())
	t.Cleanup(func() { templatecenter.SetWebhookPublisher(nil) })

	forwardBuildJobToTemplateCenter("job-fwd-failed", &types.CreateTemplateFromImageReq{TemplateID: "tpl-fwd-failed"}, "", nil, trace.SpanContext{})

	// The runtime delivers events through its own workers in either order, and
	// the fixture answers the first attempt of each event with 503, so each
	// event arrives on its second attempt. Collect them unordered.
	got := map[string]map[string]any{}
	deadline := time.After(20 * time.Second)
	for len(got) < 2 {
		select {
		case raw := <-bodies:
			var payload map[string]any
			require.NoError(t, json.Unmarshal(raw, &payload))
			if typ, _ := payload["type"].(string); typ != "" {
				got[typ] = payload
			}
		case <-deadline:
			t.Fatalf("delivered %d of 2 expected events: %v", len(got), got)
		}
	}
	started := got[webhook.TypeTemplateBuildStarted]
	require.NotNil(t, started)
	require.Equal(t, "job-fwd-failed", started["sandbox_build_id"])
	failed := got[webhook.TypeTemplateBuildFailed]
	require.NotNil(t, failed)
	require.Equal(t, "job-fwd-failed", failed["sandbox_build_id"])
	data, _ := failed["event_data"].(map[string]any)
	require.Contains(t, data["error_message"], config.EnvTemplateCenterAddr)
	require.Equal(t, "remote:SA2", data["build_mode"])

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-fwd-failed").First(&row).Error)
	require.Equal(t, templatecenter.JobStatusFailed, row.Status)
	require.True(t, row.AnnouncedStarted)
}

// TestForwardBuildSuccessDoesNotRewriteFinishedJob pins the guard on the
// forward failure path: a job that already reached READY (TC got the request
// and reported BUILT before the HTTP response was lost) is never rewritten to
// FAILED and publishes no failure. build.started still announces the claim once.
func TestForwardBuildSuccessDoesNotRewriteFinishedJob(t *testing.T) {
	t.Setenv(config.EnvTemplateCenterAddr, "")
	db := newTemplateCenterTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-fwd-ready", TemplateID: "tpl-fwd-ready", SourceImageRef: "registry/img:11",
		InstanceType: "SA2", Operation: templatecenter.JobOperationCreate, Status: templatecenter.JobStatusReady,
		AnnouncedStarted: true,
	}).Error)

	hookMu.Lock()
	defer hookMu.Unlock()
	rt, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildFailed)
	templatecenter.SetWebhookPublisher(rt.Publisher())
	t.Cleanup(func() { templatecenter.SetWebhookPublisher(nil) })

	markForwardBuildJobFailed(context.Background(), "job-fwd-ready", "late forward failure")

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-fwd-ready").First(&row).Error)
	require.Equal(t, templatecenter.JobStatusReady, row.Status)
	require.Empty(t, row.ErrorMessage)
	select {
	case raw := <-bodies:
		t.Fatalf("finished job must not publish a failure, got %s", raw)
	case <-time.After(300 * time.Millisecond):
	}
}
