// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

// Stateful mock for CubeOps node disposition, the recovery preflight, and the
// CubeMaster-backed destroy/evacuation actions. Shapes mirror
// CubeOps/internal/nodemanagement/disposition and CubeMaster
// pkg/service/sandbox/evacuate.go.

export type DispositionState = 'cubelet_down' | 'down' | 'reconciling';

export interface DispositionRecord {
  node_id: string;
  state: DispositionState;
  since: string;
  incident_id: string;
  isolated_by_watcher: boolean;
  last_alert_at?: string;
  version: number;
  updated_at: string;
}

export interface RecoveryCheck {
  node_id: string;
  heartbeat_fresh: boolean;
  heartbeat_age_seconds: number;
  reconciling_for?: string;
  stable: boolean;
  ownership_known: boolean;
  ownership_reconciled: boolean;
  ready: boolean;
  checks: string[];
}

type EvacuateState = 'succeeded' | 'skipped' | 'failed';

export interface EvacuationItem {
  sandbox_id: string;
  state: EvacuateState;
  group?: string;
  reason?: string;
  target_node_id?: string;
  target_node_ip?: string;
  owner_epoch?: number;
  restore_source?: string;
  snapshot_id?: string;
  snapshot_skips?: { snapshot_id: string; reason: string }[];
}

export interface EvacuationResult {
  source_node_id: string;
  dry_run: boolean;
  items: EvacuationItem[];
  succeeded: number;
  failed: number;
  skipped: number;
}

export interface DestroyResult {
  node_id: string;
  results: { sandbox_id: string; ok: boolean; error?: string }[];
  succeeded: number;
  failed: number;
}

type ActionOk<T> = { ok: true; value: T };
type ActionError = { ok: false; status: number; error: string };
export type ActionResult<T> = ActionOk<T> | ActionError;

interface NodeRecoveryFacts {
  heartbeat_age_seconds: number;
  ownership_known: boolean;
  ownership_reconciled: boolean;
}

interface NodeSandbox {
  sandbox_id: string;
  group: 'evacuable_snapshot' | 'evacuable_template' | 'no_restart' | 'local_only';
  reason?: string;
  snapshot_id?: string;
}

// CubeOps nodemanagement/service MetadataTimeout and disposition
// recoverStableWindow.
const METADATA_TIMEOUT_SECONDS = 15;
const RECOVER_STABLE_WINDOW_SECONDS = 60;

const NODE_IPS: Record<string, string> = {
  'cube-edge-01': '10.0.2.11',
  'cube-edge-02': '10.0.2.12',
  'cube-edge-03': '10.0.2.13',
};

const clone = <T>(value: T): T => JSON.parse(JSON.stringify(value)) as T;
const isoAgo = (secs: number) => new Date(Date.now() - secs * 1000).toISOString();

function incidentID(nodeID: string, at: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return (
    `${nodeID}-${at.getUTCFullYear()}${pad(at.getUTCMonth() + 1)}${pad(at.getUTCDate())}` +
    `${pad(at.getUTCHours())}${pad(at.getUTCMinutes())}${pad(at.getUTCSeconds())}`
  );
}

function seedFacts(): Map<string, NodeRecoveryFacts> {
  return new Map([
    [
      'cube-edge-01',
      { heartbeat_age_seconds: 12, ownership_known: true, ownership_reconciled: true },
    ],
    [
      'cube-edge-02',
      { heartbeat_age_seconds: 9, ownership_known: true, ownership_reconciled: true },
    ],
    [
      'cube-edge-03',
      { heartbeat_age_seconds: 48, ownership_known: true, ownership_reconciled: true },
    ],
  ]);
}

function seedDispositions(): Map<string, DispositionRecord> {
  const incident2 = new Date(Date.now() - 60 * 60 * 1000);
  const incident3 = new Date(Date.now() - 2 * 60 * 60 * 1000);
  return new Map<string, DispositionRecord>([
    [
      'cube-edge-02',
      {
        node_id: 'cube-edge-02',
        state: 'cubelet_down',
        since: incident2.toISOString(),
        incident_id: incidentID('cube-edge-02', incident2),
        isolated_by_watcher: false,
        last_alert_at: isoAgo(30 * 60),
        version: 3,
        updated_at: isoAgo(20),
      },
    ],
    [
      'cube-edge-03',
      {
        node_id: 'cube-edge-03',
        state: 'down',
        since: incident3.toISOString(),
        incident_id: incidentID('cube-edge-03', incident3),
        isolated_by_watcher: true,
        last_alert_at: isoAgo(10 * 60),
        version: 2,
        updated_at: isoAgo(10 * 60),
      },
    ],
  ]);
}

