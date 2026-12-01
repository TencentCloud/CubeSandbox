// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

// Stateful mock for the CubeOps node failure workflow. The only state is the
// `down` label (mirrored into the node fixtures) plus a small sandbox list.

interface RecoveryCheck {
  node_id: string;
  disposition: string;
  heartbeat_fresh: boolean;
  heartbeat_age_seconds: number;
  ownership_known: boolean;
  ownership_reconciled: boolean;
  ready: boolean;
  checks: string[];
}

interface EvacuationItem {
  sandbox_id: string;
  state: 'planned' | 'succeeded' | 'skipped' | 'failed';
  group?: string;
  reason?: string;
  target_node_id?: string;
}

interface EvacuationResult {
  source_node_id: string;
  dry_run: boolean;
  items: EvacuationItem[];
  succeeded: number;
  failed: number;
  skipped: number;
}

interface DestroyResult {
  node_id: string;
  results: { sandbox_id: string; ok: boolean; error?: string }[];
  succeeded: number;
  failed: number;
}

type ActionOk<T> = { ok: true; value: T };
type ActionError = { ok: false; status: number; error: string };
export type ActionResult<T> = ActionOk<T> | ActionError;

interface NodeSandbox {
  sandbox_id: string;
  group: 'evacuable_template' | 'no_restart';
  reason?: string;
}

// CubeOps nodemanagement/service MetadataTimeout.
const METADATA_TIMEOUT_SECONDS = 15;
const TARGET_NODE_ID = 'cube-edge-02';

interface MockState {
  down: Set<string>;
  heartbeatAge: Map<string, number>;
  sandboxes: Map<string, NodeSandbox[]>;
}

function seedState(): MockState {
  return {
    down: new Set(['cube-edge-03']),
    heartbeatAge: new Map([
      ['cube-edge-01', 12],
      ['cube-edge-02', 9],
      ['cube-edge-03', 48],
    ]),
    sandboxes: new Map([
      [
        'cube-edge-03',
        [
          { sandbox_id: 'isb_lost_template', group: 'evacuable_template' },
          { sandbox_id: 'isb_lost_no_restart', group: 'no_restart', reason: 'restart_policy_never' },
        ],
      ],
    ]),
  };
}

let state = seedState();

export function resetDispositionState() {
  state = seedState();
}

const notFoundNode = (nodeID: string): ActionError => ({
  ok: false,
  status: 404,
  error: `node is not registered: ${nodeID}`,
});

const conflict = (error: string): ActionError => ({ ok: false, status: 409, error });

function recoveryCheck(nodeID: string): RecoveryCheck | undefined {
  const age = state.heartbeatAge.get(nodeID);
  if (age === undefined) return undefined;
  const fresh = age <= METADATA_TIMEOUT_SECONDS;
  return {
    node_id: nodeID,
    disposition: state.down.has(nodeID) ? 'down' : '',
    heartbeat_fresh: fresh,
    heartbeat_age_seconds: age,
    ownership_known: true,
    ownership_reconciled: true,
    ready: fresh,
    checks: [fresh ? 'heartbeat_fresh' : 'heartbeat_expired', 'ownership_reconciled'],
  };
}

export function getRecoveryCheck(nodeID: string): ActionResult<RecoveryCheck> {
  const check = recoveryCheck(nodeID);
  return check ? { ok: true, value: check } : notFoundNode(nodeID);
}

export function markDown(nodeID: string): ActionResult<{ node_id: string; state: 'down' }> {
  if (!state.heartbeatAge.has(nodeID)) return notFoundNode(nodeID);
  state.down.add(nodeID);
  return { ok: true, value: { node_id: nodeID, state: 'down' } };
}

export function recover(nodeID: string): ActionResult<RecoveryCheck> {
  const check = recoveryCheck(nodeID);
  if (!check) return notFoundNode(nodeID);
  if (!state.down.has(nodeID)) return conflict('node is not marked down');
  if (!check.heartbeat_fresh) return conflict('node heartbeat is not fresh');
  state.down.delete(nodeID);
  return { ok: true, value: { ...check, disposition: '' } };
}

function buildEvacuationResult(
  nodeID: string,
  dryRun: boolean,
  sandboxIDs: string[],
): EvacuationResult {
  const inventory = state.sandboxes.get(nodeID) ?? [];
  const wanted = new Set(sandboxIDs.map((id) => id.trim()).filter(Boolean));
  const selected = wanted.size > 0 ? inventory.filter((s) => wanted.has(s.sandbox_id)) : inventory;
  const items: EvacuationItem[] = selected.map((sandbox) =>
    sandbox.group === 'evacuable_template'
      ? {
          sandbox_id: sandbox.sandbox_id,
          state: dryRun ? 'planned' : 'succeeded',
          group: sandbox.group,
          target_node_id: TARGET_NODE_ID,
        }
      : {
          sandbox_id: sandbox.sandbox_id,
          state: 'skipped',
          group: sandbox.group,
          reason: sandbox.reason ?? 'not_evacuable',
        },
  );
  return {
    source_node_id: nodeID,
    dry_run: dryRun,
    items,
    succeeded: items.filter((i) => i.state === 'succeeded').length,
    failed: 0,
    skipped: items.filter((i) => i.state === 'skipped').length,
  };
}

export function getEvacuationPlan(nodeID: string): ActionResult<EvacuationResult> {
  if (!state.heartbeatAge.has(nodeID)) return notFoundNode(nodeID);
  return { ok: true, value: buildEvacuationResult(nodeID, true, []) };
}

export function evacuate(
  nodeID: string,
  confirmNodeID: string,
  sandboxIDs: string[],
): ActionResult<EvacuationResult> {
  if (!state.heartbeatAge.has(nodeID)) return notFoundNode(nodeID);
  if (confirmNodeID !== nodeID) return conflict('confirm_node_id must match the node id');
  if (!state.down.has(nodeID)) {
    return conflict('source node is not marked down/lost; mark it down before evacuating');
  }
  const result = buildEvacuationResult(nodeID, false, sandboxIDs);
  const moved = new Set(
    result.items.filter((item) => item.state === 'succeeded').map((item) => item.sandbox_id),
  );
  state.sandboxes.set(
    nodeID,
    (state.sandboxes.get(nodeID) ?? []).filter((sandbox) => !moved.has(sandbox.sandbox_id)),
  );
  return { ok: true, value: result };
}

export function destroySandboxes(
  nodeID: string,
  groups: string[],
  sandboxIDs: string[],
): ActionResult<DestroyResult> {
  if (!state.heartbeatAge.has(nodeID)) return notFoundNode(nodeID);
  if (!state.down.has(nodeID)) return conflict('node is not marked down/lost');
  const wantIDs = new Set(sandboxIDs.map((id) => id.trim()).filter(Boolean));
  const wantGroups = new Set(groups.map((group) => group.trim()).filter(Boolean));
  const inventory = state.sandboxes.get(nodeID) ?? [];
  const selected = inventory.filter(
    (sandbox) =>
      (wantIDs.size === 0 || wantIDs.has(sandbox.sandbox_id)) &&
      (wantGroups.size === 0 || wantGroups.has(sandbox.group)),
  );
  const removed = new Set(selected.map((sandbox) => sandbox.sandbox_id));
  state.sandboxes.set(
    nodeID,
    inventory.filter((sandbox) => !removed.has(sandbox.sandbox_id)),
  );
  return {
    ok: true,
    value: {
      node_id: nodeID,
      results: selected.map((sandbox) => ({ sandbox_id: sandbox.sandbox_id, ok: true })),
      succeeded: selected.length,
      failed: 0,
    },
  };
}
