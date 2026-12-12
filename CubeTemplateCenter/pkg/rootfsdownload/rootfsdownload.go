// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package rootfsdownload serves the manifest and the stored objects of
// layered EROFS rootfs artifacts to nodes. CubeMaster forwards
// /cube/template/artifact/manifest and /cube/template/artifact/object here
// (proxyToTemplateCenter), so a node only needs to reach CubeMaster.
//
// Objects are streamed from the artifact store. When the store is s3 and
// direct download is not disabled deployment-wide
// (CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED), an object GET is
// answered with 307 to a presigned URL of that one object instead; a node
// that cannot reach the object store asks again with the proxy parameter
// and is streamed. HEAD is always answered from the store's Stat, and the
// fs store is always streamed.
package rootfsdownload

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

// Routes, relative to the /cube group; the same paths CubeMaster forwards.
const (
	ManifestPath = "/template/artifact/manifest"
	ObjectPath   = "/template/artifact/object"
)

// ObjectStore is the slice of the artifact store the endpoints read.
type ObjectStore interface {
	GetKey(ctx context.Context, key string) (*blobstore.Object, error)
	StatKey(ctx context.Context, key string) (blobstore.ObjectInfo, error)
	BackendName() string
}

// Handler serves the endpoints. Its fields are seams; New fills in the real
// ones.
type Handler struct {
	// LookupArtifact loads a live (not deleted) artifact row; a missing row
	// fails with gorm.ErrRecordNotFound.
	LookupArtifact func(ctx context.Context, artifactID string) (*models.RootfsArtifact, error)
	// Store returns the artifact store, or nil when none is configured.
	Store func() ObjectStore
	// Presign signs a short-lived direct GET URL of one object by its key.
	// An empty URL with a nil error means the store cannot sign one.
	Presign func(ctx context.Context, key string) (string, error)
	// DirectDownloadDisabled reports whether redirects to the object store
	// are switched off deployment-wide.
	DirectDownloadDisabled func() bool
}

// New returns a Handler reading artifact rows from db() and objects from
// store().
func New(db func() *gorm.DB, store func() ObjectStore, directDownloadDisabled func() bool) *Handler {
	return &Handler{
		LookupArtifact: func(ctx context.Context, artifactID string) (*models.RootfsArtifact, error) {
			gdb := db()
			if gdb == nil {
				return nil, errors.New("template store is not initialized")
			}
			var record models.RootfsArtifact
			if err := gdb.WithContext(ctx).Table(constants.RootfsArtifactTableName).
				Where("artifact_id = ?", artifactID).First(&record).Error; err != nil {
				return nil, err
			}
			return &record, nil
		},
		Store:                  store,
		Presign:                templatecenter.PresignRootfsObjectGetURL,
		DirectDownloadDisabled: directDownloadDisabled,
	}
}

// Register mounts the endpoints on g (the /cube group).
func (h *Handler) Register(g *gin.RouterGroup) {
	g.GET(ManifestPath, h.serveManifest)
	g.HEAD(ManifestPath, h.serveManifest)
	g.GET(ObjectPath, h.serveObject)
	g.HEAD(ObjectPath, h.serveObject)
}

// errDownload is a request the endpoints refuse, with the status to answer.
type errDownload struct {
	status int
	msg    string
}

func (e *errDownload) Error() string { return e.msg }

func refuse(status int, msg string) error { return &errDownload{status: status, msg: msg} }

// downloadToken reads the artifact token from the header nodes send, or from
// the query.
func downloadToken(c *gin.Context) string {
	if token := strings.TrimSpace(c.GetHeader(rootfsmanifest.DownloadTokenHeader)); token != "" {
		return token
	}
	return strings.TrimSpace(c.Query("token"))
}

// authorize loads the artifact, checks the token and returns its manifest.
func (h *Handler) authorize(c *gin.Context) (*models.RootfsArtifact, *rootfsmanifest.Manifest, error) {
	artifactID := strings.TrimSpace(c.Query("artifact_id"))
	if artifactID == "" {
		return nil, nil, refuse(http.StatusBadRequest, "artifact_id is required")
	}
	record, err := h.LookupArtifact(c.Request.Context(), artifactID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, refuse(http.StatusNotFound, "artifact "+artifactID+" not found")
		}
		return nil, nil, err
	}
	if record.DownloadToken != "" && subtle.ConstantTimeCompare([]byte(downloadToken(c)), []byte(record.DownloadToken)) != 1 {
		return nil, nil, refuse(http.StatusForbidden, "invalid artifact token")
	}
	if !strings.EqualFold(strings.TrimSpace(record.RootfsFormat), templatecenter.RootfsFormatEROFS) {
		return nil, nil, refuse(http.StatusNotFound, "artifact "+artifactID+" is not a layered EROFS artifact")
	}
	m, err := rootfsmanifest.Parse([]byte(record.RootfsManifest))
	if err != nil {
		return nil, nil, refuse(http.StatusNotFound, "artifact "+artifactID+" has no usable rootfs manifest: "+err.Error())
	}
	return record, m, nil
}

// fail answers a refused or failed request and records it on the request
// trace.
func fail(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	var refused *errDownload
	if errors.As(err, &refused) {
		status = refused.status
	} else {
		log.G(c.Request.Context()).Warnf("rootfs download %s: %v", c.Request.URL.Path, err)
	}
	setRetCode(c, status)
	c.String(status, err.Error())
	c.Abort()
}

