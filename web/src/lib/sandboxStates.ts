// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import type { ListedSandboxDto } from '@/api/client';

/** State the list API reports for a sandbox. */
export type SandboxState = ListedSandboxDto['state'];

/** Every state the list API can return; array order is the UI display order. */
export const SANDBOX_STATES = [
  'running',
  'paused',
  'pausing',
  'unknown',
] as const satisfies readonly SandboxState[];

// Compile-time completeness guard: if the generated union gains a state that is
// missing above, this initializer leaves a non-`never` key and stops compiling.
const _statesCoverAll: Record<Exclude<SandboxState, (typeof SANDBOX_STATES)[number]>, never> = {};

/**
 * `state` query value asking the list API for every state, so exited (`unknown`)
 * sandboxes stay cleanable and a pausing one keeps its label.
 */
export const ALL_SANDBOX_STATES = SANDBOX_STATES.join(',');
