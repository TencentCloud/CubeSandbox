// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	nodesvc "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

// NodeView is the slice of the node service the watcher needs.
type NodeView interface {
	ListNodes(ctx context.Context) ([]*model.NodeSnapshot, error)
	UpdateNodeLabels(ctx context.Context, nodeID string, labels map[string]string, operator string) error
	DeleteNodeLabel(ctx context.Context, nodeID, key, operator string) error
	SetNodeSchedulingDisabled(ctx context.Context, nodeID string, disabled bool, operator, detail string) (*model.NodeSnapshot, error)
	// RecordOperation appends an operator action to the node operation log.
	RecordOperation(ctx context.Context, nodeID, opType, operator, detail string) error
}

// Prober checks the node-local ops-agent.
type Prober interface {
	Ping(ctx context.Context, hostIP string) error
}

// MasterReader is the slice of the CubeMaster client the disposition watcher uses.
type MasterReader interface {
	EventPoster
	NodeSandboxesSummary(ctx context.Context, nodeID string) (json.RawMessage, error)
}

// Locker runs fn under a cluster-wide lock, skipping if another replica holds it.
type Locker func(ctx context.Context, fn func(context.Context) error) error

// Watcher evaluates every registered node once per tick.
type Watcher struct {
	store  *Store
	nodes  NodeView
	probe  Prober
	master MasterReader
	cfg    config.NodeDownWatcherConfig
	lock   Locker

	startedAt time.Time
}

func NewWatcher(store *Store, nodes NodeView, probe Prober, master MasterReader, cfg config.NodeDownWatcherConfig, lock Locker) *Watcher {
	return &Watcher{store: store, nodes: nodes, probe: probe, master: master, cfg: cfg, lock: lock, startedAt: time.Now()}
}

// Run blocks until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	if w == nil || w.store == nil || w.nodes == nil {
		return
	}
	ticker := time.NewTicker(watcherInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if w.lock != nil {
				_ = w.lock(ctx, w.tick)
			} else {
				_ = w.tick(ctx)
			}
		}
	}
}

const (
	probeWorkerConcurrency = 16
	probeSingleTimeout     = 3 * time.Second
)

func (w *Watcher) tick(ctx context.Context) error {
	nodes, err := w.nodes.ListNodes(ctx)
	if err != nil {
		return err
	}
	prevRows, err := w.store.List(ctx)
	if err != nil {
		return err
	}
	prev := make(map[string]*Record, len(prevRows))
	for i := range prevRows {
		prev[prevRows[i].NodeID] = &prevRows[i]
	}
	now := time.Now()
	// Startup warm-up: never write off the whole cluster because CubeOps just
	// restarted and no heartbeat has arrived yet.
	warmup := now.Sub(w.startedAt) < w.cfg.DownGrace
	agentEnabled := w.probe != nil

	// Probe stale nodes concurrently with bounded workers so multiple unreachable
	// hosts do not stall the cluster-wide advisory lock.
	probeOK := w.probeStaleNodes(ctx, nodes, now, agentEnabled)

	type plan struct {
		node *model.NodeSnapshot
		dec  Decision
	}
	plans := make([]plan, 0, len(nodes))
	newDowns := 0
	for _, n := range nodes {
		if n == nil {
			continue
		}
		age := heartbeatAge(n, now)
		facts := Facts{
			NodeID:            n.NodeID,
			HostIP:            n.HostIP,
			HeartbeatAge:      age,
			ReportedReady:     n.ReportedReady,
			AgentEnabled:      agentEnabled,
			AgentProbeOK:      probeOK[n.NodeID],
			SchedulingBlocked: n.SchedulingDisabled,
			ConsoleURL:        consoleURL(w.cfg.ConsoleBaseURL, n.NodeID),
		}
		dec := Evaluate(prev[n.NodeID], facts, now, Thresholds{
			FreshWindow:    nodesvc.MetadataTimeout(),
			DownGrace:      w.cfg.DownGrace,
			RepeatInterval: alertRepeatInterval,
			AutoIsolate:    w.cfg.WatcherAutoIsolate(),
		})
		if warmup && dec.State == StateDown {
			continue
		}
		if dec.State == StateDown && (prev[n.NodeID] == nil || prev[n.NodeID].State != StateDown) {
			newDowns++
		}
		plans = append(plans, plan{node: n, dec: dec})
	}

	// Mass-unreachable protection: a network partition must not evacuate the
	// cluster. Emit one aggregate alert and skip the new Down decisions.
	if len(nodes) >= massMinNodes && newDowns > 0 && float64(newDowns)/float64(len(nodes)) > massDownRatio {
		logging.G(ctx).Warnf("disposition: mass unreachable detected: %d/%d nodes newly down; suppressing down transitions", newDowns, len(nodes))
		postEventBestEffort(ctx, w.master, ClusterNodeID, "", EventMassUnreachable, "critical", map[string]any{
			"new_down": newDowns,
			"total":    len(nodes),
			"ratio":    float64(newDowns) / float64(len(nodes)),
		})
		return nil
	}

	for _, p := range plans {
		if p.dec.State == "" {
			continue
		}
		w.apply(ctx, p.node, prev[p.node.NodeID], p.dec, now)
	}
	return nil
}

