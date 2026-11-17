// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxid"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// Bound fan-out when listing sandboxes from healthy cubelets. Matches the
// ListSandbox-style concurrency cap so a large cluster cannot open unbounded
// concurrent gRPC calls on the request path.
const clusterSandboxCollectConcurrency = 32

type clusterSandboxEntry struct {
	SandboxID string
	HostID    string
	HostIP    string
}

// ResolveSandboxID accepts a short or full sandbox ID and returns the canonical full ID.
func ResolveSandboxID(ctx context.Context, input string) (string, error) {
	input = sandboxid.NormalizeInput(input)
	if input == "" {
		return "", sandboxid.ErrNotFound
	}

	candidates := localcache.ListKnownSandboxIDs()
	resolved, err := sandboxid.Resolve(input, candidates)
	if err == nil {
		return resolved, nil
	}
	// Local cache may be stale or partial: fall through to a cluster scan for
	// both missing and ambiguous prefixes so a unique live match can win.
	if !cacheResolveNeedsClusterFallback(err) {
		return "", err
	}

	// A cold Master cache or an unhealthy worker is not proof of deletion.
	// Full IDs can be resolved from the durable routing record without scanning
	// only healthy workers; the actual lookup then reports worker availability.
	if sandboxid.IsFullID(input) {
		canonical := strings.ToLower(input)
		if proxy, ok := localcache.GetSandboxProxyMap(ctx, canonical); ok && proxy != nil && proxy.HostIP != "" {
			return canonical, nil
		}
	}

	// Live scan entries come last so they win on duplicate IDs.
	entries := append(collectPausedSandboxIDs(ctx), collectClusterSandboxIDs(ctx)...)
	cacheCollectedSandboxEntries(ctx, entries)
	clusterIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		clusterIDs = append(clusterIDs, entry.SandboxID)
	}
	merged := mergeSandboxIDs(candidates, clusterIDs)
	return sandboxid.Resolve(input, merged)
}

func cacheResolveNeedsClusterFallback(err error) bool {
	return errors.Is(err, sandboxid.ErrNotFound) || errors.Is(err, sandboxid.ErrAmbiguous)
}

func mergeSandboxIDs(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	merged := make([]string, 0, len(base)+len(extra))
	for _, id := range append(base, extra...) {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, id)
	}
	return merged
}

// cacheCollectedSandboxEntries seeds the cache from a cluster scan.
func cacheCollectedSandboxEntries(ctx context.Context, entries []clusterSandboxEntry) {
	// hosts maps each reported IP to its reporting node; last keeps scan order.
	hosts := make(map[string]map[string]string, len(entries))
	last := make(map[string]string, len(entries))
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.SandboxID == "" || entry.HostIP == "" {
			continue
		}
		if hosts[entry.SandboxID] == nil {
			hosts[entry.SandboxID] = make(map[string]string, 2)
			order = append(order, entry.SandboxID)
		}
		hosts[entry.SandboxID][entry.HostIP] = entry.HostID
		last[entry.SandboxID] = entry.HostIP
	}
	for _, sandboxID := range order {
		hostIP := last[sandboxID]
		// A proxy host wins only if a scan reported it; the read is gated so an
		// outage is not paid once per ghost.
		if len(hosts[sandboxID]) > 1 {
			var routedIP string
			if localcache.RouteReadAllowed() && localcache.RouteReadBounded(ctx, func() {
				if pm, ok := getSandboxProxyMapFn(ctx, sandboxID); ok && pm != nil {
					routedIP = pm.HostIP
				}
			}) {
				if _, routed := hosts[sandboxID][routedIP]; routed && routedIP != "" {
					hostIP = routedIP
				}
			}
		}
		// A scan must not overwrite a fresh route.
		localcache.SetSandboxCacheIfAbsent(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID,
			HostID:    hosts[sandboxID][hostIP],
			HostIP:    hostIP,
		})
	}
}

