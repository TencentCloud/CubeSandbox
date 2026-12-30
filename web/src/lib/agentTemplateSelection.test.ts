// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import assert from 'node:assert/strict';
import test from 'node:test';
import type { AgentTemplateDto } from '@/api/client';
import {
  getAgentTemplateReadiness,
  getAgentTemplateSelection,
  type AgentTemplateListState,
  type AgentTemplateReadiness,
} from './agentTemplateSelection';

const template: AgentTemplateDto = {
  templateId: 'tpl-1',
  name: 'Assistant template',
  sourceAgentId: 'agent-1',
  sourceSnapshotId: 'snap-1',
  sourceSandboxId: 'sb-1',
  model: 'model-1',
  version: '1',
  persistenceMode: 'shared_files',
  recommended: true,
};

for (const status of ['loading', 'error'] as const) {
  for (const templateId of ['', template.templateId]) {
    test(`${status} templates cannot resolve selection ${JSON.stringify(templateId)}`, () => {
      assert.deepEqual(getAgentTemplateSelection({ status }, templateId), { status });
    });
  }
}

test('an empty template list cannot resolve a preselected template', () => {
  assert.deepEqual(
    getAgentTemplateSelection({ status: 'ready', templates: [] }, template.templateId),
    {
      status: 'empty',
    },
  );
});

test('a recommended template is not selected implicitly', () => {
  assert.deepEqual(getAgentTemplateSelection({ status: 'ready', templates: [template] }, ''), {
    status: 'unselected',
  });
});

test('an unavailable template does not fall back to another template', () => {
  assert.deepEqual(
    getAgentTemplateSelection({ status: 'ready', templates: [template] }, 'tpl-deleted'),
    { status: 'unavailable' },
  );
});

for (const persistenceMode of ['shared_files', 'full_snapshot', undefined] as const) {
  test(`an explicit selection preserves persistence mode ${persistenceMode}`, () => {
    const selected = { ...template, templateId: 'tpl-2', persistenceMode, recommended: false };
    const result = getAgentTemplateSelection(
      { status: 'ready', templates: [template, selected] },
      selected.templateId,
    );
    assert.equal(result.status, 'selected');
    assert.equal(result.template, selected);
    assert.equal(result.template?.persistenceMode, persistenceMode);
  });
}

test('a selection must resolve against the reloaded template list', () => {
  const templateId = template.templateId;
  assert.equal(
    getAgentTemplateSelection({ status: 'ready', templates: [template] }, templateId).status,
    'selected',
  );
  assert.equal(getAgentTemplateSelection({ status: 'loading' }, templateId).status, 'loading');
  assert.equal(getAgentTemplateSelection({ status: 'error' }, templateId).status, 'error');
  assert.equal(
    getAgentTemplateSelection(
      { status: 'ready', templates: [{ ...template, templateId: 'tpl-other' }] },
      templateId,
    ).status,
    'unavailable',
  );
});

const readinessCases: [string, AgentTemplateListState, AgentTemplateReadiness][] = [
  ['loading', { status: 'loading' }, 'loading'],
  ['failed', { status: 'error' }, 'error'],
  ['empty', { status: 'ready', templates: [] }, 'missing'],
  ['registered', { status: 'ready', templates: [template] }, 'ready'],
];

for (const [name, list, expected] of readinessCases) {
  test(`${name} template list readiness is ${expected}`, () => {
    assert.equal(getAgentTemplateReadiness(list), expected);
  });
}
