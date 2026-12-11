// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func rootfsBlobCallbackTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "rootfs-blob-callback.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.RootfsBlob{}, &models.RootfsArtifactBlob{}))
	oldDB := rootfsBlobDB
	rootfsBlobDB = func() *gorm.DB { return db }
	t.Cleanup(func() { rootfsBlobDB = oldDB })
	return db
}

func rootfsBlobCallbackRequest(method, path, body, token string) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	c.Request = httptest.NewRequest(method, path, reader)
	c.Request.Header.Set("Content-Type", "application/json")
	if token != "" {
		c.Request.Header.Set(constants.TemplateCallbackTokenHeader, token)
	}
	return c, w
}

func TestHandleRootfsBlobLeaseTokenNotConfigured(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "")
	t.Setenv(constants.TemplateCallbackInsecureNoTokenEnv, "")
	rootfsBlobCallbackTestDB(t)

	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/lease", `{}`, "")
	handleRootfsBlobLease(c)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestHandleRootfsBlobAbandonTokenNotConfigured(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "")
	t.Setenv(constants.TemplateCallbackInsecureNoTokenEnv, "")
	rootfsBlobCallbackTestDB(t)

	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/abandon", `{}`, "")
	handleRootfsBlobAbandon(c)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestHandleRootfsBlobLeaseWrongToken(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	rootfsBlobCallbackTestDB(t)

	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/lease", `{}`, "wrong")
	handleRootfsBlobLease(c)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestHandleRootfsBlobAbandonWrongToken(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	rootfsBlobCallbackTestDB(t)

	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/abandon", `{}`, "wrong")
	handleRootfsBlobAbandon(c)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestHandleRootfsBlobLeaseBadJSON(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	rootfsBlobCallbackTestDB(t)

	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/lease", `{not-json`, "s3cret")
	handleRootfsBlobLease(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRootfsBlobAbandonBadJSON(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	rootfsBlobCallbackTestDB(t)

	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/abandon", `{not-json`, "s3cret")
	handleRootfsBlobAbandon(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRootfsBlobLeaseInvalidRequest(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	rootfsBlobCallbackTestDB(t)

	// Malformed converter id surfaces templatecenter.ErrInvalidRootfsBlobRequest.
	body := `{"converter_id":"../escape","diff_ids":["` + sha64('a') + `"]}`
	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/lease", body, "s3cret")
	handleRootfsBlobLease(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRootfsBlobAbandonInvalidRequest(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	rootfsBlobCallbackTestDB(t)

	// Missing artifact id surfaces templatecenter.ErrInvalidRootfsBlobRequest.
	body := `{"artifact_id":"","converter_id":"conv-1","blobs":[]}`
	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/abandon", body, "s3cret")
	handleRootfsBlobAbandon(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRootfsBlobLeaseSuccess(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	db := rootfsBlobCallbackTestDB(t)

	const converterID = "conv-1"
	diffAvailable := sha64('a')
	diffMissing := sha64('b')
	diffDeleting := sha64('c')
	require.NoError(t, db.Create(&models.RootfsBlob{
		BlobKey: templatecenter.LayerBlobKey(converterID, diffAvailable), Role: "layer",
		ConverterID: converterID, DiffID: diffAvailable, SHA256: sha64('e'),
		SizeBytes: 4096, CompressedSizeBytes: 2048, ObjectKey: "erofs/layers/conv-1/x", Status: templatecenter.RootfsBlobStatusAvailable,
	}).Error)
	require.NoError(t, db.Create(&models.RootfsBlob{
		BlobKey: templatecenter.LayerBlobKey(converterID, diffDeleting), Role: "layer",
		ConverterID: converterID, DiffID: diffDeleting, SHA256: sha64('f'),
		SizeBytes: 4096, CompressedSizeBytes: 2048, ObjectKey: "erofs/layers/conv-1/y", Status: templatecenter.RootfsBlobStatusDeleting,
	}).Error)

	body := `{"converter_id":"` + converterID + `","diff_ids":["` + diffAvailable + `","` + diffMissing + `","` + diffDeleting + `"]}`
	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/lease", body, "s3cret")
	handleRootfsBlobLease(c)
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Blobs []map[string]any `json:"blobs"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Blobs, 3)

	available := resp.Blobs[0]
	require.Equal(t, "available", available["status"])
	require.Contains(t, available, "blob", "available result must include the blob")
	require.Contains(t, available, "lease_until", "available result must include lease_until")

	missing := resp.Blobs[1]
	require.Equal(t, "missing", missing["status"])
	require.NotContains(t, missing, "blob", "missing result must not include a blob")
	require.NotContains(t, missing, "lease_until", "missing result must not include lease_until")

	deleting := resp.Blobs[2]
	require.Equal(t, "deleting", deleting["status"])
	require.NotContains(t, deleting, "blob", "deleting result must not include a blob")
	require.NotContains(t, deleting, "lease_until", "deleting result must not include lease_until")
}

func TestHandleRootfsBlobAbandonSuccess(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	db := rootfsBlobCallbackTestDB(t)

	const artifactID = "art-abandon-1"
	const converterID = "conv-1"
	metaKey, err := rootfsmanifest.ArtifactObjectKey(artifactID, rootfsmanifest.RoleMeta, sha64('a'))
	require.NoError(t, err)
	body := `{"artifact_id":"` + artifactID + `","converter_id":"` + converterID + `","blobs":[` +
		`{"role":"meta","sha256":"` + sha64('a') + `","size":4096,"compressed_size":2048,"object_key":"` + metaKey + `"}` +
		`]}`
	c, w := rootfsBlobCallbackRequest(http.MethodPost, "/internal/template/rootfs-blobs/abandon", body, "s3cret")
	handleRootfsBlobAbandon(c)
	require.Equal(t, http.StatusOK, w.Code)

	var row models.RootfsBlob
	require.NoError(t, db.Where("blob_key = ?", templatecenter.MetaBlobKey(artifactID)).First(&row).Error)
	require.Equal(t, templatecenter.RootfsBlobStatusDeletePending, row.Status)
}

func sha64(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return "sha256:" + string(b)
}
