// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/plugin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	"gorm.io/gorm"
)

var volumePublisher webhook.PublisherHolder

// SetVolumeWebhookPublisher installs the publisher the volume handlers use.
func SetVolumeWebhookPublisher(p webhook.Publisher) { volumePublisher.Set(p) }

// publishVolumeLifecycle is best effort: a webhook never changes the API result.
func publishVolumeLifecycle(ctx context.Context, kind, volumeID, driver string) {
	if !volumePublisher.EnabledFor(kind) {
		return
	}
	volumePublisher.PublishVolumeContext(ctx, kind, volumeID, webhook.PrepareVolumeLifecycle(driver))
}

// volumeDB returns the GORM handle used by volume handlers.
// Tests override this to inject an in-memory database without touching the
// process-global dao.Default().
//
// volumeDB must NOT be swapped concurrently: callers of newVolumeTestEngine
// must not call t.Parallel() on any test that uses it.
var volumeDB = func() *gorm.DB { return dao.Default() }

// ─── Request / response types ───────────────────────────────────────────────

// CreateVolumeReq is the JSON body expected by POST /cube/volume.
type CreateVolumeReq struct {
	// Name is the human-readable label for the new volume. Required.
	Name string `json:"name"`
	// Driver is the plugin name to use (e.g. "cos"). Optional;
	// defaults to the first registered plugin when empty.
	Driver string `json:"driver,omitempty"`
	// PrivateData is opaque caller input forwarded to the Create hook only.
	// Later operations use the state returned by the plugin, which may be empty.
	PrivateData string `json:"private_data,omitempty"`
}

// VolumeItem is the serialised form of a volume returned to the caller.
type VolumeItem struct {
	VolumeID  string `json:"volumeID"`
	Name      string `json:"name"`
	Driver    string `json:"driver"`
	Token     string `json:"token,omitempty"`
	RefCount  int64  `json:"refCount"`
	CreatedAt int64  `json:"createdAt"`
}

// listVolumesRes is the response body for GET /cube/volume.
type listVolumesRes struct {
	Ret     *types.Ret   `json:"ret,omitempty"`
	Volumes []VolumeItem `json:"volumes"`
}

// singleVolumeRes is the response body for POST /cube/volume.
type singleVolumeRes struct {
	Ret    *types.Ret  `json:"ret,omitempty"`
	Volume *VolumeItem `json:"volume,omitempty"`
}

type volumeDetail struct {
	VolumeItem
	InFlightCreates int64 `json:"in_flight_creates"`
	Deleting        bool  `json:"deleting"`
}

// getVolumeRes adds admission diagnostics only to GET /cube/volume/{id}.
type getVolumeRes struct {
	Ret    *types.Ret    `json:"ret,omitempty"`
	Volume *volumeDetail `json:"volume,omitempty"`
}

// deleteVolumeRes is the response body for DELETE /cube/volume/{id}.
type deleteVolumeRes struct {
	Ret      *types.Ret `json:"ret,omitempty"`
	VolumeID string     `json:"volumeID,omitempty"`
}

// ─── Helpers ────────────────────────────────────────────────────────────────

func retOK() *types.Ret { return &types.Ret{RetCode: 0, RetMsg: "ok"} }

// volErr builds an error Ret using a standard errorcode and records the same
// code on the request trace, so CubeAPI can map it to the correct HTTP status
// (e.g. NotFound→404, Conflict→409, MasterParamsError→400) instead of treating
// every failure as an internal error.
func volErr(rt *CubeLog.RequestTrace, code errorcode.ErrorCode, msg string) *types.Ret {
	rt.RetCode = int64(code)
	return &types.Ret{RetCode: int(code), RetMsg: msg}
}

// volumeItemFromRecord converts a DB row to the wire type.
// PrivateData is intentionally omitted: it is plugin-internal state and must
// not appear on the Volume HTTP/SDK response.
func volumeItemFromRecord(r *models.VolumeRecord) VolumeItem {
	return VolumeItem{
		VolumeID:  r.VolumeID,
		Name:      r.Name,
		Driver:    r.Driver,
		Token:     r.Token,
		RefCount:  max(r.RefCount, 0),
		CreatedAt: r.CreatedAt.Unix(),
	}
}

