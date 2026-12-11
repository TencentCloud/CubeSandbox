// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

// rootfsBlobDB returns the handle the rootfs blob endpoints use; a seam so
// tests can point them at a test database.
var rootfsBlobDB = func() *gorm.DB { return templatecenter.GetDB() }

// rootfsBlobCallbackGate applies the shared-token gate of the template job
// callback to the rootfs blob endpoints and reports whether to continue.
func rootfsBlobCallbackGate(c *gin.Context) bool {
	if !templateCallbackConfigured(c) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "template callback token is not configured on CubeMaster"})
		return false
	}
	if !templateCallbackAuthorized(c) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or missing callback token"})
		return false
	}
	return true
}

func rootfsBlobErrorStatus(err error) int {
	if errors.Is(err, templatecenter.ErrInvalidRootfsBlobRequest) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// handleRootfsBlobLease looks up the layer blobs a CubeTemplateCenter build
// may reuse and holds the stored ones for it.
//
// Route: POST /internal/template/rootfs-blobs/lease
func handleRootfsBlobLease(c *gin.Context) {
	if !rootfsBlobCallbackGate(c) {
		return
	}
	var req types.RootfsBlobLeaseRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	db := rootfsBlobDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "template store is not initialized"})
		return
	}
	ttl := time.Duration(req.LeaseSeconds) * time.Second
	leases, err := templatecenter.LeaseRootfsLayerBlobs(c.Request.Context(), db, req.ConverterID, req.DiffIDs, ttl, time.Now())
	if err != nil {
		log.G(c.Request.Context()).Warnf("rootfs blob lease fail: converter_id=%s layers=%d err=%v", req.ConverterID, len(req.DiffIDs), err)
		c.JSON(rootfsBlobErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	resp := types.RootfsBlobLeaseResponse{Blobs: make([]types.RootfsBlobLeaseResult, len(leases))}
	for i, l := range leases {
		r := types.RootfsBlobLeaseResult{DiffID: l.DiffID, Status: l.Status, Revived: l.Revived}
		if l.Status == templatecenter.RootfsBlobLeaseAvailable {
			blob := l.Blob
			until := l.LeaseUntil
			r.Blob, r.LeaseUntil = &blob, &until
		}
		resp.Blobs[i] = r
	}
	c.JSON(http.StatusOK, resp)
}

// handleRootfsBlobAbandon hands the objects a failed CubeTemplateCenter build
// stored to the blob GC.
//
// Route: POST /internal/template/rootfs-blobs/abandon
func handleRootfsBlobAbandon(c *gin.Context) {
	if !rootfsBlobCallbackGate(c) {
		return
	}
	var req types.RootfsBlobAbandonRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	db := rootfsBlobDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "template store is not initialized"})
		return
	}
	blobs := make([]templatecenter.AbandonedRootfsBlob, len(req.Blobs))
	for i, b := range req.Blobs {
		blobs[i] = templatecenter.AbandonedRootfsBlob{Role: rootfsmanifest.Role(b.Role), Blob: b.Blob}
	}
	if err := templatecenter.AbandonRootfsBlobs(c.Request.Context(), db, req.ArtifactID, req.ConverterID, blobs, time.Now()); err != nil {
		log.G(c.Request.Context()).Warnf("rootfs blob abandon fail: artifact_id=%s blobs=%d err=%v", req.ArtifactID, len(req.Blobs), err)
		c.JSON(rootfsBlobErrorStatus(err), gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "recorded", "artifact_id": req.ArtifactID})
}
