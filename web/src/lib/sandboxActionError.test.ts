// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import assert from 'node:assert/strict';
import test from 'node:test';
import { ApiError } from './api';
import { formatSandboxActionError } from './sandboxActionError';

const t = (key: string) => key;

test('metadata failures are distinct from resume capacity and state conflicts', () => {
  assert.equal(
    formatSandboxActionError(
      new ApiError(202, `the resume of sandbox sb-test did not finish within the request budget`),
      t,
    ),
    'errors.resumeStillRunning',
  );
  assert.equal(
    formatSandboxActionError(
      new ApiError(
        500,
        'resource admission unavailable: sandbox metadata could not be read or validated',
      ),
      t,
    ),
    'errors.admissionMetadata',
  );
  assert.equal(
    formatSandboxActionError(
      new ApiError(
        409,
        'resume rejected by paused_resource_release_ratio policy: need 1024MB + used 2048MB > mem quota 2048MB',
      ),
      t,
    ),
    'errors.resumeCapacityDetail',
  );
  assert.equal(
    formatSandboxActionError(
      new ApiError(409, 'resume rejected by sandbox count: sandbox count 2 >= quota 2'),
      t,
    ),
    'errors.resumeCapacity',
  );
  assert.equal(
    formatSandboxActionError(new ApiError(409, 'sandbox is already running'), t),
    'errors.conflict',
  );
  assert.equal(
    formatSandboxActionError(new ApiError(500, 'unrelated backend error'), t),
    'errors.actionFailed',
  );
});
