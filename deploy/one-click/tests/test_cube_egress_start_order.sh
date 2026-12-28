#!/usr/bin/env bash
# Startup order: the host wrapper must create the CubeEgress container
# before Cubelet can attach. CubeEgress itself waits for the ready file.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
START_SH="${SCRIPT_DIR}/../scripts/systemd/cube-egress-start.sh"

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

grep -Fq 'docker create' "${START_SH}" || fail "cube-egress-start.sh must create the container"
if grep -Fq 'wait_for_l3_fallback_ready' "${START_SH}"; then
    fail "cube-egress-start.sh must not wait for the ready file before the container exists"
fi

create_line="$(grep -n 'docker create' "${START_SH}" | head -n1 | cut -d: -f1)"
start_line="$(grep -n 'docker start' "${START_SH}" | head -n1 | cut -d: -f1)"
[[ -n "${create_line}" && -n "${start_line}" && "${create_line}" -lt "${start_line}" ]] \
    || fail "cube-egress-start.sh must create the container before starting it"

echo "cube-egress start order: PASS"
