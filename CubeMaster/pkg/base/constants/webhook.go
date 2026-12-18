// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package constants

// Webhook lifecycle event names and the resource categories they belong to.
// This package has no dependency on pkg/webhook or pkg/base/config, so both
// (and every producer) can share one table instead of repeating the list.
const (
	WebhookCategorySandbox  = "sandbox"
	WebhookCategoryTemplate = "template"
	WebhookCategorySnapshot = "snapshot"
	WebhookCategoryVolume   = "volume"
)

const (
	WebhookEventCreated      = "sandbox.lifecycle.created"
	WebhookEventKilled       = "sandbox.lifecycle.killed"
	WebhookEventPaused       = "sandbox.lifecycle.paused"
	WebhookEventResumed      = "sandbox.lifecycle.resumed"
	WebhookEventUpdated      = "sandbox.lifecycle.updated"
	WebhookEventCheckpointed = "sandbox.lifecycle.checkpointed"

	WebhookEventTemplateBuildStarted   = "template.lifecycle.build.started"
	WebhookEventTemplateBuildCompleted = "template.lifecycle.build.completed"
	WebhookEventTemplateBuildFailed    = "template.lifecycle.build.failed"
	WebhookEventTemplateDeleted        = "template.lifecycle.deleted"
	WebhookEventTemplateMigrated       = "template.lifecycle.migrated"

	WebhookEventSnapshotCreated  = "template.lifecycle.snapshot.created"
	WebhookEventSnapshotDeleted  = "template.lifecycle.snapshot.deleted"
	WebhookEventSnapshotRollback = "template.lifecycle.snapshot.rollback.completed"

	WebhookEventVolumeCreated = "volume.lifecycle.created"
	WebhookEventVolumeDeleted = "volume.lifecycle.deleted"
)

// WebhookEventCategories maps every accepted webhook event name to its
// resource category. It is the single source of truth for membership, the
// per-subscription bound and the category predicates.
var WebhookEventCategories = map[string]string{
	WebhookEventCreated:      WebhookCategorySandbox,
	WebhookEventKilled:       WebhookCategorySandbox,
	WebhookEventPaused:       WebhookCategorySandbox,
	WebhookEventResumed:      WebhookCategorySandbox,
	WebhookEventUpdated:      WebhookCategorySandbox,
	WebhookEventCheckpointed: WebhookCategorySandbox,

	WebhookEventTemplateBuildStarted:   WebhookCategoryTemplate,
	WebhookEventTemplateBuildCompleted: WebhookCategoryTemplate,
	WebhookEventTemplateBuildFailed:    WebhookCategoryTemplate,
	WebhookEventTemplateDeleted:        WebhookCategoryTemplate,
	WebhookEventTemplateMigrated:       WebhookCategoryTemplate,

	WebhookEventSnapshotCreated:  WebhookCategorySnapshot,
	WebhookEventSnapshotDeleted:  WebhookCategorySnapshot,
	WebhookEventSnapshotRollback: WebhookCategorySnapshot,

	WebhookEventVolumeCreated: WebhookCategoryVolume,
	WebhookEventVolumeDeleted: WebhookCategoryVolume,
}
