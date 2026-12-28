// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import assert from 'node:assert/strict';
import test, { type TestContext } from 'node:test';
import { sandboxApi, type SandboxResumeRequest } from '../api/client';

async function resumeBody(t: TestContext, body?: SandboxResumeRequest) {
  const storage = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: { getItem: () => null },
  });
  t.after(() => {
    if (storage) Object.defineProperty(globalThis, 'localStorage', storage);
    else Reflect.deleteProperty(globalThis, 'localStorage');
  });

  const respond: typeof fetch = async () => Response.json({ sandboxID: 'sb-1' }, { status: 201 });
  const request = t.mock.method(globalThis, 'fetch', respond);
  await sandboxApi.resume('sb-1', body);

  const [url, init] = request.mock.calls[0].arguments;
  assert.equal(url, '/sandboxes/sb-1/resume');
  assert.equal(init?.method, 'POST');
  assert.equal(new Headers(init?.headers).get('content-type'), 'application/json');
  return JSON.parse(String(init?.body));
}

test('resume omits timeout from the default request body', async (t) => {
  assert.deepEqual(await resumeBody(t), { autoPause: false });
});

for (const timeout of [-1, 0, 15, 600, 2147483647, null]) {
  test(`resume forwards an explicit timeout of ${timeout}`, async (t) => {
    const body = await resumeBody(t, { timeout, autoPause: true });
    assert.deepEqual(body, { timeout, autoPause: true });
  });
}
