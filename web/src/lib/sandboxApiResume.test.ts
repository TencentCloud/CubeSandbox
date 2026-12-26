// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

/**
 * sandboxApi.resume's handling of a 202 (the resume did not finish within
 * the request budget and continues on the server), exercised against the
 * real fetch wrapper in src/lib/api.ts.
 */

import assert from 'node:assert/strict';
import test from 'node:test';

// api.ts reads the access/refresh tokens from localStorage on every
// request; under node --test there is no browser-provided localStorage, so
// a minimal stub is installed before the first import touches it.
(globalThis as any).localStorage ??= {
  getItem: () => null,
  setItem: () => {},
  removeItem: () => {},
};

import { ApiError } from './api';
import { sandboxApi } from '../api/client';

const SANDBOX_ID = 'sb-test-001';

function mockFetchOnce(status: number, body: unknown): typeof fetch {
  const original = globalThis.fetch;
  const mocked = (async (_url: string, _init?: RequestInit) =>
    new Response(JSON.stringify(body), {
      status,
      headers: { 'content-type': 'application/json' },
    })) as unknown as typeof fetch;
  globalThis.fetch = mocked;
  return original;
}

test('sandboxApi.resume throws ApiError(202) when the resume did not finish within the request budget', async () => {
  const original = mockFetchOnce(202, {
    sandboxID: SANDBOX_ID,
    state: 'resuming',
    message: `the resume of sandbox ${SANDBOX_ID} did not finish within the request budget`,
  });
  try {
    await assert.rejects(
      () => sandboxApi.resume(SANDBOX_ID),
      (err: unknown) => {
        assert.ok(err instanceof ApiError);
        assert.equal(err.status, 202);
        assert.match(err.message, /did not finish within the request budget/);
        return true;
      },
    );
  } finally {
    globalThis.fetch = original;
  }
});

test('sandboxApi.resume resolves without error on 201 (resume finished within the request budget)', async () => {
  const original = mockFetchOnce(201, { sandboxID: SANDBOX_ID, state: 'running' });
  try {
    await sandboxApi.resume(SANDBOX_ID);
  } finally {
    globalThis.fetch = original;
  }
});
