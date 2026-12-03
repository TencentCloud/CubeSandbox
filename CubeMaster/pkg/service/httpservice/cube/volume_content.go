// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"gorm.io/gorm"
)

const (
	volumeContentTokenTTL = time.Hour
	volumeContentMaxDepth = 3
	// volumeContentMaxEntries bounds what one listing holds in CubeMaster's
	// memory; the E2B listing has no pagination.
	volumeContentMaxEntries = 10000
	// volumeContentIdleTimeout bounds each write of a download instead of the
	// server-wide write timeout, which would cut off large files.
	volumeContentIdleTimeout = time.Minute
	// volumePrincipalHeader carries the caller identity CubeAPI derived from
	// its own authentication. It is recorded in the token, never trusted for
	// access decisions on its own.
	volumePrincipalHeader = "X-Cube-Volume-Principal"
)

var (
	errVolumeContentNotFound    = errors.New("path not found")
	errVolumeContentNotDir      = errors.New("path is not a directory")
	errVolumeContentTooMany     = errors.New("directory listing exceeds 10000 entries; list a narrower path or a lower depth")
	errVolumeContentUnsupported = errors.New("volume content is not supported for this volume")
)

// VolumeEntryStat is the E2B volume content entry.
type VolumeEntryStat struct {
	Name  string    `json:"name"`
	Type  string    `json:"type"`
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	Mode  uint32    `json:"mode"`
	UID   uint32    `json:"uid"`
	GID   uint32    `json:"gid"`
	Atime time.Time `json:"atime"`
	Mtime time.Time `json:"mtime"`
	Ctime time.Time `json:"ctime"`
}

// contentBackend reads files of one volume. Paths are volume-relative and
// already normalized; "" is the volume root.
type contentBackend interface {
	Open(ctx context.Context, path string) (io.ReadCloser, int64, error)
	Stat(ctx context.Context, path string) (VolumeEntryStat, error)
	List(ctx context.Context, path string, depth int) ([]VolumeEntryStat, error)
}

// contentBackendFor maps a volume to the storage that holds its files.
var contentBackendFor = func(rec *models.VolumeRecord) (contentBackend, error) {
	if rec.Driver == "s3" {
		return newS3fsBackend(rec)
	}
	return nil, errVolumeContentUnsupported
}

func volumeContentKey() []byte {
	secret := strings.TrimSpace(os.Getenv(constants.TemplateCallbackTokenEnv))
	if secret == "" {
		return nil
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("cube-volume-content-v1"))
	return m.Sum(nil)
}

func volumeContentMAC(key []byte, payload string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// The token binds the volume's row ID as well as its name: names can be
// reused after a delete, row IDs cannot.
func signVolumeContentToken(key []byte, volumeID string, rowID uint, principal string, exp time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(strings.Join([]string{
		volumeID, strconv.FormatUint(uint64(rowID), 10), principal, strconv.FormatInt(exp.Unix(), 10)}, "\n")))
	return payload + "." + volumeContentMAC(key, payload)
}

func verifyVolumeContentToken(key []byte, token, volumeID string, now time.Time) (uint, string, bool) {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(volumeContentMAC(key, payload))) {
		return 0, "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return 0, "", false
	}
	parts := strings.Split(string(raw), "\n")
	if len(parts) != 4 || parts[0] != volumeID {
		return 0, "", false
	}
	rowID, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0, "", false
	}
	exp, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || now.Unix() >= exp {
		return 0, "", false
	}
	return uint(rowID), parts[2], true
}

// issueVolumeContentToken returns the token for VolumeAndToken.token, or ""
// when CubeMaster has no signing secret.
func issueVolumeContentToken(c *gin.Context, rec *models.VolumeRecord) string {
	key := volumeContentKey()
	if key == nil {
		log.G(c.Request.Context()).Warnf("volume content token not issued for %s: %s is not set", rec.VolumeID, constants.TemplateCallbackTokenEnv)
		return ""
	}
	principal := strings.TrimSpace(c.GetHeader(volumePrincipalHeader))
	if principal == "" || len(principal) > 128 {
		principal = "anonymous"
	}
	exp := time.Now().Add(volumeContentTokenTTL)
	log.G(c.Request.Context()).Infof("volume content token issued volume=%s principal=%s expires_at=%d", rec.VolumeID, principal, exp.Unix())
	return signVolumeContentToken(key, rec.VolumeID, rec.ID, principal, exp)
}

