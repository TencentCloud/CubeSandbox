#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for host SELinux preflight checks in install.sh and
# online-install.sh, plus env.example documentation wiring.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
INSTALL_SH="${ONE_CLICK_DIR}/install.sh"
ONLINE_INSTALL_SH="${ONE_CLICK_DIR}/online-install.sh"
ENV_EXAMPLE="${ONE_CLICK_DIR}/env.example"

# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

assert_contains() {
  local haystack="$1" needle="$2" label="$3"
  [[ "${haystack}" == *"${needle}"* ]] || fail "${label}: expected '${needle}' in:\n${haystack}"
}

assert_eq() {
  local want="$1" got="$2" label="$3"
  [[ "${got}" == "${want}" ]] || fail "${label}: want '${want}', got '${got}'"
}

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "== syntax checks"
for f in "${INSTALL_SH}" "${ONLINE_INSTALL_SH}" "${BASH_SOURCE[0]}"; do
  bash -n "${f}"
done

# Extract check_selinux_preflight from install.sh so tests exercise the real
# production function together with lib/common.sh's validate_bool_01, log, warn, and die.
INSTALL_FN="$(sed -n '/^check_selinux_preflight() {/,/^}/p' "${INSTALL_SH}")"
[[ -n "${INSTALL_FN}" ]] || fail "check_selinux_preflight not found in ${INSTALL_SH}"
eval "${INSTALL_FN}"

# Extract check_selinux_preflight from online-install.sh under a separate name.
ONLINE_FN="$(sed -n '/^check_selinux_preflight() {/,/^}/p' "${ONLINE_INSTALL_SH}" | sed '1s/^check_selinux_preflight/online_check_selinux_preflight/')"
[[ -n "${ONLINE_FN}" ]] || fail "check_selinux_preflight not found in ${ONLINE_INSTALL_SH}"
eval "${ONLINE_FN}"

printf '1\n' > "${TMP_DIR}/se_1"
printf '0\n' > "${TMP_DIR}/se_0"
SE_MISSING="${TMP_DIR}/se_missing"

echo "== install.sh: disabled / permissive hosts pass silently"
out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${SE_MISSING}" \
    check_selinux_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "missing sysfs should pass silently (got: ${out})"

out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_0" \
    check_selinux_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "permissive SELinux should pass silently (got: ${out})"

echo "== install.sh: SELinux enforcing warns and blocks installation"
if out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    check_selinux_preflight 2>&1
)"; then
  fail "SELinux enforcing should fail preflight"
fi
assert_contains "${out}" "[one-click] WARNING: SELinux is in enforcing mode" "install SELinux warn"
assert_contains "${out}" "reduces system protection" "install security caveat"
assert_contains "${out}" "[one-click] ERROR: Host SELinux preflight check failed (SELinux is enforcing)." "install blocking error"
assert_contains "${out}" "sudo setenforce 0" "install setenforce hint"
assert_contains "${out}" "/etc/selinux/config" "install persistent config hint"
assert_contains "${out}" "ONE_CLICK_SKIP_SELINUX_CHECK=1" "install skip hint"

echo "== install.sh: ONE_CLICK_SKIP_SELINUX_CHECK=1 skips and logs"
out="$(
  NO_COLOR=1 \
  ONE_CLICK_SKIP_SELINUX_CHECK=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    check_selinux_preflight 2>&1
)"
assert_contains "${out}" "ONE_CLICK_SKIP_SELINUX_CHECK=1" "install skip log"

echo "== install.sh: invalid ONE_CLICK_SKIP_SELINUX_CHECK rejected via validate_bool_01"
if out="$(
  ONE_CLICK_SKIP_SELINUX_CHECK=yes \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${SE_MISSING}" \
    check_selinux_preflight 2>&1
)"; then
  fail "invalid ONE_CLICK_SKIP_SELINUX_CHECK should fail"
fi
assert_contains "${out}" "ONE_CLICK_SKIP_SELINUX_CHECK must be 0 or 1" "install invalid flag msg"

echo "== online-install.sh: disabled / permissive hosts pass silently"
out="$(
  ONE_CLICK_SELINUX_ENFORCE_PATH="${SE_MISSING}" \
    online_check_selinux_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "online-install missing sysfs should pass silently (got: ${out})"

out="$(
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_0" \
    online_check_selinux_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "online-install permissive SELinux should pass silently (got: ${out})"

echo "== online-install.sh: SELinux enforcing blocks with exit code 3"
rc=0
out="$(
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    online_check_selinux_preflight 2>&1
)" || rc=$?
assert_eq "3" "${rc}" "online-install enforcing exit code"
assert_contains "${out}" "[online-install] ERROR: Host SELinux preflight check failed (SELinux is enforcing)." "online-install error msg"
assert_contains "${out}" "sudo setenforce 0" "online-install setenforce hint"
assert_contains "${out}" "ONE_CLICK_SKIP_SELINUX_CHECK=1" "online-install skip hint"

echo "== online-install.sh: ONE_CLICK_SKIP_SELINUX_CHECK=1 skips and logs"
out="$(
  ONE_CLICK_SKIP_SELINUX_CHECK=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
    online_check_selinux_preflight 2>&1
)"
assert_contains "${out}" "ONE_CLICK_SKIP_SELINUX_CHECK=1" "online-install skip log"

echo "== online-install.sh: invalid ONE_CLICK_SKIP_SELINUX_CHECK exits 2"
rc=0
out="$(
  ONE_CLICK_SKIP_SELINUX_CHECK=yes \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${SE_MISSING}" \
    online_check_selinux_preflight 2>&1
)" || rc=$?
assert_eq "2" "${rc}" "online-install invalid flag exit code"
assert_contains "${out}" "ONE_CLICK_SKIP_SELINUX_CHECK must be 0 or 1" "online-install invalid flag msg"

echo "== wiring checks (install.sh, online-install.sh, env.example)"
grep -qx 'check_selinux_preflight' "${INSTALL_SH}" \
  || fail "install.sh must invoke check_selinux_preflight"
grep -Fq 'validate_bool_01 "${skip}" "ONE_CLICK_SKIP_SELINUX_CHECK"' "${INSTALL_SH}" \
  || fail "install.sh must reuse validate_bool_01"
grep -qx '  check_selinux_preflight' "${ONLINE_INSTALL_SH}" \
  || fail "online-install.sh must invoke check_selinux_preflight"
grep -Fq "# ONE_CLICK_SKIP_SELINUX_CHECK=1" "${ENV_EXAMPLE}" \
  || fail "env.example must document commented ONE_CLICK_SKIP_SELINUX_CHECK"

echo "selinux preflight tests OK"
