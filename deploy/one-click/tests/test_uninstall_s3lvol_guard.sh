#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Tests for the CubeS3lvol safety guard in uninstall.sh. The script cannot be
# sourced (it sets shell options and dispatches), so the functions are
# extracted with awk and exercised with stubs.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
UNINSTALL="${ONE_CLICK_DIR}/scripts/one-click/uninstall.sh"
TMP_DIR="$(mktemp -d)"
trap 'command rm -rf "${TMP_DIR}"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

extract_func() {
  local fn="$1" out="$2"
  awk -v fn="${fn}" '$0 == fn "() {" { on = 1 } on { print } on && $0 == "}" { exit }' \
    "${UNINSTALL}" > "${out}"
  [[ -s "${out}" ]] || fail "could not extract ${fn} from uninstall.sh"
}

FUNCS="${TMP_DIR}/funcs.sh"
: > "${FUNCS}"
for fn in cube_unit_names stop_and_remove_units stop_remaining_processes \
          cubes3lvol_target_pids cubes3lvol_rcow_nvme_nqns \
          assert_no_s3lvol_target report_s3lvol_nvme_leftovers remove_data; do
  extract_func "${fn}" "${TMP_DIR}/${fn}.sh"
  cat "${TMP_DIR}/${fn}.sh" >> "${FUNCS}"
done
grep -q '^cubes3lvol_target_pids()' "${UNINSTALL}" || fail "target probe missing"
grep -q '^assert_no_s3lvol_target()' "${UNINSTALL}" || fail "pre-delete guard missing"
grep -q '^report_s3lvol_nvme_leftovers()' "${UNINSTALL}" || fail "NVMe reporter missing"

systemctl_calls="${TMP_DIR}/systemctl.calls"
rm_calls="${TMP_DIR}/rm.calls"
pkill_calls="${TMP_DIR}/pkill.calls"
report_calls="${TMP_DIR}/report.calls"
: > "${systemctl_calls}"
: > "${rm_calls}"
: > "${pkill_calls}"
: > "${report_calls}"

TOOLBOX_ROOT="${TMP_DIR}/toolbox"
SYSTEMD_UNIT_DIR="${TMP_DIR}/units"
RUNTIME_DIR="${TMP_DIR}/runtime"
LOG_DIR="${TMP_DIR}/log"
PROC_ROOT="${TMP_DIR}/proc"
NVME_ROOT="${TMP_DIR}/nvme"
RCOW_RPC_SOCK="${TMP_DIR}/rcow/s3lvol.sock"
mkdir -p "${TOOLBOX_ROOT}" "${SYSTEMD_UNIT_DIR}" "${RUNTIME_DIR}" "${LOG_DIR}" "${PROC_ROOT}" "${NVME_ROOT}"

systemctl() { printf '%s\n' "$*" >> "${systemctl_calls}"; }
rm() { printf '%s\n' "$*" >> "${rm_calls}"; }
pkill() { printf '%s\n' "$*" >> "${pkill_calls}"; }
killall() { :; }
sleep() { :; }
log() { :; }
warn() { printf 'WARN: %s\n' "$*" >&2; }
die() { printf 'DIE: %s\n' "$*" >&2; exit 1; }
report_leftover() { printf '%s|%s\n' "$1" "$2" >> "${report_calls}"; check_failed=1; }
clear_path_preserving_mountpoint() { :; }
systemd_available() { return 0; }

add_proc() {
  local pid="$1" exe="$2" state="${3:-S}" with_sock="${4:-0}" uid="${5:-0}"
  local dir="${PROC_ROOT}/${pid}"
  mkdir -p "${dir}" "$(dirname "${exe}")"
  [[ -e "${exe}" ]] || : > "${exe}"
  ln -sfn "${exe}" "${dir}/exe"
  if [[ "${state}" != "none" ]]; then
    printf 'State:\t%s (test)\nUid:\t%s\t%s\t%s\t%s\n' \
      "${state}" "${uid}" "${uid}" "${uid}" "${uid}" > "${dir}/status"
  fi
  if [[ "${with_sock}" == "1" ]]; then
    printf 's3lvol_tgt\0-r\0%s\0' "${RCOW_RPC_SOCK}" > "${dir}/cmdline"
  else
    printf 's3lvol_tgt\0' > "${dir}/cmdline"
  fi
}

add_nvme() {
  local nqn="$1" idx="${2:-0}"
  mkdir -p "${NVME_ROOT}/nvme${idx}"
  printf '%s\n' "${nqn}" > "${NVME_ROOT}/nvme${idx}/subsysnqn"
}

