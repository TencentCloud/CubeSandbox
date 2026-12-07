// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/plugin"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"gorm.io/gorm"
)

const (
	volumeContentSignTimeout     = 30 * time.Second
	volumeContentMaxContinuation = 1024
)

// volumeContentSigners caps concurrent plugin forks, including on a
// deployment without API authentication or rate limits.
var volumeContentSigners = make(chan struct{}, 32)

type volumeContentReq struct {
	Op           string `json:"op"`
	Path         string `json:"path"`
	Recursive    bool   `json:"recursive,omitempty"`
	Continuation string `json:"continuation,omitempty"`
}

type volumeContentRes struct {
	Ret *types.Ret `json:"ret,omitempty"`
	*plugin.ContentURLs
}

// handleVolumeContentURL implements POST /cube/volume/{id}/content-url. It
// returns presigned object-store URLs; file bytes never pass through here.
func handleVolumeContentURL(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	fail := func(code errorcode.ErrorCode, msg string) {
		common.WriteAPI(c, &volumeContentRes{Ret: volErr(rt, code, msg)})
	}
	var req volumeContentReq
	if err := common.GetBodyReq(c.Request, &req); err != nil {
		fail(errorcode.ErrorCode_MasterParamsError, "invalid request")
		return
	}
	rel, ok := volumeContentPath(req.Path)
	switch {
	case req.Op != "read" && req.Op != "stat" && req.Op != "list":
		fail(errorcode.ErrorCode_MasterParamsError, "op must be read, stat or list")
		return
	case !ok:
		fail(errorcode.ErrorCode_MasterParamsError, "invalid path")
		return
	case req.Op == "read" && rel == "":
		fail(errorcode.ErrorCode_MasterParamsError, "path is a directory")
		return
	case len(req.Continuation) > volumeContentMaxContinuation || strings.ContainsRune(req.Continuation, 0):
		fail(errorcode.ErrorCode_MasterParamsError, "invalid continuation")
		return
	}

	volumeID := c.Param("volume_id")
	var record models.VolumeRecord
	err := volumeDB().WithContext(c.Request.Context()).Where("volume_id = ?", volumeID).First(&record).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && record.Deleting):
		fail(errorcode.ErrorCode_NotFound, "volume not found: "+volumeID)
		return
	case err != nil:
		fail(errorcode.ErrorCode_DBError, "db error: "+err.Error())
		return
	}
	p, _ := plugin.Get(record.Driver)
	signer, ok := p.(plugin.ContentSigner)
	if !ok {
		fail(errorcode.ErrorCode_NotImplemented, "volume driver "+record.Driver+" does not support content access")
		return
	}

	select {
	case volumeContentSigners <- struct{}{}:
		defer func() { <-volumeContentSigners }()
	default:
		fail(errorcode.ErrorCode_TooManyRequests, "too many concurrent volume content requests")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), volumeContentSignTimeout)
	defer cancel()
	signed, err := signer.SignContent(ctx, record.VolumeID, record.PrivateData, plugin.ContentRequest{
		Op: req.Op, Path: rel, Recursive: req.Recursive, Continuation: req.Continuation,
	})
	if err == nil {
		err = checkContentURLs(signed, req.Op, rel)
	}
	if errors.Is(err, plugin.ErrContentUnsupported) {
		fail(errorcode.ErrorCode_NotImplemented, "volume driver "+record.Driver+" does not support content access")
		return
	}
	if err != nil {
		fail(errorcode.ErrorCode_MasterInternalError, "sign volume content: "+err.Error())
		return
	}
	log.G(c.Request.Context()).Infof("volume content url issued volume=%s op=%s expires_at=%d", volumeID, req.Op, signed.ExpiresAt)
	c.Header("Cache-Control", "no-store")
	rt.RetCode = 0
	common.WriteAPI(c, &volumeContentRes{Ret: retOK(), ContentURLs: signed})
}

func checkContentURLs(s *plugin.ContentURLs, op, rel string) error {
	if s.ExpiresAt <= time.Now().Unix() {
		return errors.New("plugin returned expired URLs")
	}
	want := map[string][]string{"read": {"file"}, "stat": {"file", "dir", "list"}, "list": {"list"}}[op]
	if op == "stat" && rel == "" {
		want = []string{"dir"}
	}
	for _, name := range want {
		u, err := url.Parse(s.URLs[name])
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return errors.New("plugin returned no valid " + name + " URL")
		}
	}
	if op == "list" && s.Prefix == "" {
		return errors.New("plugin returned no list prefix")
	}
	return nil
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