// validatePluginPrivateData validates caller input before reservation and
// plugin state before persistence, independent of Controller transport: a
// later Node hook may use binary argv.
func validatePluginPrivateData(privateData string) error {
	if len(privateData) > models.MaxPrivateDataLen {
		return fmt.Errorf("private_data exceeds max length %d", models.MaxPrivateDataLen)
	}
	if !utf8.ValidString(privateData) {
		return errors.New("private_data must be valid UTF-8")
	}
	if strings.ContainsRune(privateData, '\x00') {
		return errors.New("private_data must not contain NUL")
	}
	for _, r := range privateData {
		if r > 0xffff {
			return errors.New("private_data must not contain characters outside the BMP")
		}
	}
	return nil
}

// rollbackCreatedVolume keeps cleanup best effort. Never log the returned
// state or the raw plugin error, which may itself contain that state.
func rollbackCreatedVolume(ctx context.Context, p plugin.ControllerPlugin, volumeID, privateData, phase string) {
	if err := p.Destroy(ctx, volumeID, privateData); err != nil {
		class := "plugin_failure"
		if errors.Is(err, context.Canceled) {
			class = "canceled"
		} else if errors.Is(err, context.DeadlineExceeded) {
			class = "timeout"
		}
		log.G(ctx).WithFields(map[string]interface{}{
			"volume_id":   volumeID,
			"driver":      p.Name(),
			"phase":       phase,
			"error_class": class,
		}).Error("volume create rollback cleanup failed; backend resources may remain")
	}
}

// ─── Handlers ───────────────────────────────────────────────────────────────

// handleListVolumes implements GET /cube/volume
func handleListVolumes(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	var records []models.VolumeRecord
	if err := volumeDB().
		WithContext(c.Request.Context()).
		Find(&records).Error; err != nil {
		common.WriteAPI(c, &listVolumesRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error()), Volumes: []VolumeItem{}})
		return
	}
	items := make([]VolumeItem, 0, len(records))
	for i := range records {
		items = append(items, volumeItemFromRecord(&records[i]))
	}
	rt.RetCode = 0
	common.WriteAPI(c, &listVolumesRes{Ret: retOK(), Volumes: items})
}

