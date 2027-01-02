// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import type { AgentTemplateDto } from '@/api/client';

export type AgentTemplateListState =
  { status: 'loading' | 'error' } | { status: 'ready'; templates: AgentTemplateDto[] };

export type AgentTemplateSelection =
  | {
      status: 'loading' | 'error' | 'empty' | 'unselected' | 'unavailable';
      template?: undefined;
    }
  | { status: 'selected'; template: AgentTemplateDto };

export function getAgentTemplateSelection(
  list: AgentTemplateListState,
  templateId: string,
): AgentTemplateSelection {
  if (list.status !== 'ready') return { status: list.status };
  if (list.templates.length === 0) return { status: 'empty' };
  if (!templateId) return { status: 'unselected' };

  const template = list.templates.find((item) => item.templateId === templateId);
  return template ? { status: 'selected', template } : { status: 'unavailable' };
}

export type AgentTemplateReadiness = 'loading' | 'error' | 'missing' | 'ready';

export function getAgentTemplateReadiness(list: AgentTemplateListState): AgentTemplateReadiness {
  if (list.status !== 'ready') return list.status;
  return list.templates.length > 0 ? 'ready' : 'missing';
}
