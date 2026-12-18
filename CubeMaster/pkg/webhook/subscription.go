// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package webhook

import (
	"strings"
	"unicode"
)

// Subscription is a static transport-independent target and event filter.
type Subscription struct {
	ID      string
	Enabled bool
	Target  string
	Events  []string
}
type SubscriptionProvider interface{ List() []Subscription }
type StaticSubscriptionProvider struct {
	subscriptions []Subscription
	byEvent       map[string][]Subscription
	eventMask     uint64
}

func NewStaticSubscriptionProvider(subscriptions []Subscription) (*StaticSubscriptionProvider, error) {
	if len(subscriptions) > 64 {
		return nil, ErrInvalidDelivery
	}
	seen := make(map[string]bool)
	for _, s := range subscriptions {
		if !validSubscriptionText(s.ID, MaxSubscriptionIDBytes) || !validSubscriptionText(s.Target, MaxDeliveryTargetBytes) || seen[s.ID] || len(s.Events) == 0 || len(s.Events) > MaxEventsPerSubscription {
			return nil, ErrInvalidDelivery
		}
		seen[s.ID] = true
		events := make(map[string]bool)
		for _, e := range s.Events {
			if !validType(e) || events[e] {
				return nil, ErrInvalidDelivery
			}
			events[e] = true
		}
	}
	cloned := cloneSubscriptions(subscriptions)
	byEvent := make(map[string][]Subscription)
	var eventMask uint64
	for _, s := range cloned {
		if !s.Enabled {
			continue
		}
		for _, e := range s.Events {
			byEvent[e] = append(byEvent[e], s)
			eventMask |= eventBit(e)
		}
	}
	return &StaticSubscriptionProvider{
		subscriptions: cloned,
		byEvent:       byEvent,
		eventMask:     eventMask,
	}, nil
}
func validSubscriptionText(s string, max int) bool {
	return strings.TrimSpace(s) != "" && validText(s, max) && strings.IndexFunc(s, unicode.IsControl) < 0
}
func cloneSubscriptions(in []Subscription) []Subscription {
	out := append([]Subscription(nil), in...)
	for i := range out {
		out[i].Events = append([]string(nil), out[i].Events...)
	}
	return out
}
func (p *StaticSubscriptionProvider) List() []Subscription {
	return cloneSubscriptions(p.subscriptions)
}

// matchesFor returns the pre-indexed enabled subscriptions for kind. Callers
// must treat the returned slice as read-only.
func (p *StaticSubscriptionProvider) matchesFor(kind string) []Subscription {
	return p.byEvent[kind]
}
