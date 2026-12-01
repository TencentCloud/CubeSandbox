// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
)

// Event types understood by CubeMaster's node-event ingest.
const (
	EventDown            = "node.health.down"
	EventCubeletDown     = "node.health.cubelet_down"
	EventMassUnreachable = "node.health.mass_unreachable"
	EventRecovered       = "node.health.recovered"
	EventEvacuationDone  = "node.disposition.evacuation_finished"
	EventSandboxesKilled = "node.disposition.sandboxes_destroyed"
	EventDispositionOK   = "node.disposition.recovered"
)

// Internal timing and protection defaults kept as package constants so
// operators only tune the 4 user-facing watcher settings.
const (
	watcherInterval     = 5 * time.Second
	agentProbeAttempts  = 3
	massDownRatio       = 0.3
	massMinNodes        = 5
	alertRepeatInterval = time.Hour
	recoverStableWindow = 60 * time.Second
	postEventTimeout    = 3 * time.Second
	// affectedTimeout bounds the advisory "affected sandboxes" lookup so a
	// hung CubeMaster cannot hold the watcher's cluster-wide lock.
	affectedTimeout = 2 * time.Second
)

// Facts is everything the evaluator needs about one node this tick.
type Facts struct {
	NodeID            string
	HostIP            string
	HeartbeatAge      time.Duration
	ReportedReady     bool
	AgentProbeOK      bool
	AgentEnabled      bool
	SchedulingBlocked bool
	Affected          map[string]int
	ConsoleURL        string
}

// Decision is the evaluator's output. State "" means healthy (computed only).
type Decision struct {
	State      string
	IncidentID string
	Isolate    bool
	Alert      string
	Severity   string
	Repeat     bool
	// AgentProbe is the ops-agent verdict seen this tick: ok / unreachable /
	// disabled. It is copied into the alert payload.
	AgentProbe string
}

// Evaluate is the pure state machine. It never touches the database or the
// network, so every transition is covered by table-driven tests.
func Evaluate(prev *Record, f Facts, now time.Time, cfg Thresholds) Decision {
	fresh := f.HeartbeatAge <= cfg.FreshWindow
	if fresh {
		if prev != nil && (prev.State == StateDown || prev.State == StateCubeletDown) {
			return Decision{State: StateReconciling, IncidentID: prev.IncidentID, Alert: EventRecovered, Severity: "info"}
		}
		return Decision{}
	}

	// Heartbeat is stale.
	if f.HeartbeatAge < cfg.DownGrace {
		// Suspect: computed only, no persisted state, no alert.
		return Decision{}
	}
	if prev != nil && prev.State == StateDown {
		// Already down. Repeat the alert periodically until the operator acts.
		if prev.LastAlertAt == nil || now.Sub(*prev.LastAlertAt) >= cfg.RepeatInterval {
			return Decision{State: StateDown, IncidentID: prev.IncidentID, Alert: EventDown, Severity: "critical", Repeat: true}
		}
		return Decision{}
	}
	if f.AgentEnabled && f.AgentProbeOK {
		incident := incidentID(f.NodeID, now)
		if prev != nil && prev.State == StateCubeletDown {
			if prev.LastAlertAt == nil || now.Sub(*prev.LastAlertAt) >= cfg.RepeatInterval {
				return Decision{State: StateCubeletDown, IncidentID: prev.IncidentID, Alert: EventCubeletDown, Severity: "warning", Repeat: true, AgentProbe: "ok"}
			}
			return Decision{}
		}
		return Decision{State: StateCubeletDown, IncidentID: incident, Alert: EventCubeletDown, Severity: "warning", AgentProbe: "ok"}
	}
	probe := "unreachable"
	if !f.AgentEnabled {
		probe = "disabled"
	}
	return Decision{
		State:      StateDown,
		IncidentID: incidentID(f.NodeID, now),
		Isolate:    cfg.AutoIsolate && !f.SchedulingBlocked,
		Alert:      EventDown,
		Severity:   "critical",
		AgentProbe: probe,
	}
}

// Thresholds is the evaluator's configuration subset.
type Thresholds struct {
	FreshWindow    time.Duration
	DownGrace      time.Duration
	RepeatInterval time.Duration
	AutoIsolate    bool
}

func incidentID(nodeID string, now time.Time) string {
	return nodeID + "-" + time.Unix(now.Unix(), 0).Format("20060102150405")
}

// ClusterNodeID is the node_id a cluster-scoped event carries.
const ClusterNodeID = "cluster"

// EventPoster sends one encoded v2 node event to CubeMaster.
type EventPoster interface {
	PostNodeEvent(ctx context.Context, payload []byte) error
}

// MarshalEvent builds one v2 node event JSON envelope. nodeID must be non-empty.
func MarshalEvent(nodeID, incidentID, eventType, severity string, data map[string]any) ([]byte, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nil, errors.New("disposition: node_id is required for a node event")
	}
	payload := map[string]any{
		"id":        uuid.NewString(),
		"version":   "v2",
		"type":      eventType,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"node_id":   nodeID,
	}
	body := map[string]any{"severity": severity}
	for k, v := range data {
		body[k] = v
	}
	if incidentID != "" {
		body["incident_id"] = incidentID
	}
	payload["event_data"] = body
	return json.Marshal(payload)
}

// postEventBestEffort pushes a node event directly to CubeMaster with a short
// timeout. Down and cubelet_down alerts repeat periodically, so a transient
// push failure only logs a warning without buffering in the database.
func postEventBestEffort(ctx context.Context, poster EventPoster, nodeID, incidentID, eventType, severity string, data map[string]any) {
	if poster == nil {
		return
	}
	raw, err := MarshalEvent(nodeID, incidentID, eventType, severity, data)
	if err != nil {
		logging.G(ctx).Warnf("disposition: build event %s for %s: %v", eventType, nodeID, err)
		return
	}
	pctx, cancel := context.WithTimeout(ctx, postEventTimeout)
	defer cancel()
	if err := poster.PostNodeEvent(pctx, raw); err != nil {
		logging.G(ctx).Warnf("disposition: post event %s for %s: %v", eventType, nodeID, err)
	}
}