func (w *Watcher) probeStaleNodes(ctx context.Context, nodes []*model.NodeSnapshot, now time.Time, agentEnabled bool) map[string]bool {
	results := make(map[string]bool)
	if !agentEnabled {
		return results
	}
	freshWindow := nodesvc.MetadataTimeout()
	targets := make([]*model.NodeSnapshot, 0)
	for _, n := range nodes {
		if n == nil || n.HostIP == "" {
			continue
		}
		if heartbeatAge(n, now) > freshWindow {
			targets = append(targets, n)
		}
	}
	if len(targets) == 0 {
		return results
	}
	if len(targets) == 1 {
		results[targets[0].NodeID] = w.probeWithRetry(ctx, targets[0].HostIP)
		return results
	}
	sem := make(chan struct{}, probeWorkerConcurrency)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, n := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(node *model.NodeSnapshot) {
			defer wg.Done()
			defer func() { <-sem }()
			ok := w.probeWithRetry(ctx, node.HostIP)
			mu.Lock()
			results[node.NodeID] = ok
			mu.Unlock()
		}(n)
	}
	wg.Wait()
	return results
}

func (w *Watcher) probeWithRetry(ctx context.Context, hostIP string) bool {
	for i := 0; i < agentProbeAttempts; i++ {
		probeCtx, cancel := context.WithTimeout(ctx, probeSingleTimeout)
		err := w.probe.Ping(probeCtx, hostIP)
		cancel()
		if err == nil {
			return true
		}
		if i+1 < agentProbeAttempts {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Second):
			}
		}
	}
	return false
}

func (w *Watcher) apply(ctx context.Context, node *model.NodeSnapshot, prev *Record, dec Decision, now time.Time) {
	rec := &Record{
		NodeID:     node.NodeID,
		State:      dec.State,
		Since:      now,
		IncidentID: dec.IncidentID,
		UpdatedAt:  now,
	}
	prevVersion := int64(-1)
	if prev != nil {
		rec.IsolatedByWatcher = prev.IsolatedByWatcher
		rec.LastAlertAt = prev.LastAlertAt
		prevVersion = prev.Version
		if prev.State == dec.State && dec.State != "" {
			rec.Since = prev.Since
		}
	}
	if dec.State == StateDown && dec.Isolate {
		rec.IsolatedByWatcher = true
	}
	if dec.Alert != "" {
		rec.LastAlertAt = &now
	}
	ok, err := persistDispositionAndLabel(ctx, w.store, w.nodes, rec, prevVersion, "cubeops-watcher")
	if !ok {
		if err != nil {
			logging.G(ctx).Warnf("disposition: persist %s=%s: %v", node.NodeID, dec.State, err)
		}
		// Another replica or an operator changed the row; the next tick
		// re-evaluates it. Never publish a state we failed to persist.
		return
	}
	if err != nil {
		// The disposition row persisted; a label mirror failure is logged and
		// reconciled on the next tick.
		logging.G(ctx).Warnf("disposition: %v", err)
	}
	if dec.State == StateDown && dec.Isolate {
		if _, err := w.nodes.SetNodeSchedulingDisabled(ctx, node.NodeID, true, "cubeops-watcher", "node down: "+dec.IncidentID); err != nil {
			logging.G(ctx).Warnf("disposition: isolate %s: %v", node.NodeID, err)
		}
	}
	if dec.Alert == "" {
		return
	}
	data := map[string]any{
		"repeat":                dec.Repeat,
		"state":                 dec.State,
		"host_ip":               node.HostIP,
		"heartbeat_age_seconds": int64(heartbeatAge(node, now).Seconds()),
		"agent_probe":           dec.AgentProbe,
		"isolated":              rec.IsolatedByWatcher,
		"console_url":           consoleURL(w.cfg.ConsoleBaseURL, node.NodeID),
	}
	if dec.State == StateDown || dec.State == StateCubeletDown {
		if affected := w.affected(ctx, node.NodeID); affected != nil {
			data["affected"] = affected
		}
	}
	postEventBestEffort(ctx, w.master, node.NodeID, dec.IncidentID, dec.Alert, dec.Severity, data)
}

func (w *Watcher) affected(ctx context.Context, nodeID string) map[string]int {
	if w.master == nil {
		return nil
	}
	raw, err := w.master.NodeSandboxesSummary(ctx, nodeID)
	if err != nil {
		return nil
	}
	var out struct {
		Summary map[string]int `json:"summary"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out.Summary
}

// LabelDisposition is the node label CubeOps mirrors for CubeMaster.
const LabelDisposition = "cube.ops/disposition"

func heartbeatAge(n *model.NodeSnapshot, now time.Time) time.Duration {
	hb := n.HeartbeatReceivedAt
	if hb.IsZero() {
		hb = n.HeartbeatTime
	}
	if hb.IsZero() {
		return 24 * time.Hour
	}
	age := now.Sub(hb)
	if age < 0 {
		return 0
	}
	return age
}

func consoleURL(base, nodeID string) string {
	if base == "" {
		return ""
	}
	return base + "/nodes/" + nodeID
}
