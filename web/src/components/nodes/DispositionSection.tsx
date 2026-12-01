// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { clusterApi } from '@/api/client';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Section } from '@/components/ui/section';
import { showToast } from '@/components/ui/ToastProvider';

type Tone = 'default' | 'info' | 'ok' | 'warn' | 'err' | 'mute';

type PlanItem = {
  sandbox_id?: string;
  group?: string;
  state?: string;
  reason?: string;
  target_node_id?: string;
  target_node_ip?: string;
  restore_source?: string;
};

type EvacuationPlan = {
  items?: PlanItem[];
  succeeded?: number;
  failed?: number;
  skipped?: number;
};

function toneFor(state: string): Tone {
  switch (state) {
    case 'down':
      return 'err';
    case 'cubelet_down':
      return 'warn';
    case 'reconciling':
      return 'ok';
    default:
      return 'default';
  }
}

/**
 * Down-node triage card. It only renders for a node with a persisted
 * disposition, so a healthy node's detail page is unchanged.
 */
export function DispositionSection({ nodeID, label }: { nodeID: string; label: string }) {
  const { t } = useTranslation('nodeDetail');
  const qc = useQueryClient();
  const [confirm, setConfirm] = useState('');
  const [keepExited, setKeepExited] = useState(true);
  const [evacuateInput, setEvacuateInput] = useState('');
  const [plan, setPlan] = useState<EvacuationPlan | null>(null);

  const disposition = useQuery({
    queryKey: ['node-disposition', nodeID],
    queryFn: () => clusterApi.nodeDisposition(nodeID),
    retry: false,
  });
  const check = useQuery({
    queryKey: ['node-recovery-check', nodeID],
    queryFn: () => clusterApi.nodeRecoveryCheck(nodeID),
    retry: false,
  });

  const state = String((disposition.data?.state as string) ?? label ?? '');
  const since = disposition.data?.since ? String(disposition.data.since) : '';

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ['node-disposition', nodeID] });
    void qc.invalidateQueries({ queryKey: ['node-recovery-check', nodeID] });
    void qc.invalidateQueries({ queryKey: ['nodes'] });
  };

  const recover = useMutation({
    mutationFn: (keepExited: boolean) => clusterApi.recoverNode(nodeID, keepExited),
    onSuccess: () => {
      showToast(t('disposition.recovered'), 'success');
      refresh();
    },
    onError: (e: Error) => showToast(e.message, 'warn'),
  });
  const markDown = useMutation({
    mutationFn: () => clusterApi.markNodeDown(nodeID),
    onSuccess: () => {
      showToast(t('disposition.markedDown'), 'success');
      refresh();
    },
    onError: (e: Error) => showToast(e.message, 'warn'),
  });
  const destroy = useMutation({
    mutationFn: () => clusterApi.destroyNodeSandboxes(nodeID, [], []),
    onSuccess: () => {
      showToast(t('disposition.destroyed'), 'success');
      refresh();
    },
    onError: (e: Error) => showToast(e.message, 'warn'),
  });
  const evacuate = useMutation({
    mutationFn: (confirmNodeID: string) => clusterApi.evacuateNode(nodeID, confirmNodeID, []),
    onSuccess: () => {
      showToast(t('disposition.evacuated'), 'success');
      setConfirm('');
      setEvacuateInput('');
      refresh();
    },
    onError: (e: Error) => showToast(e.message, 'warn'),
  });

  if (!state) return null;

  const ready = Boolean(check.data?.ready);
  const canEvacuate = state === 'down';

  return (
    <Section
      title={t('disposition.title')}
      action={<Badge tone={toneFor(state)}>{t(`disposition.state.${state}`, state)}</Badge>}
    >
      <div className="rounded-xl border border-border/60 bg-card/40 px-4 py-3 space-y-3">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
          {since && (
            <span>{t('disposition.since', { when: new Date(since).toLocaleString() })}</span>
          )}
          <span>
            {t('disposition.recoveryReady')}:{' '}
            <span className={ready ? 'text-green-500' : 'text-amber-500'}>
              {ready ? t('disposition.yes') : t('disposition.no')}
            </span>
          </span>
          {Array.isArray(check.data?.checks) && (
            <span className="font-mono">{(check.data?.checks as string[]).join(', ')}</span>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {state === 'reconciling' && (
            <Button
              size="sm"
              onClick={() => setConfirm(confirm === 'recover' ? '' : 'recover')}
              disabled={recover.isPending || !ready}
            >
              {t('disposition.recover')}
            </Button>
          )}
          {state === 'down' && (
            <Button
              size="sm"
              variant="destructive"
              onClick={() => {
                if (confirm === 'destroy') {
                  destroy.mutate();
                  setConfirm('');
                } else {
                  setConfirm('destroy');
                }
              }}
              disabled={destroy.isPending}
            >
              {confirm === 'destroy' ? t('disposition.confirm') : t('disposition.destroy')}
            </Button>
          )}
          {state === 'cubelet_down' && (
            <Button
              size="sm"
              variant="outline"
              onClick={() => {
                if (confirm === 'down') {
                  markDown.mutate();
                  setConfirm('');
                } else {
                  setConfirm('down');
                }
              }}
              disabled={markDown.isPending}
            >
              {confirm === 'down' ? t('disposition.confirm') : t('disposition.markDown')}
            </Button>
          )}
          {canEvacuate && (
            <>
              <Button
                size="sm"
                variant="outline"
                onClick={() =>
                  clusterApi
                    .evacuationPlan(nodeID)
                    .then((p) => setPlan(p as EvacuationPlan))
                    .catch((e: Error) => showToast(e.message, 'warn'))
                }
              >
                {t('disposition.plan')}
              </Button>
              <Button
                size="sm"
                variant={confirm === 'evacuate' ? 'destructive' : 'default'}
                onClick={() => {
                  if (confirm === 'evacuate') {
                    setConfirm('');
                    setEvacuateInput('');
                  } else {
                    setConfirm('evacuate');
                    setEvacuateInput('');
                  }
                }}
                disabled={evacuate.isPending}
              >
                {confirm === 'evacuate' ? t('disposition.cancel') : t('disposition.evacuate')}
              </Button>
            </>
          )}
        </div>

        {confirm === 'recover' && (
          <div className="flex flex-wrap items-center gap-2 rounded-lg border border-border/60 bg-muted/30 px-3 py-2 text-xs">
            <label className="flex items-center gap-1 text-muted-foreground">
              <input
                type="checkbox"
                checked={keepExited}
                onChange={(e) => setKeepExited(e.target.checked)}
              />
              {t('disposition.keepExited')}
            </label>
            {!keepExited && (
              <span className="text-destructive">{t('disposition.recoverWarning')}</span>
            )}
            <Button
              size="sm"
              variant={keepExited ? 'default' : 'destructive'}
              onClick={() => {
                recover.mutate(keepExited);
                setConfirm('');
              }}
              disabled={recover.isPending}
            >
              {t('disposition.confirm')}
            </Button>
            <Button size="sm" variant="outline" onClick={() => setConfirm('')}>
              {t('disposition.cancel')}
            </Button>
          </div>
        )}

        {canEvacuate && confirm === 'evacuate' && (
          <div className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/5 px-3 py-2 text-xs">
            <span className="text-muted-foreground">
              {t('disposition.evacuateConfirmHint', { nodeID })}
            </span>
            <input
              type="text"
              value={evacuateInput}
              onChange={(e) => setEvacuateInput(e.target.value)}
              placeholder={nodeID}
              className="h-7 rounded border border-border bg-background px-2 font-mono text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-destructive"
              autoFocus
            />
            <Button
              size="sm"
              variant="destructive"
              disabled={evacuate.isPending || evacuateInput.trim() !== nodeID}
              onClick={() => evacuate.mutate(evacuateInput.trim())}
            >
              {t('disposition.confirmEvacuate')}
            </Button>
          </div>
        )}

        {plan != null && (
          <div className="max-h-64 overflow-auto rounded-md border border-border/60">
            {(plan.items ?? []).length === 0 ? (
              <p className="px-3 py-2 text-xs text-muted-foreground">
                {t('disposition.planEmpty')}
              </p>
            ) : (
              <table className="w-full text-left text-[11px]">
                <thead className="bg-muted/40 text-muted-foreground">
                  <tr>
                    <th className="px-2 py-1 font-medium">{t('disposition.planGroup')}</th>
                    <th className="px-2 py-1 font-medium">{t('disposition.planResult')}</th>
                    <th className="px-2 py-1 font-medium">{t('disposition.planTarget')}</th>
                    <th className="px-2 py-1 font-medium">{t('disposition.planReason')}</th>
                  </tr>
                </thead>
                <tbody>
                  {(plan.items ?? []).map((item, idx) => (
                    <tr key={item.sandbox_id ?? idx} className="border-t border-border/40">
                      <td className="px-2 py-1 font-mono">{item.group ?? '—'}</td>
                      <td className="px-2 py-1">{item.state ?? '—'}</td>
                      <td className="px-2 py-1 font-mono">
                        {item.target_node_id ?? item.target_node_ip ?? '—'}
                      </td>
                      <td className="px-2 py-1 text-muted-foreground">{item.reason ?? '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </div>
        )}
      </div>
    </Section>
  );
}
