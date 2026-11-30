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
  const [evacuateInput, setEvacuateInput] = useState('');
  const [plan, setPlan] = useState<unknown>(null);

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
          <Button
            size="sm"
            onClick={() => {
              if (confirm === 'recover') {
                recover.mutate(false);
                setConfirm('');
              } else {
                setConfirm('recover');
              }
            }}
            disabled={recover.isPending}
          >
            {confirm === 'recover' ? t('disposition.confirm') : t('disposition.recover')}
          </Button>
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
                    .then(setPlan)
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
          <pre className="max-h-64 overflow-auto rounded-md bg-muted/40 p-2 text-[11px] font-mono">
            {JSON.stringify(plan, null, 2)}
          </pre>
        )}
      </div>
    </Section>
  );
}
