// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package webhook

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
)

// Common identity strings are bounded separately from lifecycle field budgets.
const maxStringBytes = 4096

// CaptureInput contains values already available at the success boundary.
// The caller supplies the event identity and occurrence time at that boundary.
type CaptureInput struct {
	ID          uuid.UUID
	Type        string
	Origin      Origin
	SandboxID   string
	TemplateID  string
	SnapshotID  string
	VolumeID    string
	ExecutionID string
	BuildID     string
	TeamID      string
	OccurredAt  time.Time
	Fields      LifecycleFields
}

// CapturedEvent owns a value snapshot; no mutable input is exposed.
type CapturedEvent struct {
	input CaptureInput
}

func validateCapture(in CaptureInput) error {
	// Check size before scanning strings, including whitespace validation.
	for _, s := range []string{
		in.Type, string(in.Origin), in.SandboxID, in.TemplateID,
		in.SnapshotID, in.VolumeID, in.ExecutionID, in.BuildID, in.TeamID,
	} {
		if len(s) > maxStringBytes {
			return ErrCaptureTooLarge
		}
	}
	if err := validateFields(in.Fields); err != nil {
		return err
	}
	if in.ID == uuid.Nil || in.OccurredAt.IsZero() {
		return ErrInvalidEvent
	}
	// Each category requires its own identifying id: a template event has no
	// sandbox, a snapshot event has no template of its own, and a volume event
	// carries only volume_id.
	switch categoryOf(in.Type) {
	case constants.WebhookCategorySandbox:
		if strings.TrimSpace(in.SandboxID) == "" {
			return ErrInvalidEvent
		}
	case constants.WebhookCategoryTemplate:
		if strings.TrimSpace(in.TemplateID) == "" {
			return ErrInvalidEvent
		}
	case constants.WebhookCategorySnapshot:
		if strings.TrimSpace(in.SnapshotID) == "" {
			return ErrInvalidEvent
		}
	case constants.WebhookCategoryVolume:
		if strings.TrimSpace(in.VolumeID) == "" {
			return ErrInvalidEvent
		}
	default:
		return ErrInvalidEvent
	}
	if !in.Origin.Allows(in.Type) {
		return ErrSuppressed
	}
	return nil
}

// Capture performs bounded validation and value copying, without business
// mapping, serialization, or I/O. Oversized fields are rejected, not truncated.
func Capture(in CaptureInput) (*CapturedEvent, error) {
	if err := validateCapture(in); err != nil {
		switch err {
		case ErrCaptureTooLarge:
			captureCounters[1].Inc()
		case ErrSuppressed:
			captureCounters[2].Inc()
		default:
			captureCounters[3].Inc()
		}
		return nil, err
	}
	captureCounters[0].Inc()
	in.OccurredAt = in.OccurredAt.UTC()
	in.Type = strings.Clone(in.Type)
	in.Origin = Origin(strings.Clone(string(in.Origin)))
	in.TemplateID = strings.Clone(in.TemplateID)
	in.SnapshotID = strings.Clone(in.SnapshotID)
	in.VolumeID = strings.Clone(in.VolumeID)
	in.SandboxID = strings.Clone(in.SandboxID)
	in.ExecutionID = strings.Clone(in.ExecutionID)
	in.BuildID = strings.Clone(in.BuildID)
	in.TeamID = strings.Clone(in.TeamID)
	in.Fields = cloneFields(in.Fields)
	return &CapturedEvent{input: in}, nil
}

func (c *CapturedEvent) validate() error {
	if c == nil {
		return fmt.Errorf("%w: nil capture", ErrInvalidEvent)
	}
	return validateCapture(c.input)
}
