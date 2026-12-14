// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package webhook provides bounded lifecycle event publication and background
// protocol encoding. Acceptance into memory does not imply durable delivery.
package webhook

import (
	"errors"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
)

const (
	VersionV2        = "v2"
	TypeCreated      = constants.WebhookEventCreated
	TypeKilled       = constants.WebhookEventKilled
	TypePaused       = constants.WebhookEventPaused
	TypeResumed      = constants.WebhookEventResumed
	TypeUpdated      = constants.WebhookEventUpdated
	TypeCheckpointed = constants.WebhookEventCheckpointed

	// Template lifecycle events
	TypeTemplateBuildStarted   = constants.WebhookEventTemplateBuildStarted
	TypeTemplateBuildCompleted = constants.WebhookEventTemplateBuildCompleted
	TypeTemplateBuildFailed    = constants.WebhookEventTemplateBuildFailed
	TypeTemplateDeleted        = constants.WebhookEventTemplateDeleted
	// TypeTemplateMigrated is emitted when a template is redistributed
	// to a new set of nodes via the redo/migrate flow.
	TypeTemplateMigrated = constants.WebhookEventTemplateMigrated

	// Snapshot lifecycle events
	TypeSnapshotCreated  = constants.WebhookEventSnapshotCreated
	TypeSnapshotDeleted  = constants.WebhookEventSnapshotDeleted
	TypeSnapshotRollback = constants.WebhookEventSnapshotRollback

	// Volume lifecycle events. A volume is its own resource with its own id, so
	// it sits beside the sandbox and template families rather than under them.
	TypeVolumeCreated = constants.WebhookEventVolumeCreated
	TypeVolumeDeleted = constants.WebhookEventVolumeDeleted
)

// Origin identifies internal operations and is never part of the public body.
type Origin string

const (
	OriginLifecycle            Origin = "lifecycle"
	OriginResumeTimeoutRefresh Origin = "resume_timeout_refresh"
	OriginCreateFailover       Origin = "create_failover"
	OriginPauseTeardown        Origin = "pause_teardown"
)

// eventCategory is the accepted-name table shared through pkg/base/constants:
// membership, the per-subscription bound and the Is*Event predicates all
// derive from it.
var eventCategory = constants.WebhookEventCategories

// MaxEventsPerSubscription bounds one subscription's filter; subscribing to
// every supported type must be accepted.
var MaxEventsPerSubscription = len(eventCategory)

func validType(eventType string) bool {
	_, ok := eventCategory[eventType]
	return ok
}

func categoryOf(eventType string) string {
	return eventCategory[eventType]
}

// IsSandboxEvent reports whether the event type belongs to the sandbox category.
func IsSandboxEvent(eventType string) bool {
	return categoryOf(eventType) == constants.WebhookCategorySandbox
}

// IsTemplateEvent reports whether the event type belongs to the template category.
func IsTemplateEvent(eventType string) bool {
	return categoryOf(eventType) == constants.WebhookCategoryTemplate
}

// IsSnapshotEvent reports whether the event type belongs to the snapshot category.
func IsSnapshotEvent(eventType string) bool {
	return categoryOf(eventType) == constants.WebhookCategorySnapshot
}

// IsVolumeEvent reports whether the event type belongs to the volume category.
func IsVolumeEvent(eventType string) bool {
	return categoryOf(eventType) == constants.WebhookCategoryVolume
}

func (o Origin) Allows(eventType string) bool {
	return o == OriginLifecycle && validType(eventType)
}

var (
	ErrInvalidEvent    = errors.New("webhook: invalid event")
	ErrCaptureTooLarge = errors.New("webhook: capture exceeds string limit")
	ErrSuppressed      = errors.New("webhook: origin suppresses event")
)

type PublishStatus int

const (
	PublishAccepted PublishStatus = iota
	PublishDisabled
	PublishFull
	PublishStopped
	PublishInvalid
)

// PublishResult is for observation; it must not change the sandbox result.
type PublishResult struct {
	Status PublishStatus
	Err    error
}

type Publisher interface {
	TryPublish(ev *CapturedEvent) PublishResult
}