function seedSandboxes(): Map<string, NodeSandbox[]> {
  return new Map<string, NodeSandbox[]>([
    [
      'cube-edge-03',
      [
        {
          sandbox_id: 'isb_lost_no_restart',
          group: 'no_restart',
          reason: 'restart_policy_never',
        },
        {
          sandbox_id: 'isb_lost_snapshot',
          group: 'evacuable_snapshot',
          snapshot_id: 'snap_edge03_0001',
        },
        { sandbox_id: 'isb_lost_template', group: 'evacuable_template' },
        {
          sandbox_id: 'isb_lost_local_only',
          group: 'local_only',
          reason: 'backend_not_shared',
        },
      ],
    ],
    ['cube-edge-02', [{ sandbox_id: 'isb_edge02_template', group: 'evacuable_template' }]],
  ]);
}

let dispositions = seedDispositions();
let facts = seedFacts();
let sandboxes = seedSandboxes();

export function resetDispositionState() {
  dispositions = seedDispositions();
  facts = seedFacts();
  sandboxes = seedSandboxes();
}

function notFoundNode(nodeID: string): ActionError {
  return { ok: false, status: 404, error: `node is not registered: ${nodeID}` };
}

function conflict(error: string): ActionError {
  return { ok: false, status: 409, error };
}

// Go time.Duration.String for the values RecoveryCheck renders.
function formatDuration(totalSeconds: number): string {
  if (totalSeconds < 60) return `${totalSeconds}s`;
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  let out = '';
  if (hours > 0) out += `${hours}h`;
  if (hours > 0 || minutes > 0) out += `${minutes}m`;
  return `${out}${seconds}s`;
}

function computeRecoveryCheck(nodeID: string): RecoveryCheck | undefined {
  const nodeFacts = facts.get(nodeID);
  if (!nodeFacts) return undefined;
  const rec = dispositions.get(nodeID);
  const check: RecoveryCheck = {
    node_id: nodeID,
    heartbeat_fresh: nodeFacts.heartbeat_age_seconds <= METADATA_TIMEOUT_SECONDS,
    heartbeat_age_seconds: nodeFacts.heartbeat_age_seconds,
    stable: false,
    ownership_known: nodeFacts.ownership_known,
    ownership_reconciled: nodeFacts.ownership_reconciled,
    ready: false,
    checks: [],
  };
  check.checks.push(check.heartbeat_fresh ? 'heartbeat_fresh' : 'heartbeat_expired');
  if (rec && rec.state === 'reconciling') {
    const stableFor = Math.max(0, Math.floor((Date.now() - Date.parse(rec.since)) / 1000));
    check.reconciling_for = formatDuration(stableFor);
    check.stable = stableFor >= RECOVER_STABLE_WINDOW_SECONDS;
  } else {
    check.stable = check.heartbeat_fresh;
  }
  if (check.stable) check.checks.push('heartbeat_stable');
  if (!check.ownership_known) {
    check.checks.push('ownership_condition_missing');
  } else {
    check.checks.push(check.ownership_reconciled ? 'ownership_reconciled' : 'ownership_pending');
  }
  check.ready =
    check.heartbeat_fresh && check.stable && (!check.ownership_known || check.ownership_reconciled);
  return check;
}

export function getDisposition(nodeID: string): DispositionRecord | null {
  return clone(dispositions.get(nodeID) ?? null);
}

export function getRecoveryCheck(nodeID: string): ActionResult<RecoveryCheck> {
  const check = computeRecoveryCheck(nodeID);
  return check ? { ok: true, value: check } : notFoundNode(nodeID);
}

// MarkDown is only legal for cubelet_down/down; a missing or reconciling
// record is the backend's ErrNotDown.
export function markDown(nodeID: string): ActionResult<DispositionRecord> {
  if (!facts.has(nodeID)) return notFoundNode(nodeID);
  const rec = dispositions.get(nodeID);
  if (!rec || (rec.state !== 'cubelet_down' && rec.state !== 'down')) {
    return conflict('node is not in cubelet_down state');
  }
  const next: DispositionRecord = {
    ...clone(rec),
    state: 'down',
    version: rec.version + 1,
    updated_at: new Date().toISOString(),
  };
  dispositions.set(nodeID, next);
  return { ok: true, value: clone(next) };
}

// Recover requires a fresh, stable heartbeat and a reconciled ownership state,
// exactly like Service.Recover.
export function recover(nodeID: string): ActionResult<RecoveryCheck> {
  const check = computeRecoveryCheck(nodeID);
  if (!check) return notFoundNode(nodeID);
  if (!check.heartbeat_fresh || !check.stable) {
    return conflict('node heartbeat is not stable yet');
  }
  if (check.ownership_known && !check.ownership_reconciled) {
    return conflict('node has not completed ownership reconciliation');
  }
  dispositions.delete(nodeID);
  return { ok: true, value: clone(check) };
}

