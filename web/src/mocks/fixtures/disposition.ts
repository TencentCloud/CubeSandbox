// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

// Static fixtures for the node failure workflow; only the node label mirror
// changes.

export function nodeState(nodeID: string, state: 'down' | 'healthy') {
  return { node_id: nodeID, state };
}

export function evacuationResult(nodeID: string, dryRun: boolean) {
  return {
    source_node_id: nodeID,
    dry_run: dryRun,
    items: [
      {
        sandbox_id: 'isb_demo',
        restore_source: 'template',
        state: dryRun ? 'planned' : 'succeeded',
      },
    ],
    planned: dryRun ? 1 : 0,
    succeeded: dryRun ? 0 : 1,
    failed: 0,
    skipped: 0,
  };
}

export function destroyResult(nodeID: string) {
  return {
    node_id: nodeID,
    results: [{ sandbox_id: 'isb_demo', ok: true }],
    succeeded: 1,
    failed: 0,
  };
}
