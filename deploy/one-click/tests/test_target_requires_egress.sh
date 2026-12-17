#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Issue #2731: `systemctl restart cube-sandbox-control.target` used to exit 0
# while cube-sandbox-cube-egress.service sat failed (Wants= semantics), so a
# dead egress (9091 not listening, sandbox egress degraded) was invisible.
# Both role targets must Require cube-sandbox-cube-egress.service so a failed
# egress start job fails the target. cube-sandbox-cube-egress-net.service
# stays a Want= by documented design: missing TPROXY rules degrade interception
# but the container and its loopback admin API keep running, and quickcheck
# reports the missing rules.

set -euo pipefail

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${TESTS_DIR}/.." && pwd)"

CONTROL_TARGET="${ONE_CLICK_DIR}/systemd/cube-sandbox-control.target"
COMPUTE_TARGET="${ONE_CLICK_DIR}/systemd/cube-sandbox-compute.target"

fail() { echo "FAIL: $*" >&2; exit 1; }

assert_contains() {
  local path="$1" needle="$2"
  grep -Fq -- "${needle}" "${path}" || fail "expected ${path} to contain '${needle}'"
}

assert_not_contains() {
  local path="$1" needle="$2"
  if grep -Fq -- "${needle}" "${path}"; then
    fail "expected ${path} not to contain '${needle}'"
  fi
}

for target_file in "${CONTROL_TARGET}" "${COMPUTE_TARGET}"; do
  assert_contains "${target_file}" "Requires=cube-sandbox-cube-egress.service"
  assert_contains "${target_file}" "Wants=cube-sandbox-cube-egress-net.service"
  # net stays a Want=, never a hard requirement, on both role targets.
  assert_not_contains "${target_file}" "Requires=cube-sandbox-cube-egress-net.service"
done

# The egress unit itself keeps its own documented dependencies untouched
# (docker + cubelet required; net wanted), and remains PartOf= both targets so
# target stop/restart still propagates to it.
EGRESS_UNIT="${ONE_CLICK_DIR}/systemd/cube-sandbox-cube-egress.service"
assert_contains "${EGRESS_UNIT}" "Requires=docker.service cube-sandbox-cubelet.service"
assert_contains "${EGRESS_UNIT}" "PartOf=cube-sandbox-control.target cube-sandbox-compute.target"

echo "test_target_requires_egress: all assertions passed"
