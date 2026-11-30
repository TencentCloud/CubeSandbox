// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package webhook provides bounded lifecycle event publication and background
// protocol encoding. Acceptance into memory does not imply durable delivery.
package webhook

import "errors"

const (
	VersionV2        = "v2"
	TypeCreated      = "sandbox.lifecycle.created"
	TypeKilled       = "sandbox.lifecycle.killed"
	TypePaused       = "sandbox.lifecycle.paused"
	TypeResumed      = "sandbox.lifecycle.resumed"
	TypeUpdated      = "sandbox.lifecycle.updated"
	TypeCheckpointed = "sandbox.lifecycle.checkpointed"

	// Node events are produced by CubeOps and ingested through
	// POST /internal/v1/webhook-events.
	TypeNodeHealthDown            = "node.health.down"
	TypeNodeHealthCubeletDown     = "node.health.cubelet_down"
	TypeNodeHealthMassUnreachable = "node.health.mass_unreachable"
	TypeNodeHealthRecovered       = "node.health.recovered"
	TypeNodeEvacuationFinished    = "node.disposition.evacuation_finished"
	TypeNodeSandboxesDestroyed    = "node.disposition.sandboxes_destroyed"
	TypeNodeDispositionRecovered  = "node.disposition.recovered"
)

// Origin identifies internal operations and is never part of the public body.
type Origin string

const (
	OriginLifecycle            Origin = "lifecycle"
	OriginResumeTimeoutRefresh Origin = "resume_timeout_refresh"
	OriginCreateFailover       Origin = "create_failover"
	OriginPauseTeardown        Origin = "pause_teardown"
	// OriginNodeOps is the only origin allowed to publish node.* events.
	OriginNodeOps Origin = "node_ops"
)

// allEventTypes is the complete set a subscription may name.
func allEventTypes() []string {
	return []string{
		TypeCreated, TypeKilled, TypePaused, TypeResumed, TypeUpdated, TypeCheckpointed,
		TypeNodeHealthDown, TypeNodeHealthCubeletDown, TypeNodeHealthMassUnreachable,
		TypeNodeHealthRecovered, TypeNodeEvacuationFinished, TypeNodeSandboxesDestroyed,
		TypeNodeDispositionRecovered,
	}
}

// IsNodeEvent reports whether the type is a CubeOps node event.
func IsNodeEvent(eventType string) bool {
	switch eventType {
	case TypeNodeHealthDown, TypeNodeHealthCubeletDown, TypeNodeHealthMassUnreachable,
		TypeNodeHealthRecovered, TypeNodeEvacuationFinished, TypeNodeSandboxesDestroyed,
		TypeNodeDispositionRecovered:
		return true
	default:
		return false
	}
}

func validType(eventType string) bool {
	switch eventType {
	case TypeCreated, TypeKilled, TypePaused, TypeResumed, TypeUpdated, TypeCheckpointed:
		return true
	default:
		return IsNodeEvent(eventType)
	}
}

func (o Origin) Allows(eventType string) bool {
	switch o {
	case OriginLifecycle:
		return validType(eventType) && !IsNodeEvent(eventType)
	case OriginNodeOps:
		return IsNodeEvent(eventType)
	default:
		return false
	}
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