// collectPausedSandboxIDs adds paused sandboxes to the candidate set. They
// have no shim, so the node scan above cannot see them and a short ID would
// resolve to "not found" whenever the local cache misses — after a Master
// restart, that is every paused sandbox in the cluster.
func collectPausedSandboxIDs(ctx context.Context) []clusterSandboxEntry {
	records, err := pausesnap.List(ctx, pausesnap.ListOptions{})
	if err != nil {
		if !errors.Is(err, pausesnap.ErrNotReady) {
			log.G(ctx).Warnf("collect paused sandbox ids: %v", err)
		}
		return nil
	}
	entries := make([]clusterSandboxEntry, 0, len(records))
	for _, rec := range records {
		if rec == nil || rec.SandboxID == "" {
			continue
		}
		entries = append(entries, clusterSandboxEntry{
			SandboxID: rec.SandboxID,
			HostID:    rec.NodeID,
			HostIP:    rec.NodeIP,
		})
	}
	return entries
}

// inventoryNodeList is the node set for inventory scans; tests override it.
var inventoryNodeList = func() node.NodeList { return localcache.GetHealthyNodes(-1) }

// scanHealthyNodeSandboxes lists sandbox ids on every inventory node, skipping
// skipNodeID and keeping only wanted ids when wanted is non-nil.
func scanHealthyNodeSandboxes(ctx context.Context, skipNodeID string, wanted map[string]struct{}) []clusterSandboxEntry {
	nodes := inventoryNodeList()
	if len(nodes) == 0 {
		return nil
	}
	skipNodeID = strings.TrimSpace(skipNodeID)

	var (
		mu      sync.Mutex
		entries []clusterSandboxEntry
		wg      sync.WaitGroup
		sem     = make(chan struct{}, clusterSandboxCollectConcurrency)
	)
	for _, nodeItem := range nodes {
		if ctx.Err() != nil {
			break
		}
		if nodeItem == nil || (skipNodeID != "" && nodeItem.ID() == skipNodeID) {
			continue
		}
		nodeItem := nodeItem
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			if ctx.Err() != nil {
				return
			}

			hostIP := nodeItem.HostIP()
			cubeletReq := &cubebox.ListCubeSandboxRequest{
				Filter: &cubebox.CubeSandboxFilter{
					LabelSelector: map[string]string{"io.kubernetes.cri.container-type": "sandbox"},
				},
			}
			cubeRsp, err := cubelet.List(ctx, cubelet.GetCubeletAddr(hostIP), cubeletReq)
			if err != nil {
				log.G(ctx).Warnf("collect sandbox ids from %s failed: %v", hostIP, err)
				return
			}
			for _, sandbox := range cubeRsp.GetItems() {
				sandboxID := sandbox.GetId()
				if sandboxID == "" {
					continue
				}
				if wanted != nil {
					if _, ok := wanted[sandboxID]; !ok {
						continue
					}
				}
				mu.Lock()
				entries = append(entries, clusterSandboxEntry{
					SandboxID: sandboxID,
					HostID:    nodeItem.ID(),
					HostIP:    hostIP,
				})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return entries
}

func collectClusterSandboxIDs(ctx context.Context) []clusterSandboxEntry {
	return scanHealthyNodeSandboxes(ctx, "", nil)
}

type peerSandboxHost struct {
	NodeID string
	NodeIP string
}

// existingSandboxHosts indexes the wanted sandboxes that already run on a peer,
// excluding the source node. Candidates are ordered by node id.
func existingSandboxHosts(ctx context.Context, sourceNodeID string, wanted map[string]struct{}) map[string][]peerSandboxHost {
	if len(wanted) == 0 {
		return nil
	}
	entries := scanHealthyNodeSandboxes(ctx, sourceNodeID, wanted)
	if len(entries) == 0 {
		return nil
	}
	sourceNodeID = strings.TrimSpace(sourceNodeID)
	out := make(map[string][]peerSandboxHost, len(entries))
	for _, entry := range entries {
		if entry.HostID == "" || entry.HostID == sourceNodeID {
			continue
		}
		out[entry.SandboxID] = append(out[entry.SandboxID], peerSandboxHost{NodeID: entry.HostID, NodeIP: entry.HostIP})
	}
	for id := range out {
		sort.Slice(out[id], func(i, j int) bool { return out[id][i].NodeID < out[id][j].NodeID })
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
