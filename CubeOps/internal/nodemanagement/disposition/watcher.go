// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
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
	// UpdateControlPlaneLabel writes or (with an empty value) removes a
	// CubeOps-owned label, bypassing the generic label API reservation.
	UpdateControlPlaneLabel(ctx context.Context, nodeID, key, value, operator string) error
	SetNodeSchedulingDisabled(ctx context.Context, nodeID string, disabled bool, operator, detail string) (*model.NodeSnapshot, error)
	// RecordOperation appends an operator action to the node operation log.
	RecordOperation(ctx context.Context, nodeID, opType, operator, detail string) error
}

// watcherStore is the persistence surface the watcher needs. *Store implements
// it; tests substitute an in-memory fake.
type watcherStore interface {
	dispositionStore
	List(ctx context.Context) ([]Record, error)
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
	store  watcherStore
	nodes  NodeView
	probe  Prober
	master MasterReader
	cfg    config.NodeDownWatcherConfig
	lock   Locker

	startedAt time.Time

	// Mass-unreachable events are deduplicated per incident so a partition
	// does not re-alert every tick. Guarded because tick may run without the
	// advisory lock in tests.
	massMu         sync.Mutex
	massIncidentID string
	massEmittedAt  time.Time
}

func NewWatcher(store watcherStore, nodes NodeView, probe Prober, master MasterReader, cfg config.NodeDownWatcherConfig, lock Locker) *Watcher {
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
	newDownIDs := make([]string, 0)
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
		if isNewDown(prev[n.NodeID], dec) {
			newDownIDs = append(newDownIDs, n.NodeID)
		}
		plans = append(plans, plan{node: n, dec: dec})
	}

	// Mass-unreachable protection: a network partition must not evacuate the
	// cluster. Suppress only NEW down transitions; reconciling/recovered and
	// repeat decisions for existing rows still apply, so a real incident does
	// not stop the watcher from settling nodes it already recorded.
	suppressed := map[string]struct{}{}
	if len(nodes) >= massMinNodes && len(newDownIDs) > 0 &&
		float64(len(newDownIDs))/float64(len(nodes)) > massDownRatio {
		logging.G(ctx).Warnf("disposition: mass unreachable detected: %d/%d nodes newly down; suppressing new down transitions", len(newDownIDs), len(nodes))
		for _, p := range plans {
			if isNewDown(prev[p.node.NodeID], p.dec) {
				suppressed[p.node.NodeID] = struct{}{}
			}
		}
		w.emitMassOnce(ctx, newDownIDs, len(nodes), now)
	}

	// Repair the mirrored label even when Evaluate produced no decision, so a
	// transient mirror failure cannot leave CubeMaster with a stale state.
	w.reconcileMirror(ctx, nodes, prev)

	for _, p := range plans {
		if p.dec.State == "" {
			continue
		}
		if _, skip := suppressed[p.node.NodeID]; skip {
			continue
		}
		w.apply(ctx, p.node, prev[p.node.NodeID], p.dec, now)
	}
	return nil
}

// isNewDown reports a down transition that has not been persisted yet.
func isNewDown(prev *Record, dec Decision) bool {
	return dec.State == StateDown && (prev == nil || prev.State != StateDown)
}

// emitMassOnce posts at most one mass-unreachable event per incident per
// repeat interval. The incident id is derived from the sorted set of newly
// down node ids, so retries of the same partition reuse it while a different
// node set starts a new incident.
func (w *Watcher) emitMassOnce(ctx context.Context, nodeIDs []string, total int, now time.Time) {
	incident := massIncidentID(nodeIDs)
	w.massMu.Lock()
	if w.massIncidentID == incident && now.Sub(w.massEmittedAt) < alertRepeatInterval {
		w.massMu.Unlock()
		return
	}
	w.massIncidentID = incident
	w.massEmittedAt = now
	w.massMu.Unlock()
	postEventBestEffort(ctx, w.master, ClusterNodeID, incident, EventMassUnreachable, "critical", map[string]any{
		"new_down":     len(nodeIDs),
		"new_down_ids": nodeIDs,
		"total":        total,
		"ratio":        float64(len(nodeIDs)) / float64(total),
	})
}

// reconcileMirror compares every persisted disposition state with the label
// mirrored onto the node and repairs a divergence. It runs every tick, so a
// label write that failed while Evaluate produced no decision is eventually
// applied.
func (w *Watcher) reconcileMirror(ctx context.Context, nodes []*model.NodeSnapshot, prev map[string]*Record) {
	if w.nodes == nil || len(prev) == 0 {
		return
	}
	byID := make(map[string]*model.NodeSnapshot, len(nodes))
	for _, n := range nodes {
		if n != nil {
			byID[n.NodeID] = n
		}
	}
	for nodeID, rec := range prev {
		if rec == nil || rec.State == "" {
			continue
		}
		node := byID[nodeID]
		if node == nil {
			continue
		}
		current := node.Labels[LabelDisposition]
		if current == rec.State {
			continue
		}
		// Re-read before repairing: an operator Recover may have deleted the
		// row after this tick listed it. A missing row means the label is
		// stale and must be cleared, not re-mirrored.
		fresh, err := w.store.Get(ctx, nodeID)
		if err != nil {
			logging.G(ctx).Warnf("disposition: reconcile read %s: %v", nodeID, err)
			continue
		}
		desired := ""
		if fresh != nil && fresh.State != "" {
			desired = fresh.State
		}
		if desired == current {
			continue
		}
		if err := w.nodes.UpdateControlPlaneLabel(ctx, nodeID, LabelDisposition, desired, "cubeops-watcher"); err != nil {
			logging.G(ctx).Warnf("disposition: reconcile label %s=%q: %v", nodeID, desired, err)
		}
	}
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
		// A hung CubeMaster must not hold the cluster-wide advisory lock for
		// the whole tick; the affected count is advisory alert data.
		actx, cancel := context.WithTimeout(ctx, affectedTimeout)
		affected := w.affected(actx, node.NodeID)
		cancel()
		if affected != nil {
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
const LabelDisposition = model.LabelDisposition

// massIncidentID derives a deterministic incident id from the sorted set of
// newly down node ids.
func massIncidentID(nodeIDs []string) string {
	sorted := append([]string(nil), nodeIDs...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	return "mass-" + hex.EncodeToString(sum[:8])
}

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
