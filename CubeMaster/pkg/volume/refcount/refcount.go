// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package refcount maintains the cross-node reference count stored in
// t_cube_volume.refcount.
//
// Cubelet tracks a node-local ref-count per plugin_volume (how many sandboxes
// on that node use it). Whenever the node-local reference state flips it reports
// an event to CubeMaster on the sandbox create/destroy response ext_info:
// referenced=1 when the node started referencing the volume (0→1) and
// referenced=0 when it stopped (1→0); repeat references on the same node emit
// no event. CubeMaster turns each event into a +1 / -1 adjustment here so it
// always knows how many nodes reference each volume and can refuse deletion
// while any do.
package refcount

import (
	"context"
	"encoding/json"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	"gorm.io/gorm"
)

// ExtInfoKey is the create/destroy response ext_info key under which Cubelet
// reports node-level volume ref-count transitions. It MUST match the Cubelet
// constant constants.CubeExtVolumeRefEvents.
const ExtInfoKey = "cube-volume-refcount-events"

// Event is a single node-level reference-state change for a volume.
// Referenced is 1 when the node started referencing the volume (0→1) and 0
// when it stopped (1→0). Repeat references on the same node produce no event.
type Event struct {
	VolumeID            string `json:"volume_id"`
	Referenced          int    `json:"referenced"`
	CreateReportClaimed bool   `json:"create_report_claimed,omitempty"`
}

// ReleasedVolumeIDs returns volume IDs for which the node stopped referencing
// the volume (referenced=0 / 1→0). Used as a fallback for older Pause replies.
func ReleasedVolumeIDs(extInfo map[string][]byte) []string {
	if len(extInfo) == 0 {
		return nil
	}
	raw, ok := extInfo[ExtInfoKey]
	if !ok || len(raw) == 0 {
		return nil
	}
	var events []Event
	if err := json.Unmarshal(raw, &events); err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(events))
	out := make([]string, 0, len(events))
	for _, e := range events {
		if e.VolumeID == "" || e.Referenced != 0 {
			continue
		}
		if _, ok := seen[e.VolumeID]; ok {
			continue
		}
		seen[e.VolumeID] = struct{}{}
		out = append(out, e.VolumeID)
	}
	return out
}

// ApplyFromExtInfo parses the volume reference-state events embedded in a
// Cubelet create/destroy response ext_info map and applies each one to
// t_cube_volume.refcount: referenced=1 → +1 (a node started referencing the
// volume), referenced=0 → -1 (a node stopped referencing it).
//
// Ref-count drift is not fatal to the sandbox lifecycle, so parse/DB errors are
// logged rather than returned.
func ApplyFromExtInfo(ctx context.Context, extInfo map[string][]byte) {
	events := EventsFromExtInfo(ctx, extInfo)
	if len(events) == 0 {
		return
	}
	ApplyEvents(ctx, dao.Default(), events)
}

// EventsFromExtInfo decodes and validates the events in an ext_info map.
func EventsFromExtInfo(ctx context.Context, extInfo map[string][]byte) []Event {
	if len(extInfo) == 0 {
		return nil
	}
	raw, ok := extInfo[ExtInfoKey]
	if !ok || len(raw) == 0 {
		return nil
	}
	var events []Event
	if err := json.Unmarshal(raw, &events); err != nil {
		log.G(ctx).Warnf("volume refcount: unmarshal events %q: %v", string(raw), err)
		return nil
	}
	out := events[:0]
	for _, e := range events {
		if e.VolumeID == "" {
			continue
		}
		if e.Referenced != 0 && e.Referenced != 1 {
			log.G(ctx).Warnf("volume refcount: ignoring event with invalid referenced=%d volume=%s",
				e.Referenced, e.VolumeID)
			continue
		}
		out = append(out, e)
	}
	return out
}

// ApplyEvents applies events on a caller-owned transaction, so a reclaim ack
// can delete its claim and adjust the counts atomically.
func ApplyEvents(ctx context.Context, tx *gorm.DB, events []Event) {
	if tx == nil {
		return
	}
	for _, e := range events {
		apply(ctx, tx, e)
	}
}

func apply(ctx context.Context, db *gorm.DB, event Event) {
	expr := gorm.Expr("refcount + 1")
	if event.Referenced == 0 {
		// Only a proven +1 claim can make a last detach precede its +1.
		// Legacy last detaches must also leave any early -1 balance intact.
		expr = gorm.Expr("CASE WHEN refcount > 0 OR (? AND in_flight_creates > 0) THEN refcount - 1 ELSE refcount END", event.CreateReportClaimed)
	}
	res := db.WithContext(ctx).
		Model(&models.VolumeRecord{}).
		Where("volume_id = ?", event.VolumeID).
		Update("refcount", expr)
	if res.Error != nil {
		log.G(ctx).Warnf("volume refcount: apply referenced=%d volume=%s: %v", event.Referenced, event.VolumeID, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		log.G(ctx).Warnf("volume refcount: no update for volume %s while applying referenced=%d", event.VolumeID, event.Referenced)
	}
}
