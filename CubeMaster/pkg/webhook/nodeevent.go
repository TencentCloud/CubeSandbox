// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package webhook

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// MaxNodeEventBodyBytes bounds one ingested node event.
const MaxNodeEventBodyBytes = 64 * 1024

type nodeEventEnvelope struct {
	ID        *string         `json:"id"`
	Version   *string         `json:"version"`
	Type      *string         `json:"type"`
	Timestamp *string         `json:"timestamp"`
	NodeID    *string         `json:"node_id"`
	EventData json.RawMessage `json:"event_data"`
}

// ParseNodeEventSnapshot validates a CubeOps-produced v2 node envelope once
// and returns an EventSnapshot ready for ingestion.
func ParseNodeEventSnapshot(body []byte) (EventSnapshot, error) {
	if len(body) == 0 || len(body) > MaxNodeEventBodyBytes || !utf8.Valid(body) {
		return EventSnapshot{}, ErrInvalidEvent
	}
	var env nodeEventEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return EventSnapshot{}, ErrInvalidEvent
	}
	if env.ID == nil || env.Version == nil || env.Type == nil || env.Timestamp == nil || env.NodeID == nil {
		return EventSnapshot{}, ErrInvalidEvent
	}
	id, err := uuid.Parse(strings.TrimSpace(*env.ID))
	if err != nil || id == uuid.Nil {
		return EventSnapshot{}, ErrInvalidEvent
	}
	if *env.Version != VersionV2 || !IsNodeEvent(*env.Type) || strings.TrimSpace(*env.NodeID) == "" {
		return EventSnapshot{}, ErrInvalidEvent
	}
	occurredAt, err := time.Parse(time.RFC3339Nano, *env.Timestamp)
	if err != nil || occurredAt.IsZero() {
		return EventSnapshot{}, ErrInvalidEvent
	}
	if len(env.EventData) > 0 {
		var data map[string]json.RawMessage
		if json.Unmarshal(env.EventData, &data) != nil {
			return EventSnapshot{}, ErrInvalidEvent
		}
	}
	return EventSnapshot{
		ID:         id,
		Type:       *env.Type,
		OccurredAt: occurredAt,
		Body:       append([]byte(nil), body...),
	}, nil
}

// RestoreNodeEvent validates a CubeOps-produced v2 node envelope and keeps its
// bytes exactly as sent, so the receiver sees CubeOps' payload unchanged.
func RestoreNodeEvent(s EventSnapshot) (*Event, error) {
	parsed, err := ParseNodeEventSnapshot(s.Body)
	if err != nil {
		return nil, ErrInvalidEvent
	}
	if s.ID != parsed.ID || s.Type != parsed.Type || !parsed.OccurredAt.Equal(s.OccurredAt) {
		return nil, ErrInvalidEvent
	}
	return &Event{id: parsed.ID, eventType: parsed.Type, occurredAt: parsed.OccurredAt, body: parsed.Body}, nil
}

// IngestEncoded fans an already-encoded node event out to the subscriptions
// that name its type. It reports whether at least one subscription accepted
// it; no subscription is not an error (the sender must not retry forever for a
// disarmed webhook).
func (r *Runtime) IngestEncoded(s EventSnapshot) (bool, error) {
	if r == nil || r.buffer == nil {
		return false, nil
	}
	e, err := RestoreNodeEvent(s)
	if err != nil {
		return false, err
	}
	var targets []Subscription
	for _, sub := range r.provider.List() {
		if matches(sub, s.Type) {
			targets = append(targets, sub)
		}
	}
	if len(targets) == 0 {
		return false, nil
	}
	now := time.Now().UTC()
	published := false
	var firstErr error
	for _, sub := range targets {
		ctx, cancel := r.storeContext(false)
		err := r.store.Put(ctx, DeliveryTask{
			Event:          e,
			SubscriptionID: sub.ID,
			Target:         sub.Target,
			CreatedAt:      now,
			NextAttemptAt:  now,
			MaxAttempts:    r.options.MaxAttempts,
		})
		cancel()
		if err != nil {
			r.storeError("put_node", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		published = true
	}
	return published, firstErr
}