// authorizeVolumeContent is the single access check for volume content. It
// only requires the volume to exist; per-owner checks belong here once
// volumes record an owner.
func authorizeVolumeContent(ctx context.Context, principal, volumeID string) (*models.VolumeRecord, error) {
	var rec models.VolumeRecord
	if err := volumeDB().WithContext(ctx).Where("volume_id = ?", volumeID).First(&rec).Error; err != nil {
		return nil, err
	}
	if rec.Deleting {
		return nil, gorm.ErrRecordNotFound
	}
	return &rec, nil
}

// volumeContentPath turns an E2B path into a volume-relative one. A leading
// "/" is the volume root; ".", "..", empty segments, NUL and backslashes are
// rejected so a path can never leave the volume.
func volumeContentPath(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	p := strings.TrimSuffix(strings.TrimPrefix(raw, "/"), "/")
	if p == "" {
		return "", true
	}
	if strings.ContainsAny(p, "\\\x00") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return p, true
}

func volumeContentError(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, gin.H{"code": strconv.Itoa(status), "message": msg})
}

func handleVolumeContent(op string) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		volumeID := c.Param("volume_id")
		c.Header("Cache-Control", "no-store")
		key := volumeContentKey()
		if key == nil {
			volumeContentError(c, http.StatusServiceUnavailable, "volume content is not configured")
			return
		}
		token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		var rowID uint
		var principal string
		if ok {
			rowID, principal, ok = verifyVolumeContentToken(key, token, volumeID, time.Now())
		}
		if !ok {
			volumeContentError(c, http.StatusUnauthorized, "invalid or expired volume token")
			return
		}
		rec, err := authorizeVolumeContent(ctx, principal, volumeID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			volumeContentError(c, http.StatusNotFound, "volume not found")
			return
		}
		if err != nil {
			log.G(ctx).Errorf("volume content: load volume %s: %v", volumeID, err)
			volumeContentError(c, http.StatusInternalServerError, "volume lookup failed")
			return
		}
		if rec.ID != rowID {
			volumeContentError(c, http.StatusUnauthorized, "invalid or expired volume token")
			return
		}
		backend, err := contentBackendFor(rec)
		if errors.Is(err, errVolumeContentUnsupported) {
			volumeContentError(c, http.StatusNotImplemented, err.Error())
			return
		}
		if err != nil {
			log.G(ctx).Errorf("volume content: backend for %s: %v", volumeID, err)
			volumeContentError(c, http.StatusInternalServerError, "volume storage error")
			return
		}
		path, ok := volumeContentPath(c.Query("path"))
		if !ok {
			volumeContentError(c, http.StatusBadRequest, "invalid path")
			return
		}

		switch op {
		case "file":
			rc, size, err := backend.Open(ctx, path)
			if err != nil {
				writeVolumeContentErr(c, volumeID, err)
				return
			}
			defer rc.Close()
			c.Header("Content-Type", "application/octet-stream")
			c.Header("Content-Length", strconv.FormatInt(size, 10))
			c.Status(http.StatusOK)
			_, _ = io.Copy(idleDeadlineWriter{c.Writer, http.NewResponseController(c.Writer)}, rc)
		case "path":
			st, err := backend.Stat(ctx, path)
			if err != nil {
				writeVolumeContentErr(c, volumeID, err)
				return
			}
			c.JSON(http.StatusOK, st)
		case "dir":
			depth := 1
			if raw := c.Query("depth"); raw != "" {
				if depth, err = strconv.Atoi(raw); err != nil || depth < 1 || depth > volumeContentMaxDepth {
					volumeContentError(c, http.StatusBadRequest, "depth must be between 1 and "+strconv.Itoa(volumeContentMaxDepth))
					return
				}
			}
			entries, err := backend.List(ctx, path, depth)
			if err != nil {
				writeVolumeContentErr(c, volumeID, err)
				return
			}
			c.JSON(http.StatusOK, entries)
		}
	}
}

func writeVolumeContentErr(c *gin.Context, volumeID string, err error) {
	switch {
	case errors.Is(err, errVolumeContentNotFound):
		volumeContentError(c, http.StatusNotFound, errVolumeContentNotFound.Error())
	case errors.Is(err, errVolumeContentNotDir), errors.Is(err, errVolumeContentTooMany):
		volumeContentError(c, http.StatusBadRequest, err.Error())
	default:
		log.G(c.Request.Context()).Errorf("volume content: storage error for %s: %v", volumeID, err)
		volumeContentError(c, http.StatusBadGateway, "volume storage error")
	}
}

// idleDeadlineWriter pushes the write deadline forward on every write, so a
// download may take as long as it needs while a stalled client is dropped.
type idleDeadlineWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (w idleDeadlineWriter) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(volumeContentIdleTimeout))
	return w.w.Write(p)
}
