#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the layered EROFS rootfs install-time preflight
# (scripts/common/erofs_preflight.sh). Everything here is advisory, so these
# tests check what gets logged vs warned, not any install.sh side effect.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
PREFLIGHT_LIB="${ONE_CLICK_DIR}/scripts/common/erofs_preflight.sh"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

assertEquals() {
  local want="$1" got="$2" label="$3"
  [[ "${want}" == "${got}" ]] || fail "${label}: got '${got}' want '${want}'"
}

assertContains() {
  local haystack="$1" needle="$2" label="$3"
  [[ "${haystack}" == *"${needle}"* ]] || fail "${label}: '${haystack}' does not contain '${needle}'"
}

# Capture log()/warn() instead of printing: defined before sourcing the
# library, so its own "if ! type log" fallbacks never kick in.
LOG_OUT=()
WARN_OUT=()
log() { LOG_OUT+=("$*"); }
warn() { WARN_OUT+=("$*"); }

# shellcheck source=../scripts/common/erofs_preflight.sh
source "${PREFLIGHT_LIB}"

reset_capture() {
  LOG_OUT=()
  WARN_OUT=()
}

unset_s3_env() {
  unset CUBE_ARTIFACT_STORE_BACKEND CUBE_S3_ENDPOINT CUBE_S3_BUCKET \
    CUBE_S3_ACCESS_KEY_ID CUBE_S3_SECRET_ACCESS_KEY CUBE_S3_ACCESS_KEY CUBE_S3_SECRET_KEY \
    2>/dev/null || true
}

echo "== erofs_rootfs_format normalization"
unset CUBE_ROOTFS_FORMAT 2>/dev/null || true
assertEquals "" "$(erofs_rootfs_format)" "unset"
CUBE_ROOTFS_FORMAT="ext4"
assertEquals "ext4" "$(erofs_rootfs_format)" "ext4"
CUBE_ROOTFS_FORMAT="EROFS"
assertEquals "erofs" "$(erofs_rootfs_format)" "upper case"
CUBE_ROOTFS_FORMAT=" erofs "
assertEquals "erofs" "$(erofs_rootfs_format)" "surrounding whitespace"
unset CUBE_ROOTFS_FORMAT

echo "== erofs_rootfs_format_hint: unset and ext4 are silent"
reset_capture
unset_s3_env
unset CUBE_ROOTFS_FORMAT 2>/dev/null || true
erofs_rootfs_format_hint control
assertEquals 0 "${#LOG_OUT[@]}" "unset: no log"
assertEquals 0 "${#WARN_OUT[@]}" "unset: no warn"

reset_capture
CUBE_ROOTFS_FORMAT="ext4"
erofs_rootfs_format_hint control
assertEquals 0 "${#LOG_OUT[@]}" "ext4: no log"
assertEquals 0 "${#WARN_OUT[@]}" "ext4: no warn"
unset CUBE_ROOTFS_FORMAT

echo "== erofs_rootfs_format_hint: invalid value warns"
reset_capture
CUBE_ROOTFS_FORMAT="xfs"
erofs_rootfs_format_hint control
assertEquals 1 "${#WARN_OUT[@]}" "invalid value: one warning"
assertContains "${WARN_OUT[0]:-}" "neither ext4 nor erofs" "invalid value warning text"
unset CUBE_ROOTFS_FORMAT

echo "== erofs_rootfs_format_hint: erofs + compute role logs, does not warn"
reset_capture
CUBE_ROOTFS_FORMAT="erofs"
erofs_rootfs_format_hint compute
assertEquals 0 "${#WARN_OUT[@]}" "compute role: no warn"
assertEquals 1 "${#LOG_OUT[@]}" "compute role: one log"
assertContains "${LOG_OUT[0]:-}" "no effect on a compute node" "compute role log text"
unset CUBE_ROOTFS_FORMAT