// handleCreateVolume implements POST /cube/volume
// private_data content validation failures use HTTP 400 with the existing
// parameter-error envelope; other responses retain their legacy status.
func handleCreateVolume(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	var req CreateVolumeReq
	if err := common.GetBodyReq(c.Request, &req); err != nil {
		// Parser errors can include request excerpts containing private_data.
		common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "invalid request")})
		return
	}
	if err := validatePluginPrivateData(req.PrivateData); err != nil {
		common.WriteResponse(c.Writer, http.StatusBadRequest, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, err.Error())})
		return
	}

	// Unify name and volume_id:
	// - If caller supplies a name, use it as both the human label AND the stable ID.
	// - If caller omits a name, generate a UUIDv4 and use it for both fields.
	// This ensures VolumeSpec.name (forwarded to CubeMaster during sandbox create)
	// can be used directly as the volume_id lookup key.
	req.Name = strings.TrimSpace(req.Name)
	var volumeID string
	if req.Name == "" {
		generated := uuid.New().String()
		volumeID = generated
		req.Name = generated
	} else if len(req.Name) > models.MaxVolumeNameLen {
		common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, fmt.Sprintf(
			"volume name exceeds max length %d", models.MaxVolumeNameLen,
		))})
		return
	} else if !isValidVolumeName(req.Name) {
		common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError,
			"volume name must match ^[a-zA-Z0-9_-]+$")})
		return
	} else {
		volumeID = req.Name
	}

	if req.Driver == "" {
		p, ok := plugin.First()
		if !ok {
			common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterInternalError, "no volume plugin registered")})
			return
		}
		req.Driver = p.Name()
	}

	p, ok := plugin.Get(req.Driver)
	if !ok {
		common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "unknown driver: "+req.Driver)})
		return
	}

	// Reserve the DB row first so concurrent creates for the same name/id are
	// decided by UNIQUE(volume_id)/UNIQUE(name). Only the winner may call the
	// plugin; losers must NOT Destroy — the backend belongs to the winner.
	record := &models.VolumeRecord{
		VolumeID: volumeID,
		Name:     req.Name,
		Driver:   req.Driver,
	}
	if err := volumeDB().WithContext(c.Request.Context()).Create(record).Error; err != nil {
		if isDuplicateKey(err) {
			common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_Conflict, "volume already exists: "+volumeID)})
			return
		}
		common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db create error: "+err.Error())})
		return
	}

	info, err := p.Create(c.Request.Context(), volumeID, req.Name, req.PrivateData)
	if err != nil {
		_ = volumeDB().WithContext(c.Request.Context()).
			Where("volume_id = ?", volumeID).
			Delete(&models.VolumeRecord{}).Error
		code := errorcode.ErrorCode_MasterInternalError
		var invalidArgument *plugin.InvalidArgumentError
		if errors.As(err, &invalidArgument) {
			code = errorcode.ErrorCode_MasterParamsError
		}
		common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, code, "plugin create error: "+err.Error())})
		return
	}

	if err := validatePluginPrivateData(info.PrivateData); err != nil {
		rollbackCreatedVolume(c.Request.Context(), p, volumeID, info.PrivateData, "invalid_plugin_state")
		_ = volumeDB().WithContext(c.Request.Context()).
			Where("volume_id = ?", volumeID).
			Delete(&models.VolumeRecord{}).Error
		common.WriteResponse(c.Writer, http.StatusBadRequest, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, err.Error())})
		return
	}

	updates := map[string]any{}
	if info.Token != "" {
		record.Token = info.Token
		updates["token"] = info.Token
	}
	if info.PrivateData != "" {
		record.PrivateData = info.PrivateData
		updates["private_data"] = info.PrivateData
	}
	if len(updates) > 0 {
		if err := volumeDB().WithContext(c.Request.Context()).
			Model(record).
			Updates(updates).Error; err != nil {
			rollbackCreatedVolume(c.Request.Context(), p, volumeID, info.PrivateData, "db_update_failed")
			_ = volumeDB().WithContext(c.Request.Context()).
				Where("volume_id = ?", volumeID).
				Delete(&models.VolumeRecord{}).Error
			common.WriteAPI(c, &singleVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db update volume fields error: "+err.Error())})
			return
		}
	}

	item := volumeItemFromRecord(record)
	publishVolumeLifecycle(c.Request.Context(), webhook.TypeVolumeCreated, volumeID, req.Driver)
	rt.RetCode = 0
	common.WriteAPI(c, &singleVolumeRes{Ret: retOK(), Volume: &item})
}

// handleGetVolume implements GET /cube/volume/{id}
func handleGetVolume(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	volumeID := c.Param("volume_id")
	if volumeID == "" {
		common.WriteAPI(c, &getVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "volumeID is required")})
		return
	}

	var record models.VolumeRecord
	err := volumeDB().
		WithContext(c.Request.Context()).
		Where("volume_id = ?", volumeID).
		First(&record).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.WriteAPI(c, &getVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_NotFound, "volume not found: "+volumeID)})
			return
		}
		common.WriteAPI(c, &getVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error())})
		return
	}

	rt.RetCode = 0
	common.WriteAPI(c, &getVolumeRes{Ret: retOK(), Volume: &volumeDetail{
		VolumeItem:      volumeItemFromRecord(&record),
		InFlightCreates: record.InFlightCreates,
		Deleting:        record.Deleting,
	}})
}