reset_case() {
  command rm -rf "${TOOLBOX_ROOT}" "${SYSTEMD_UNIT_DIR}" "${RUNTIME_DIR}" "${LOG_DIR}" \
    "${PROC_ROOT}" "${NVME_ROOT}" "${TMP_DIR}/rcow"
  mkdir -p "${TOOLBOX_ROOT}" "${SYSTEMD_UNIT_DIR}" "${RUNTIME_DIR}" "${LOG_DIR}" "${PROC_ROOT}" "${NVME_ROOT}"
  : > "${systemctl_calls}"
  : > "${rm_calls}"
  : > "${pkill_calls}"
  : > "${report_calls}"
  check_failed=0
}

# 1. stop_and_remove_units still stops the retired unit (chosen uninstall
#    contract) and the other units, then removes the unit files.
reset_case
for unit in cube-sandbox-s3lvol.service cube-sandbox-cubelet.service cube-sandbox-control.target; do
  : > "${SYSTEMD_UNIT_DIR}/${unit}"
done
# shellcheck disable=SC1090
( source "${FUNCS}"; stop_and_remove_units )
grep -q 'stop .*cube-sandbox-s3lvol.service' "${systemctl_calls}" \
  || fail "uninstall must stop the retired unit before deleting data"
grep -q 'stop .*cube-sandbox-cubelet.service' "${systemctl_calls}" \
  || fail "uninstall must stop the other units"
grep -q 'cube-sandbox-s3lvol.service' "${rm_calls}" \
  || fail "uninstall must remove the retired unit file"

# 2. stop_remaining_processes must never pkill the target.
reset_case
# shellcheck disable=SC1090
( source "${FUNCS}"; stop_remaining_processes )
if grep -q 's3lvol_tgt' "${pkill_calls}"; then
  fail "stop_remaining_processes must not pkill s3lvol_tgt"
fi

# 3. Target attribution: root install-prefix, root socket, deleted exe; not
#    non-root, zombie, unrelated, or unreadable status.
reset_case
add_proc 101 "${TOOLBOX_ROOT}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
add_proc 102 "${TOOLBOX_ROOT}/CubeS3lvol/bin/s3lvol_tgt (deleted)" S 0 0
add_proc 103 "${TMP_DIR}/other/bin/s3lvol_tgt" S 1 0
add_proc 104 "${TOOLBOX_ROOT}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 1000
add_proc 105 "${TMP_DIR}/other/bin/s3lvol_tgt" S 1 1000
add_proc 106 "${TOOLBOX_ROOT}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" Z 0 0
add_proc 107 "${TOOLBOX_ROOT}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" none 0 0
detected="$(
  # shellcheck disable=SC1090
  source "${FUNCS}"; cubes3lvol_target_pids "${PROC_ROOT}"
)"
for pid in 101 102 103; do
  grep -qx "${pid}" <<<"${detected}" || fail "uninstall detector must find ${pid}"
done
for pid in 104 105 106 107; do
  if grep -qx "${pid}" <<<"${detected}"; then
    fail "uninstall detector must not find ${pid}"
  fi
done

# 4. The pre-delete guard refuses a live target, warns on controllers only,
#    and passes clean.
reset_case
add_proc 201 "${TOOLBOX_ROOT}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
if ( source "${FUNCS}"; assert_no_s3lvol_target "${PROC_ROOT}" "${NVME_ROOT}" ) \
     >"${TMP_DIR}/live.out" 2>&1; then
  fail "a live target must refuse data deletion"
fi
grep -q 'refusing to delete data' "${TMP_DIR}/live.out" || fail "the refusal must be explicit"
grep -q 'pgrep -af' "${TMP_DIR}/live.out" || fail "the checklist must use pgrep -af"
reset_case
add_nvme "nqn.2026-08.io.spdk:rcow-00" 0
( source "${FUNCS}"; assert_no_s3lvol_target "${PROC_ROOT}" "${NVME_ROOT}" ) \
  >"${TMP_DIR}/nvme.out" 2>&1 || fail "controllers alone must not block data deletion"
grep -q 'does not disconnect' "${TMP_DIR}/nvme.out" || fail "controllers must be warned about"
reset_case
( source "${FUNCS}"; assert_no_s3lvol_target "${PROC_ROOT}" "${NVME_ROOT}" ) \
  >/dev/null 2>&1 || fail "a clean host must pass"

# 5. remove_data starts with the guard and deletes nothing while a target lives.
first_statement="$(
  awk '
    /^remove_data\(\) \{/ { on = 1; next }
    on && /^[[:space:]]*(#|$)/ { next }
    on && /^[[:space:]]*local / { next }
    on { sub(/^[[:space:]]+/, ""); print; exit }
  ' "${UNINSTALL}"
)"
case "${first_statement}" in
  assert_no_s3lvol_target*) ;;
  *) fail "remove_data must start with assert_no_s3lvol_target" ;;