echo "== erofs_rootfs_format_hint: erofs + CUBE_ARTIFACT_STORE_BACKEND=fs is silent"
reset_capture
unset_s3_env
CUBE_ROOTFS_FORMAT="erofs"
CUBE_ARTIFACT_STORE_BACKEND="fs"
erofs_rootfs_format_hint control
assertEquals 0 "${#LOG_OUT[@]}" "fs backend: no log"
assertEquals 0 "${#WARN_OUT[@]}" "fs backend: no warn"
unset CUBE_ROOTFS_FORMAT CUBE_ARTIFACT_STORE_BACKEND

echo "== erofs_rootfs_format_hint: erofs + complete CUBE_S3_* is silent"
reset_capture
unset_s3_env
CUBE_ROOTFS_FORMAT="erofs"
CUBE_S3_ENDPOINT="http://minio:9000"
CUBE_S3_BUCKET="cube-volumes"
CUBE_S3_ACCESS_KEY_ID="ak"
CUBE_S3_SECRET_ACCESS_KEY="sk"
erofs_rootfs_format_hint control
assertEquals 0 "${#WARN_OUT[@]}" "complete S3: no warn"
unset_s3_env
unset CUBE_ROOTFS_FORMAT

echo "== erofs_rootfs_format_hint: erofs + partial CUBE_S3_* warns"
reset_capture
unset_s3_env
CUBE_ROOTFS_FORMAT="erofs"
CUBE_S3_ENDPOINT="http://minio:9000"
# Bucket/keys deliberately left unset.
erofs_rootfs_format_hint control
assertEquals 1 "${#WARN_OUT[@]}" "partial S3: one warning"
assertContains "${WARN_OUT[0]:-}" "needs an artifact object store" "partial S3 warning text"
unset_s3_env
unset CUBE_ROOTFS_FORMAT

echo "== erofs_rootfs_format_hint: legacy CUBE_S3_ACCESS_KEY/CUBE_S3_SECRET_KEY accepted"
reset_capture
unset_s3_env
CUBE_ROOTFS_FORMAT="erofs"
CUBE_S3_ENDPOINT="http://minio:9000"
CUBE_S3_BUCKET="cube-volumes"
CUBE_S3_ACCESS_KEY="ak-legacy"
CUBE_S3_SECRET_KEY="sk-legacy"
erofs_rootfs_format_hint control
assertEquals 0 "${#WARN_OUT[@]}" "legacy keys: no warn"
unset_s3_env
unset CUBE_ROOTFS_FORMAT

echo "== erofs_existing_ancestor"
TMP_ROOT="$(mktemp -d)"
mkdir -p "${TMP_ROOT}/exists"
assertEquals "${TMP_ROOT}/exists" "$(erofs_existing_ancestor "${TMP_ROOT}/exists")" "existing dir returns itself"
assertEquals "${TMP_ROOT}/exists" "$(erofs_existing_ancestor "${TMP_ROOT}/exists/missing/deeper")" "missing descendants walk up to existing ancestor"

echo "== erofs_reflink_probe with erofs_reflink_clone overridden"
ORIGINAL_EROFS_REFLINK_CLONE="$(declare -f erofs_reflink_clone)"
erofs_reflink_clone() { return 0; }
assertEquals supported "$(erofs_reflink_probe "${TMP_ROOT}/exists")" "rc=0 -> supported"
assertEquals 0 "$(find "${TMP_ROOT}/exists" -maxdepth 1 -name '.cube-reflink-probe.*' | wc -l | tr -d ' ')" "scratch dir removed after supported probe"

erofs_reflink_clone() { return 1; }
assertEquals unsupported "$(erofs_reflink_probe "${TMP_ROOT}/exists")" "rc=1 -> unsupported"
assertEquals 0 "$(find "${TMP_ROOT}/exists" -maxdepth 1 -name '.cube-reflink-probe.*' | wc -l | tr -d ' ')" "scratch dir removed after unsupported probe"

erofs_reflink_clone() { return 2; }
assertEquals unknown "$(erofs_reflink_probe "${TMP_ROOT}/exists")" "rc=2 -> unknown"
assertEquals 0 "$(find "${TMP_ROOT}/exists" -maxdepth 1 -name '.cube-reflink-probe.*' | wc -l | tr -d ' ')" "scratch dir removed after unknown probe"