// handleDeleteVolume implements DELETE /cube/volume/{id}
func handleDeleteVolume(c *gin.Context) {
	rt := CubeLog.GetTraceInfo(c.Request.Context())
	volumeID := c.Param("volume_id")
	if volumeID == "" {
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "volumeID is required")})
		return
	}

	var record models.VolumeRecord
	err := volumeDB().
		WithContext(c.Request.Context()).
		Where("volume_id = ?", volumeID).
		First(&record).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_NotFound, "volume not found: "+volumeID)})
			return
		}
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error())})
		return
	}

	// Validate the driver before taking ownership of the destructive operation.
	p, ok := plugin.Get(record.Driver)
	if !ok {
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterParamsError, "unknown driver: "+record.Driver)})
		return
	}
	record, err = admission.BeginDelete(c.Request.Context(), volumeDB(), record.ID)
	switch {
	case errors.Is(err, admission.ErrBusy):
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_Conflict, err.Error())})
		return
	case errors.Is(err, gorm.ErrRecordNotFound):
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_NotFound, "volume not found: "+volumeID)})
		return
	case err != nil:
		log.G(c.Request.Context()).Errorf("volume delete claim failed volume_id=%s", volumeID)
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db error: "+err.Error())})
		return
	}

	serverCtx := context.WithoutCancel(c.Request.Context())
	pluginBudget := 360 * time.Second
	if cfg := config.GetConfig(); cfg != nil && cfg.Common != nil && cfg.Common.WriteTimeout > 0 {
		pluginBudget = time.Duration(cfg.Common.WriteTimeout) * time.Second
	}
	pluginCtx, cancelPlugin := context.WithTimeout(serverCtx, pluginBudget)
	destroyErr := p.Destroy(pluginCtx, volumeID, record.PrivateData)
	cancelPlugin()

	ctx, cancel := context.WithTimeout(serverCtx, 2*time.Second)
	defer cancel()
	if destroyErr != nil {
		var notStarted *plugin.NotStartedError
		unstarted := errors.As(destroyErr, &notStarted)
		if unstarted || errors.Is(destroyErr, plugin.ErrDestroyRetryable) {
			// An unstarted retry cannot reopen a partially deleted volume.
			keepDeleting := record.Deleting || !unstarted
			dbErr := volumeDB().WithContext(ctx).Model(&record).
				Where("deleting = ? AND delete_retryable = ?", true, false).
				UpdateColumns(map[string]any{"deleting": keepDeleting, "delete_retryable": keepDeleting}).Error
			if dbErr != nil {
				log.G(ctx).Errorf("volume delete claim release failed volume_id=%s", volumeID)
				common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "release volume delete claim: "+dbErr.Error())})
				return
			}
		} else {
			log.G(ctx).Errorf("volume plugin destroy outcome unknown volume_id=%s", volumeID)
		}
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_MasterInternalError, "plugin destroy error: "+destroyErr.Error())})
		return
	}

	// The backend succeeded. Retrying the delete of this exact SQL row is safe.
	db := volumeDB().WithContext(ctx)
	deleteRow := func() error { return db.Where("deleting = ?", true).Delete(&record).Error }
	dbErr := deleteRow()
	for range 2 {
		if dbErr == nil || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
			dbErr = deleteRow()
		}
	}
	if dbErr != nil {
		log.G(ctx).Errorf("volume delete row settlement failed volume_id=%s", volumeID)
		common.WriteAPI(c, &deleteVolumeRes{Ret: volErr(rt, errorcode.ErrorCode_DBError, "db delete error: "+dbErr.Error())})
		return
	}

	publishVolumeLifecycle(c.Request.Context(), webhook.TypeVolumeDeleted, volumeID, record.Driver)
	rt.RetCode = 0
	common.WriteAPI(c, &deleteVolumeRes{Ret: retOK(), VolumeID: volumeID})
}

// isValidVolumeName matches CubeAPI's NewVolume::name_is_valid:
// non-empty names must be ^[a-zA-Z0-9_-]+$ (length checked separately).
func isValidVolumeName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return name != ""
}

// isDuplicateKey reports whether err is a unique-constraint violation from
// MySQL (1062) / PostgreSQL / GORM's ErrDuplicatedKey.
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "1062") ||
		strings.Contains(msg, "Duplicate entry") ||
		strings.Contains(msg, "UNIQUE constraint") ||
		strings.Contains(msg, "duplicate key")
}