func setRetCode(c *gin.Context, status int) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	if rt == nil {
		return
	}
	switch {
	case status < http.StatusBadRequest:
		rt.RetCode = int64(errorcode.ErrorCode_Success)
	case status == http.StatusNotFound:
		rt.RetCode = int64(errorcode.ErrorCode_NotFound)
	case status == http.StatusBadRequest || status == http.StatusForbidden:
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
	default:
		rt.RetCode = int64(errorcode.ErrorCode_MasterInternalError)
	}
}

// serveManifest answers with the canonical encoding of the artifact's
// manifest and its digest.
func (h *Handler) serveManifest(c *gin.Context) {
	record, m, err := h.authorize(c)
	if err != nil {
		fail(c, err)
		return
	}
	encoded, err := m.Marshal()
	if err != nil {
		fail(c, err)
		return
	}
	digest, err := m.Digest()
	if err != nil {
		fail(c, err)
		return
	}
	c.Header("X-Cube-Artifact-Id", record.ArtifactID)
	c.Header(rootfsmanifest.ManifestDigestHeader, digest)
	c.Header("ETag", strconv.Quote(digest))
	c.Header("Cache-Control", "no-store")
	setRetCode(c, http.StatusOK)
	if c.Request.Method == http.MethodHead {
		c.Header("Content-Type", "application/json")
		c.Header("Content-Length", strconv.Itoa(len(encoded)))
		c.Status(http.StatusOK)
		return
	}
	c.Data(http.StatusOK, "application/json", encoded)
}

// serveObject hands out one stored object of the artifact, named by its
// object key, which must be one the artifact's manifest lists.
func (h *Handler) serveObject(c *gin.Context) {
	record, m, err := h.authorize(c)
	if err != nil {
		fail(c, err)
		return
	}
	key := strings.TrimSpace(c.Query("key"))
	if key == "" {
		fail(c, refuse(http.StatusBadRequest, "key is required"))
		return
	}
	if !manifestHasObject(m, key) {
		fail(c, refuse(http.StatusNotFound, "object "+key+" is not part of artifact "+record.ArtifactID))
		return
	}
	var store ObjectStore
	if h.Store != nil {
		store = h.Store()
	}
	if store == nil {
		fail(c, refuse(http.StatusServiceUnavailable, "CubeTemplateCenter has no artifact object store configured"))
		return
	}
	c.Header("X-Cube-Artifact-Id", record.ArtifactID)
	if h.redirectAllowed(c, record, store) {
		location, err := h.Presign(c.Request.Context(), key)
		if err == nil && location != "" {
			c.Header("Cache-Control", "no-store")
			setRetCode(c, http.StatusTemporaryRedirect)
			c.Redirect(http.StatusTemporaryRedirect, location)
			return
		}
		if err == nil {
			err = errors.New("the store signed no URL")
		}
		log.G(c.Request.Context()).Warnf("rootfs object %s of artifact %s: presign failed, streaming it instead: %v",
			key, record.ArtifactID, err)
	}
	h.streamObject(c, store, record, key)
}

// redirectAllowed reports whether the object may be answered with a
// redirect to the object store: the request is a GET (a HEAD is always
// answered here, from the store's Stat), the store is s3, the artifact was
// stored there, direct download is not disabled, and the node did not ask to
// be streamed.
func (h *Handler) redirectAllowed(c *gin.Context, record *models.RootfsArtifact, store ObjectStore) bool {
	if c.Request.Method != http.MethodGet || h.Presign == nil || store.BackendName() != "s3" {
		return false
	}
	if backend := strings.TrimSpace(record.StorageBackend); backend != "" && backend != "s3" {
		return false
	}
	if h.DirectDownloadDisabled != nil && h.DirectDownloadDisabled() {
		return false
	}
	if v := strings.TrimSpace(c.Query(rootfsmanifest.ObjectProxyParam)); v != "" {
		if proxy, err := strconv.ParseBool(v); err != nil || proxy {
			return false
		}
	}
	return true
}

// streamObject copies the object from the store, honouring Range requests
// when the store's reader can seek.
func (h *Handler) streamObject(c *gin.Context, store ObjectStore, record *models.RootfsArtifact, key string) {
	ctx := c.Request.Context()
	if c.Request.Method == http.MethodHead {
		info, err := store.StatKey(ctx, key)
		if err != nil {
			fail(c, storeError(err, key))
			return
		}
		c.Header("Content-Type", "application/zstd")
		c.Header("Accept-Ranges", "bytes")
		c.Header("Content-Length", strconv.FormatInt(info.Size, 10))
		setRetCode(c, http.StatusOK)
		c.Status(http.StatusOK)
		return
	}
	obj, err := store.GetKey(ctx, key)
	if err != nil {
		fail(c, storeError(err, key))
		return
	}
	defer obj.Body.Close()
	c.Header("Content-Type", "application/zstd")
	setRetCode(c, http.StatusOK)
	if rs, ok := obj.Body.(io.ReadSeeker); ok {
		http.ServeContent(c.Writer, c.Request, "", obj.LastModified, rs)
		return
	}
	if obj.Size >= 0 {
		c.Header("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, obj.Body); err != nil {
		log.G(ctx).Warnf("rootfs object %s of artifact %s: stream failed: %v", key, record.ArtifactID, err)
		setRetCode(c, http.StatusInternalServerError)
	}
}

func storeError(err error, key string) error {
	if blobstore.IsNotExist(err) {
		return refuse(http.StatusNotFound, "object "+key+" is missing from the artifact store")
	}
	return refuse(http.StatusBadGateway, "read object "+key+": "+err.Error())
}

// manifestHasObject reports whether key is the object key of a blob of m.
func manifestHasObject(m *rootfsmanifest.Manifest, key string) bool {
	for _, e := range m.Extents() {
		if e.Blob.ObjectKey == key {
			return true
		}
	}
	return false
}