eval "${ORIGINAL_EROFS_REFLINK_CLONE}"

echo "== check_template_dir_reflink_preflight"
ORIGINAL_EROFS_REFLINK_PROBE="$(declare -f erofs_reflink_probe)"
run_check_with_probe() {
  local probe_result="$1"
  erofs_reflink_probe() { printf '%s\n' "${probe_result}"; }
  check_template_dir_reflink_preflight
  eval "${ORIGINAL_EROFS_REFLINK_PROBE}"
}

reset_capture
CUBE_SANDBOX_INSTALL_ROOT="$(mktemp -d)"
unset CUBE_ROOTFS_FORMAT 2>/dev/null || true
run_check_with_probe unsupported
assertEquals 0 "${#WARN_OUT[@]}" "unsupported + format unset: no WARNING"
if [[ "${#LOG_OUT[@]}" -eq 0 ]]; then
  fail "unsupported + format unset: expected a log line"
fi

reset_capture
CUBE_ROOTFS_FORMAT="erofs"
run_check_with_probe unsupported
assertEquals 1 "${#WARN_OUT[@]}" "unsupported + format=erofs: warns"
unset CUBE_ROOTFS_FORMAT

reset_capture
run_check_with_probe supported
found=0
for line in "${LOG_OUT[@]:-}"; do
  [[ "${line}" == *"supports reflink"* ]] && found=1
done
[[ "${found}" -eq 1 ]] || fail "supported: expected a log line mentioning 'supports reflink'"
assertEquals 0 "${#WARN_OUT[@]}" "supported: no warn"

echo "== erofs_reflink_probe real probe"
result="$(erofs_reflink_probe "${TMP_ROOT}/exists")"
case "${result}" in
  supported|unsupported|unknown) ;;
  *) fail "real probe returned unexpected value '${result}'" ;;
esac
leftover="$(find "${TMP_ROOT}/exists" -maxdepth 1 -name '.cube-reflink-probe.*' | wc -l | tr -d ' ')"
assertEquals 0 "${leftover}" "real probe leaves no scratch dir behind"

rm -rf "${TMP_ROOT}"
rm -rf "${CUBE_SANDBOX_INSTALL_ROOT:-}"
unset CUBE_SANDBOX_INSTALL_ROOT

echo "== env.example has no active CUBE_ROOTFS_FORMAT / CUBE_TEMPLATE_CENTER_EROFS_* / CUBELET_EROFS_* lines"
ENV_EXAMPLE="${ONE_CLICK_DIR}/env.example"
if grep -nE '^(CUBE_ROOTFS_FORMAT|CUBE_TEMPLATE_CENTER_EROFS_|CUBELET_EROFS_)' "${ENV_EXAMPLE}" >/tmp/erofs_env_active.$$; then
  fail "env.example has active (uncommented) erofs setting(s): $(cat /tmp/erofs_env_active.$$)"
fi
rm -f /tmp/erofs_env_active.$$

echo "== install.sh only upserts CUBE_ROOTFS_FORMAT inside an unset-guard"
INSTALL_SH="${ONE_CLICK_DIR}/install.sh"
upsert_lines="$(grep -n 'upsert_env_kv.*"CUBE_ROOTFS_FORMAT"' "${INSTALL_SH}" | cut -d: -f1)"
upsert_count="$(printf '%s\n' "${upsert_lines}" | grep -c . || true)"
assertEquals 1 "${upsert_count}" "exactly one CUBE_ROOTFS_FORMAT upsert"
if [[ -n "${upsert_lines}" ]]; then
  prev_line_no=$((upsert_lines - 1))
  prev_line="$(sed -n "${prev_line_no}p" "${INSTALL_SH}")"
  assertContains "${prev_line}" 'if [[ -n "${CUBE_ROOTFS_FORMAT:-}" ]]' "upsert is guarded by an unset check"
fi

echo
if (( failures > 0 )); then
  echo "erofs preflight tests: ${failures} failure(s)" >&2
  exit 1
fi
echo "erofs preflight tests: OK"