function targetFor(sourceID: string): { id: string; ip: string } | null {
  for (const [id, ip] of Object.entries(NODE_IPS)) {
    if (id !== sourceID) return { id, ip };
  }
  return null;
}

function buildEvacuationResult(
  nodeID: string,
  dryRun: boolean,
  requestedIDs: string[],
): EvacuationResult {
  const target = targetFor(nodeID);
  const inventory = sandboxes.get(nodeID) ?? [];
  const wanted = requestedIDs.map((id) => id.trim()).filter(Boolean);
  const wantedSet = new Set(wanted);
  const selected =
    wantedSet.size > 0
      ? inventory.filter((sandbox) => wantedSet.has(sandbox.sandbox_id))
      : inventory;

  const items: EvacuationItem[] = selected.map((sandbox) => {
    if (sandbox.group === 'evacuable_snapshot' || sandbox.group === 'evacuable_template') {
      return {
        sandbox_id: sandbox.sandbox_id,
        state: 'succeeded',
        group: sandbox.group,
        target_node_id: target?.id ?? '',
        target_node_ip: target?.ip ?? '',
        owner_epoch: 2,
        restore_source: sandbox.group === 'evacuable_snapshot' ? 'snapshot' : 'template',
        ...(sandbox.snapshot_id ? { snapshot_id: sandbox.snapshot_id } : {}),
      };
    }
    return {
      sandbox_id: sandbox.sandbox_id,
      state: 'skipped',
      group: sandbox.group,
      reason: sandbox.reason ?? 'not_evacuable',
    };
  });
  if (wantedSet.size > 0) {
    const present = new Set(inventory.map((sandbox) => sandbox.sandbox_id));
    for (const id of wanted) {
      if (!present.has(id)) {
        items.push({ sandbox_id: id, state: 'skipped', reason: 'not_on_node' });
      }
    }
  }

  let succeeded = 0;
  let failed = 0;
  let skipped = 0;
  for (const item of items) {
    if (item.state === 'succeeded') succeeded++;
    else if (item.state === 'failed') failed++;
    else skipped++;
  }
  return { source_node_id: nodeID, dry_run: dryRun, items, succeeded, failed, skipped };
}

// Plan is a dry run and, like CubeMaster's handler, works regardless of state.
export function getEvacuationPlan(nodeID: string): ActionResult<EvacuationResult> {
  if (!facts.has(nodeID)) return notFoundNode(nodeID);
  return { ok: true, value: buildEvacuationResult(nodeID, true, []) };
}

export function evacuate(
  nodeID: string,
  confirmNodeID: string,
  sandboxIDs: string[],
): ActionResult<EvacuationResult> {
  if (!facts.has(nodeID)) return notFoundNode(nodeID);
  if (confirmNodeID !== nodeID) return conflict('confirm_node_id must match the node id');
  const rec = dispositions.get(nodeID);
  if (!rec || rec.state !== 'down') {
    return conflict('source node is not marked down/lost; mark it down before evacuating');
  }
  const result = buildEvacuationResult(nodeID, false, sandboxIDs);
  const moved = new Set(
    result.items.filter((item) => item.state === 'succeeded').map((item) => item.sandbox_id),
  );
  if (moved.size > 0) {
    sandboxes.set(
      nodeID,
      (sandboxes.get(nodeID) ?? []).filter((sandbox) => !moved.has(sandbox.sandbox_id)),
    );
  }
  return { ok: true, value: result };
}

export function destroySandboxes(
  nodeID: string,
  groups: string[],
  sandboxIDs: string[],
): ActionResult<DestroyResult> {
  if (!facts.has(nodeID)) return notFoundNode(nodeID);
  const rec = dispositions.get(nodeID);
  if (!rec || rec.state !== 'down') {
    return conflict('node is not marked down/lost');
  }
  const wantIDs = new Set(sandboxIDs.map((id) => id.trim()).filter(Boolean));
  const wantGroups = new Set(groups.map((group) => group.trim()).filter(Boolean));
  const inventory = sandboxes.get(nodeID) ?? [];
  const selected = inventory.filter(
    (sandbox) =>
      (wantIDs.size === 0 || wantIDs.has(sandbox.sandbox_id)) &&
      (wantGroups.size === 0 || wantGroups.has(sandbox.group)),
  );
  const removed = new Set(selected.map((sandbox) => sandbox.sandbox_id));
  sandboxes.set(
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