esac
if ! awk '
  /^uninstall\(\) \{/ { on = 1 }
  on && /assert_no_s3lvol_target/ { guard = NR }
  on && /unmount_cube_mounts/ { unmount = NR }
  on && /^}/ { exit }
  END { exit !(guard && unmount && guard < unmount) }
' "${UNINSTALL}"; then
  fail "uninstall must check the target before unmounting data mounts"
fi
reset_case
if ( source "${FUNCS}"; assert_no_s3lvol_target() { return 1; }; remove_data ) \
     >"${TMP_DIR}/remove-live.out" 2>&1; then
  fail "remove_data must refuse a live target"
fi
[[ ! -s "${rm_calls}" ]] || fail "remove_data must not delete when the target lives"
reset_case
( source "${FUNCS}"; assert_no_s3lvol_target() { return 0; }; remove_data ) \
  >/dev/null 2>&1 || fail "remove_data must proceed when clean"
[[ -s "${rm_calls}" ]] || fail "remove_data must delete when clean"

# 6. Leftover rcow controllers are reported; Cubestor and duplicates are not.
reset_case
add_nvme "nqn.2026-08.io.spdk:rcow-00" 0
add_nvme "nqn.2026-08.io.spdk:rcow-00" 1
add_nvme "nqn.2026-11.io.cubestor:vol1" 2
source "${FUNCS}"
report_s3lvol_nvme_leftovers "${NVME_ROOT}"
grep -q 'nvme|nqn.2026-08.io.spdk:rcow-00' "${report_calls}" \
  || fail "rcow controllers must be reported"
[[ "$(grep -c 'nvme|' "${report_calls}")" -eq 1 ]] || fail "duplicate NQNs must be deduped"
if grep -q 'cubestor' "${report_calls}"; then
  fail "Cubestor controllers must not be reported"
fi
[[ "${check_failed}" == "1" ]] || fail "a leftover controller must fail check"

# 7. check_installation wires the reporter and no longer carries the old
#    misleading warning.
check_body="$(sed -n '/^check_installation()/,/^}/p' "${UNINSTALL}")"
grep -q 'report_s3lvol_nvme_leftovers' <<<"${check_body}" \
  || fail "check_installation must report rcow controllers"
if grep -q 'does not force-kill' <<<"${check_body}"; then
  fail "check_installation must not keep the misleading warning"
fi

# 8. Cross-script and documentation consistency.
grep -q 's3lvol_tgt' "${ONE_CLICK_DIR}/install.sh" || fail "install detector missing"
grep -q 's3lvol_tgt' "${UNINSTALL}" || fail "uninstall detector missing"
grep -qF "(^|/)s3lvol_tgt([[:space:]]|$)" "${ONE_CLICK_DIR}/install.sh" \
  || fail "install must document the pgrep pattern"
grep -qF "(^|/)s3lvol_tgt([[:space:]]|$)" "${UNINSTALL}" \
  || fail "uninstall must document the pgrep pattern"
grep -qF 'nqn.2026-08.io.spdk:rcow-' "${ONE_CLICK_DIR}/install.sh" || fail "install NQN prefix missing"
grep -qF 'nqn.2026-08.io.spdk:rcow-' "${UNINSTALL}" || fail "uninstall NQN prefix missing"
grep -qF '/^Uid:/' "${ONE_CLICK_DIR}/install.sh" || fail "install must check UID"
grep -qF '/^Uid:/' "${UNINSTALL}" || fail "uninstall must check UID"
for doc in \
  "${ONE_CLICK_DIR}/README.md" \
  "${ONE_CLICK_DIR}/README_zh.md" \
  "${ONE_CLICK_DIR}/../../docs/guide/cross-node-snapshot/requirements.md" \
  "${ONE_CLICK_DIR}/../../docs/zh/guide/cross-node-snapshot/requirements.md"; do
  if grep -q 'pgrep -a s3lvol_tgt' "${doc}"; then
    fail "${doc} must not use pgrep -a s3lvol_tgt"
  fi
done
grep -q 's3lvol_tgt' "${ONE_CLICK_DIR}/../../docs/guide/cross-node-snapshot/requirements.md" \
  || fail "the EN guide must describe the live data plane"
grep -q 's3lvol_tgt' "${ONE_CLICK_DIR}/../../docs/zh/guide/cross-node-snapshot/requirements.md" \
  || fail "the ZH guide must describe the live data plane"
grep -q 'ONE_CLICK_CONFIRM_S3LVOL_REMOVAL' "${ONE_CLICK_DIR}/../../docs/guide/cross-node-snapshot/requirements.md" \
  || fail "the EN guide must state the confirmation scope"
grep -q 'ONE_CLICK_CONFIRM_S3LVOL_REMOVAL' "${ONE_CLICK_DIR}/../../docs/zh/guide/cross-node-snapshot/requirements.md" \
  || fail "the ZH guide must state the confirmation scope"

echo "ok: CubeS3lvol uninstall guard"
