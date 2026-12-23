#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for host SELinux / AppArmor preflight check in install.sh and
# env.example documentation wiring.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
INSTALL_SH="${ONE_CLICK_DIR}/install.sh"
ENV_EXAMPLE="${ONE_CLICK_DIR}/env.example"

# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }

assert_contains() {
  local haystack="$1" needle="$2" label="$3"
  [[ "${haystack}" == *"${needle}"* ]] || fail "${label}: expected '${needle}' in:\n${haystack}"
}

assert_not_contains() {
  local haystack="$1" needle="$2" label="$3"
  [[ "${haystack}" != *"${needle}"* ]] || fail "${label}: did not expect '${needle}' in:\n${haystack}"
}

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "== syntax checks"
bash -n "${INSTALL_SH}" "${BASH_SOURCE[0]}"

# Extract check_lsm_preflight from install.sh so tests exercise the real
# production function together with lib/common.sh's validate_bool_01, warn, and die.
INSTALL_FN="$(sed -n '/^check_lsm_preflight() {/,/^}/p' "${INSTALL_SH}")"
[[ -n "${INSTALL_FN}" ]] || fail "check_lsm_preflight not found in ${INSTALL_SH}"
eval "${INSTALL_FN}"

printf '1\n' > "${TMP_DIR}/se_1"
printf '0\n' > "${TMP_DIR}/se_0"
printf 'Y\n' > "${TMP_DIR}/aa_y"
printf 'N\n' > "${TMP_DIR}/aa_n"

SE_MISSING="${TMP_DIR}/se_missing"
AA_MISSING="${TMP_DIR}/aa_missing"

echo "== install.sh: clean / permissive / disabled hosts pass silently"
out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${SE_MISSING}" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${AA_MISSING}" \
    check_lsm_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "missing sysfs should pass silently (got: ${out})"

out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_0" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_n" \
    check_lsm_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "permissive SELinux + disabled AppArmor should pass silently (got: ${out})"

echo "== install.sh: SELinux enforcing warns and blocks installation"
if out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_n" \
    check_lsm_preflight 2>&1
)"; then
  fail "SELinux enforcing should fail preflight"
fi
assert_contains "${out}" "[one-click] WARNING: SELinux is in enforcing mode" "install SELinux warn"
assert_contains "${out}" "permissive mode" "install SELinux permissive hint"
assert_contains "${out}" "reduces system protection" "install security caveat"
assert_contains "${out}" "[one-click] ERROR: Host LSM preflight check failed." "install blocking error"
assert_contains "${out}" "ONE_CLICK_SKIP_LSM_CHECK=1" "install skip hint"
assert_not_contains "${out}" "AppArmor is enabled" "SELinux-only should not warn AppArmor"

echo "== install.sh: AppArmor enabled warns and blocks installation"
if out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_0" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y" \
    check_lsm_preflight 2>&1
)"; then
  fail "AppArmor enabled should fail preflight"
fi
assert_contains "${out}" "[one-click] WARNING: AppArmor is enabled on this host" "install AppArmor warn"
assert_contains "${out}" "Docker AppArmor policy" "install AppArmor policy hint"
assert_contains "${out}" "reduces system protection" "install security caveat"
assert_contains "${out}" "[one-click] ERROR: Host LSM preflight check failed." "install blocking error"
assert_contains "${out}" "ONE_CLICK_SKIP_LSM_CHECK=1" "install skip hint"
assert_not_contains "${out}" "SELinux is in enforcing mode" "AppArmor-only should not warn SELinux"

echo "== install.sh: both SELinux enforcing and AppArmor enabled warn and block"
if out="$(
  NO_COLOR=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y" \
    check_lsm_preflight 2>&1
)"; then
  fail "both LSMs active should fail preflight"
fi
assert_contains "${out}" "SELinux is in enforcing mode" "install both SELinux warn"
assert_contains "${out}" "AppArmor is enabled on this host" "install both AppArmor warn"
assert_contains "${out}" "[one-click] ERROR: Host LSM preflight check failed." "install both blocking error"

echo "== install.sh: ONE_CLICK_SKIP_LSM_CHECK=1 skips immediately and stays silent"
out="$(
  NO_COLOR=1 \
  ONE_CLICK_SKIP_LSM_CHECK=1 \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${TMP_DIR}/se_1" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${TMP_DIR}/aa_y" \
    check_lsm_preflight 2>&1
)"
[[ -z "${out}" ]] || fail "skip=1 should return silently without checking (got: ${out})"

echo "== install.sh: invalid ONE_CLICK_SKIP_LSM_CHECK rejected via validate_bool_01"
if out="$(
  ONE_CLICK_SKIP_LSM_CHECK=yes \
  ONE_CLICK_SELINUX_ENFORCE_PATH="${SE_MISSING}" \
  ONE_CLICK_APPARMOR_ENABLED_PATH="${AA_MISSING}" \
    check_lsm_preflight 2>&1
)"; then
  fail "invalid ONE_CLICK_SKIP_LSM_CHECK should fail"
fi
assert_contains "${out}" "ONE_CLICK_SKIP_LSM_CHECK must be 0 or 1" "install invalid flag msg"

echo "== wiring checks (install.sh, env.example)"
grep -Fq "check_lsm_preflight" "${INSTALL_SH}" \
  || fail "install.sh must invoke check_lsm_preflight"
grep -Fq 'validate_bool_01 "${skip}" "ONE_CLICK_SKIP_LSM_CHECK"' "${INSTALL_SH}" \
  || fail "install.sh must reuse validate_bool_01"
grep -Fq "# ONE_CLICK_SKIP_LSM_CHECK=1" "${ENV_EXAMPLE}" \
  || fail "env.example must document commented ONE_CLICK_SKIP_LSM_CHECK"

echo "lsm preflight tests OK"
