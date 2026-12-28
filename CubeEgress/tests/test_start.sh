#!/usr/bin/env bash
# Unit tests for CubeEgress/start.sh listener configuration helpers.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EGRESS_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

# shellcheck source=../start.sh
source "${EGRESS_DIR}/start.sh"

reset_conf() {
    cp "${EGRESS_DIR}/nginx.conf" "${TMP_DIR}/nginx.conf"
    rm -f "${TMP_DIR}/metrics_server.inc"
    NGINX_CONF="${TMP_DIR}/nginx.conf"
    METRICS_INCLUDE_PATH="${TMP_DIR}/metrics_server.inc"
    unset CUBE_EGRESS_ADMIN_PORT CUBE_EGRESS_METRICS_LISTEN
}

# 1. Default: admin listens on loopback 127.0.0.1:9091; dedicated metrics listener is disabled.
reset_conf
configure_admin_port
configure_metrics_listener
grep -Fq "listen 127.0.0.1:9091;" "${NGINX_CONF}"
grep -Fq "dedicated metrics listener disabled" "${METRICS_INCLUDE_PATH}"
if grep -Fq "listen " "${METRICS_INCLUDE_PATH}"; then
    echo "FAIL: default config must not enable dedicated metrics listener" >&2
    exit 1
fi

# 2. Pod-network mode: dedicated metrics server binds Pod IP + port, exposes only /metrics,
#    and leaves admin server strictly on 127.0.0.1:9091.
reset_conf
CUBE_EGRESS_METRICS_LISTEN="10.244.0.15:19091"
configure_admin_port
configure_metrics_listener
grep -Fq "listen 127.0.0.1:9091;" "${NGINX_CONF}"
grep -Fq "listen 10.244.0.15:19091;" "${METRICS_INCLUDE_PATH}"
grep -Fq "location = /metrics {" "${METRICS_INCLUDE_PATH}"
grep -Fq "return 404;" "${METRICS_INCLUDE_PATH}"
if grep -Fq "/admin/v1/" "${METRICS_INCLUDE_PATH}"; then
    echo "FAIL: dedicated metrics server must not expose /admin/v1/" >&2
    exit 1
fi

# 3. Custom admin port + custom metrics port work together.
reset_conf
CUBE_EGRESS_ADMIN_PORT="19090"
CUBE_EGRESS_METRICS_LISTEN="10.244.0.15:19091"
configure_admin_port
configure_metrics_listener
grep -Fq "listen 127.0.0.1:19090;" "${NGINX_CONF}"
grep -Fq "listen 10.244.0.15:19091;" "${METRICS_INCLUDE_PATH}"

# 4. Reject invalid CUBE_EGRESS_METRICS_LISTEN values and port collisions with admin port.
expect_metrics_fail() {
    local bad="$1"
    reset_conf
    if (
        CUBE_EGRESS_METRICS_LISTEN="${bad}"
        configure_metrics_listener >/dev/null 2>&1
    ); then
        echo "FAIL: expected failure for CUBE_EGRESS_METRICS_LISTEN=${bad}" >&2
        exit 1
    fi
}

expect_metrics_fail "10.244.0.15"
expect_metrics_fail "not-an-ip:19091"
expect_metrics_fail "999.0.0.1:19091"
expect_metrics_fail "10.244.0.15:0"
expect_metrics_fail "10.244.0.15:65536"
expect_metrics_fail "10.244.0.15:9091"
expect_metrics_fail "10.244.0.15:19091; evil"

# 5. Drop a leftover ready file, wait for the current attach, then fail
# closed on timeout. The host start script must not wait before the
# container exists.
start_sh="${EGRESS_DIR}/start.sh"
rm_line="$(grep -n 'rm -f "${CUBE_EGRESS_L3_FALLBACK_READY' "${start_sh}" | head -n1 | cut -d: -f1)"
wait_line="$(grep -n 'wait_for_l3_fallback_ready$' "${start_sh}" | tail -n1 | cut -d: -f1)"
nginx_line="$(grep -n 'exec "${NGINX_BIN}"' "${start_sh}" | head -n1 | cut -d: -f1)"
if [[ -z "${rm_line}" || -z "${wait_line}" || -z "${nginx_line}" ]] \
    || (( rm_line >= wait_line || wait_line >= nginx_line )); then
    echo "FAIL: CubeEgress start.sh must drop leftover ready, wait, then exec nginx" >&2
    exit 1
fi

# 6. Wait for the L3 fallback ready file, then fail closed on timeout.
READY_PATH="${TMP_DIR}/.l3-fallback-ready"
: > "${READY_PATH}"
CUBE_EGRESS_L3_FALLBACK_READY="${READY_PATH}" CUBE_EGRESS_L3_FALLBACK_WAIT_SECONDS=1 \
    wait_for_l3_fallback_ready >/dev/null
if (
    CUBE_EGRESS_L3_FALLBACK_READY="${TMP_DIR}/missing-l3-fallback-ready"
    CUBE_EGRESS_L3_FALLBACK_WAIT_SECONDS=1
    wait_for_l3_fallback_ready >/dev/null 2>&1
); then
    echo "FAIL: missing L3 fallback ready file must fail startup" >&2
    exit 1
fi

echo "cube-egress test_start.sh: PASS"
