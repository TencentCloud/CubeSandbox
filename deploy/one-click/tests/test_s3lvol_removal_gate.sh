#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the CubeS3lvol removal gate in install.sh. The gate functions
# are extracted verbatim and sourced with stubbed systemctl/docker/rm so the
# decision logic runs without touching the host.
#
# Contract: the installer detects a live data plane and prints the operator
# commands, but never stops, kills or disconnects it itself.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'command rm -rf "${TMP_DIR}"' EXIT

# shellcheck source=../lib/common.sh
source "${ONE_CLICK_DIR}/lib/common.sh"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

awk '
  /^# --- CubeS3lvol removal gate \(v1\.0\.0\) ---/ { on = 1 }
  /^require_root$/ { on = 0 }
  on { print }
' "${ONE_CLICK_DIR}/install.sh" > "${TMP_DIR}/gate.sh"
grep -q '^check_cubes3lvol_removal_gate()' "${TMP_DIR}/gate.sh" \
  || fail "gate functions were not found in install.sh"
grep -q '^cubes3lvol_target_pids()' "${TMP_DIR}/gate.sh" \
  || fail "target process probe was not found in install.sh"
grep -q '^require_root$' "${ONE_CLICK_DIR}/install.sh" \
  || fail "require_root sentinel was not found in install.sh"
if grep -q '^require_root$' "${TMP_DIR}/gate.sh"; then
  fail "gate extraction leaked past require_root"
fi

# The gate must run before the generic stop loop, and that loop must skip the
# retired unit; otherwise the installer itself can stop a live data plane.
awk '
  /^check_cubes3lvol_removal_gate$/ { gate = NR }
  /^stop_existing_systemd_deployment$/ { stopped = NR }
  END { exit !(gate && stopped && gate < stopped) }
' "${ONE_CLICK_DIR}/install.sh" \
  || fail "the removal gate must run before stop_existing_systemd_deployment"
grep -q 'cube-sandbox-s3lvol.service" ]] && continue' "${ONE_CLICK_DIR}/install.sh" \
  || fail "the generic stop loop must skip cube-sandbox-s3lvol.service"

systemctl_calls="${TMP_DIR}/systemctl.calls"
rm_calls="${TMP_DIR}/rm.calls"
kill_calls="${TMP_DIR}/kill.calls"
pkill_calls="${TMP_DIR}/pkill.calls"
killall_calls="${TMP_DIR}/killall.calls"
nvme_calls="${TMP_DIR}/nvme.calls"
docker_exec_calls_file="${TMP_DIR}/docker.exec.calls"
stub_load_state="loaded"
stub_active_state="inactive"
stub_show_status=0
stub_service_enabled=0
docker_mode="absent"
docker_exec_status=0
systemctl() {
  printf '%s\n' "$*" >> "${systemctl_calls}"
  case "$1" in
    show)
      [[ "${stub_show_status}" == "0" ]] || return "${stub_show_status}"
      case "${3:-}" in
        LoadState) printf '%s\n' "${stub_load_state}" ;;
        ActiveState) printf '%s\n' "${stub_active_state}" ;;
        *) return 0 ;;
      esac
      ;;
    is-enabled) [[ "${stub_service_enabled}" == "1" ]] ;;
    *) return 0 ;;
  esac
}
docker() {
  if [[ "$1" == "inspect" ]]; then
    [[ "${docker_mode}" == "present" ]] || return 1
    return 0
  fi
  if [[ "$1" == "exec" ]]; then
    printf "exec\n" >> "${docker_exec_calls_file}"
    [[ "${docker_exec_status}" == "0" ]] || return "${docker_exec_status}"
    printf "%s\n" "1	1	1	1"
    return 0
  fi
  return 0
}
rm() { printf '%s\n' "$*" >> "${rm_calls}"; }
kill() { printf '%s\n' "$*" >> "${kill_calls}"; }
pkill() { printf '%s\n' "$*" >> "${pkill_calls}"; }
killall() { printf '%s\n' "$*" >> "${killall_calls}"; }
nvme() { printf '%s\n' "$*" >> "${nvme_calls}"; }
sleep() { :; }

PROC_ROOT="${TMP_DIR}/proc"
NVME_ROOT="${TMP_DIR}/nvme"
reset_case() {
  INSTALL_PREFIX="${TMP_DIR}/prefix"
  PROC_ROOT="${TMP_DIR}/proc"
  NVME_ROOT="${TMP_DIR}/nvme"
  RCOW_RPC_SOCK="${TMP_DIR}/rcow/s3lvol.sock"
  RCOW_RUN_DIR="${TMP_DIR}/rcow"
  DEPLOY_ROLE=control
  ONE_CLICK_ENABLE_S3LVOL=0
  ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=0
  ONE_CLICK_ASSUME_YES=0
  command rm -rf "${INSTALL_PREFIX}" "${PROC_ROOT}" "${NVME_ROOT}" "${RCOW_RUN_DIR}"
  mkdir -p "${INSTALL_PREFIX}" "${PROC_ROOT}" "${NVME_ROOT}" "${RCOW_RUN_DIR}"
  printf 'release_version=v1.0.0\n' > "${INSTALL_PREFIX}/VERSION.txt"
  : > "${systemctl_calls}"
  : > "${rm_calls}"
  : > "${kill_calls}"
  : > "${pkill_calls}"
  : > "${killall_calls}"
  : > "${nvme_calls}"
  : > "${docker_exec_calls_file}"
  stub_load_state="loaded"
  stub_active_state="inactive"
  stub_show_status=0
  stub_service_enabled=0
  docker_mode="absent"
  docker_exec_status=0
  CUBE_DATABASE_DRIVER=""
  CUBE_EXTERNAL_MYSQL_HOST=""
  CUBE_EXTERNAL_POSTGRES_HOST=""
}

add_proc() {
  # add_proc PID EXE [STATE|none] [with-sock] [uid]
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

run_gate() {
  # shellcheck disable=SC1090
  ( source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate "${PROC_ROOT}" "${NVME_ROOT}" ) </dev/null
}

run_gate_confirmed() {
  # shellcheck disable=SC1090
  ( ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1; source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate "${PROC_ROOT}" "${NVME_ROOT}" ) </dev/null
}

assert_gate_never_controls() {
  if grep -qE '(^|[[:space:]])(stop|disable|start|restart|try-restart|reload)([[:space:]]|$)' "${systemctl_calls}"; then
    fail "the gate must not control the old unit"
  fi
  [[ ! -s "${kill_calls}" ]] || fail "the gate must not signal a process"
  [[ ! -s "${pkill_calls}" ]] || fail "the gate must not use pkill"
  [[ ! -s "${killall_calls}" ]] || fail "the gate must not use killall"
  [[ ! -s "${nvme_calls}" ]] || fail "the gate must not disconnect controllers"
}

# 1. Process attribution: install-prefix and root socket matches are ours;
#    unrelated same-name processes, zombies, non-root spoofs and unreadable
#    pids are not.
reset_case
add_proc 101 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
add_proc 102 "${INSTALL_PREFIX}/CubeS3lvol/bin/s3lvol_tgt (deleted)" S 0 0
add_proc 103 "${TMP_DIR}/other/bin/s3lvol_tgt" S 1 0
add_proc 104 "${TMP_DIR}/other/bin/s3lvol_tgt" S 0 0
add_proc 105 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" Z 0 0
add_proc 106 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" none 0 0
add_proc 107 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 1000
add_proc 108 "${TMP_DIR}/other/bin/s3lvol_tgt" S 1 1000
mkdir -p "${PROC_ROOT}/109"
printf 'State:\tS (test)\nUid:\t0\t0\t0\t0\n' > "${PROC_ROOT}/109/status"
printf 's3lvol_tgt\0' > "${PROC_ROOT}/109/cmdline"
# A socket match followed by a large argv must not lose the pid to SIGPIPE.
add_proc 110 "${TMP_DIR}/big/bin/s3lvol_tgt" S 0 0
{
  printf 's3lvol_tgt\0%s\0' "${RCOW_RPC_SOCK}"
  head -c 200000 /dev/zero | tr '\0' 'x'
} > "${PROC_ROOT}/110/cmdline"
detected="$(
  # shellcheck disable=SC1090
  source "${TMP_DIR}/gate.sh"; cubes3lvol_target_pids "${PROC_ROOT}"
)"
for pid in 101 102 103 110; do
  grep -qx "${pid}" <<<"${detected}" || fail "target_pids must find pid ${pid}"
done
for pid in 104 105 106 107 108 109; do
  if grep -qx "${pid}" <<<"${detected}"; then
    fail "target_pids must not find pid ${pid}"
  fi
done

# 2. A persisted switch is data residue and can be confirmed.
reset_case
ONE_CLICK_ENABLE_S3LVOL=1
if run_gate >"${TMP_DIR}/persisted.out" 2>&1; then
  fail "ONE_CLICK_ENABLE_S3LVOL=1 must be reported as residue"
fi
grep -q 'ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1' "${TMP_DIR}/persisted.out" \
  || fail "residue output must name the confirmation switch"
run_gate_confirmed >/dev/null 2>&1 || fail "confirmation must allow persisted residue"

# 3. A live service is a hard stop; confirmation and --yes cannot bypass it.
reset_case
stub_active_state="active"
for bypass in none confirm assume_yes; do
  case "${bypass}" in
    none) run_gate >"${TMP_DIR}/active.out" 2>&1 && fail "a running service must block the upgrade" ;;
    confirm) run_gate_confirmed >"${TMP_DIR}/active.out" 2>&1 && fail "confirmation must not bypass a running service" ;;
    assume_yes)
      ( ONE_CLICK_ASSUME_YES=1; source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate "${PROC_ROOT}" "${NVME_ROOT}" ) \
        >"${TMP_DIR}/active.out" 2>&1 && fail "--yes must not bypass a running service"
      ;;
  esac
done
grep -q 'systemctl stop cube-sandbox-s3lvol.service' "${TMP_DIR}/active.out" \
  || fail "a running service must print the stop command"
grep -q 'does not stop, kill, or disconnect' "${TMP_DIR}/active.out" \
  || fail "the gate must state that the installer does not control the data plane"
[[ ! -s "${rm_calls}" ]] || fail "a hard stop must not delete files"
assert_gate_never_controls

# 3b. Transitional states are hard stops.
for state in activating deactivating reloading; do
  reset_case
  stub_active_state="${state}"
  if run_gate >"${TMP_DIR}/state.out" 2>&1; then
    fail "a ${state} unit must block the upgrade"
  fi
  grep -q "is ${state}" "${TMP_DIR}/state.out" || fail "the blocker must name ${state}"
  assert_gate_never_controls
done

# 3c. A missing unit is not a blocker; an unknown state is.
reset_case
stub_load_state="not-found"
run_gate >"${TMP_DIR}/absent.out" 2>&1 || fail "an absent unit must not block"
if grep -q 'systemctl stop cube-sandbox-s3lvol.service' "${TMP_DIR}/absent.out"; then
  fail "an absent unit must not print a stop command"
fi
reset_case
stub_show_status=1
if run_gate >"${TMP_DIR}/unknown.out" 2>&1; then
  fail "a failed systemd query must block"
fi
grep -q 'cannot determine' "${TMP_DIR}/unknown.out" || fail "unknown state must be named"
reset_case
stub_load_state=""
if run_gate >"${TMP_DIR}/empty.out" 2>&1; then
  fail "an empty systemd answer must block"
fi
grep -q 'cannot determine' "${TMP_DIR}/empty.out" || fail "empty state must be named"

# 3d. A failed but stopped unit is allowed; enabled-only is logged.
reset_case
stub_active_state="failed"
run_gate >/dev/null 2>&1 || fail "a failed but stopped unit must pass"
reset_case
stub_service_enabled=1
run_gate >"${TMP_DIR}/enabled.out" 2>&1 || fail "an enabled-only unit must pass"
grep -q 'enabled but not running' "${TMP_DIR}/enabled.out" \
  || fail "an enabled-only unit must be logged"

# 3e. failed + live target + enabled must not print the enabled-only notice.
reset_case
stub_active_state="failed"
stub_service_enabled=1
add_proc 201 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
if run_gate >"${TMP_DIR}/failed-live.out" 2>&1; then
  fail "a live target under a failed unit must block"
fi
if grep -q 'enabled but not running' "${TMP_DIR}/failed-live.out"; then
  fail "the enabled-only notice must not precede a live blocker"
fi

# 4. An orphan target with an inactive unit is a hard stop; commands are
#    tailored to what exists.
reset_case
add_proc 202 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
if run_gate >"${TMP_DIR}/orphan.out" 2>&1; then
  fail "an orphan target must block the upgrade"
fi
grep -q 's3lvol_tgt is running' "${TMP_DIR}/orphan.out" || fail "orphan output must name the process"
grep -q 'pgrep -af' "${TMP_DIR}/orphan.out" || fail "the checklist must use pgrep -af"
if grep -q 'pgrep -a s3lvol_tgt' "${TMP_DIR}/orphan.out"; then
  fail "the checklist must not use pgrep -a s3lvol_tgt"
fi
if grep -q 'rcow_stop.sh' "${TMP_DIR}/orphan.out"; then
  fail "rcow_stop.sh must not be printed when the tree is absent"
fi
mkdir -p "${INSTALL_PREFIX}/CubeS3lvol/scripts"
printf '#!/bin/sh\n' > "${INSTALL_PREFIX}/CubeS3lvol/scripts/rcow_stop.sh"
chmod +x "${INSTALL_PREFIX}/CubeS3lvol/scripts/rcow_stop.sh"
run_gate >"${TMP_DIR}/orphan-script.out" 2>&1 || true
grep -q 'rcow_stop.sh' "${TMP_DIR}/orphan-script.out" \
  || fail "rcow_stop.sh must be printed when it is executable"
assert_gate_never_controls

# 5. Leftover rcow controllers are a hard stop; Cubestor controllers are not.
reset_case
add_nvme "nqn.2026-08.io.spdk:rcow-00" 0
add_nvme "nqn.2026-11.io.cubestor:vol1" 1
if run_gate >"${TMP_DIR}/nvme.out" 2>&1; then
  fail "leftover rcow controllers must block the upgrade"
fi
grep -q 'nvme disconnect -n nqn.2026-08.io.spdk:rcow-00' "${TMP_DIR}/nvme.out" \
  || fail "leftover controllers must print the disconnect command"
if grep -q 'nqn.2026-11.io.cubestor' "${TMP_DIR}/nvme.out"; then
  fail "Cubestor controllers must not be reported or touched"
fi
assert_gate_never_controls

# 6. NQN disconnect precedes the manual signal.
reset_case
add_nvme "nqn.2026-08.io.spdk:rcow-01" 0
add_proc 203 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
run_gate >"${TMP_DIR}/order.out" 2>&1 || true
nline="$(grep -n 'nvme disconnect' "${TMP_DIR}/order.out" | head -1 | cut -d: -f1)"
kline="$(grep -n 'kill -TERM' "${TMP_DIR}/order.out" | head -1 | cut -d: -f1)"
[[ -n "${nline}" && -n "${kline}" && "${nline}" -lt "${kline}" ]] \
  || fail "controller disconnect must be printed before the manual signal"

# 7. DB residue blocks a control-plane upgrade and is confirmable.
reset_case
docker_mode="present"
if run_gate >"${TMP_DIR}/db.out" 2>&1; then
  fail "s3 DB rows must block the upgrade"
fi
grep -q 't_cube_template_definition' "${TMP_DIR}/db.out" || fail "DB residue must be listed"
grep -q 't_cube_sandbox_spec' "${TMP_DIR}/db.out" || fail "sandbox spec residue must be listed"
run_gate_confirmed >/dev/null 2>&1 || fail "confirmation must allow DB residue"

# 8. A failing DB query warns; external databases and compute nodes skip it.
reset_case
docker_mode="present"
docker_exec_status=1
run_gate >"${TMP_DIR}/dbfail.out" 2>&1 || fail "a failed DB query must not block on its own"
grep -q 'WARNING: cannot query the database' "${TMP_DIR}/dbfail.out" || fail "a failed DB query must warn"
reset_case
docker_mode="present"
CUBE_EXTERNAL_MYSQL_HOST="mysql.example"
run_gate >"${TMP_DIR}/extdb.out" 2>&1 || fail "external DB must not block"
grep -q 'external database' "${TMP_DIR}/extdb.out" || fail "external DB must warn"
[[ ! -s "${docker_exec_calls_file}" ]] || fail "external DB must not query the container"
reset_case
DEPLOY_ROLE="compute"
docker_mode="present"
run_gate >/dev/null 2>&1 || fail "compute role must skip the DB query"
[[ ! -s "${docker_exec_calls_file}" ]] || fail "compute role must not query the database"

# 9. A stale [cow.s3] enable=true config blocks; enable=false does not.
reset_case
mkdir -p "${INSTALL_PREFIX}/Cubelet/config"
printf '[plugins."x".cow.s3]\nenable = true\n' > "${INSTALL_PREFIX}/Cubelet/config/config.toml"
run_gate >"${TMP_DIR}/cowcfg.out" 2>&1 && fail "an enabled [cow.s3] block must block"
grep -q 'cow.s3' "${TMP_DIR}/cowcfg.out" || fail "cow.s3 residue must be listed"
reset_case
mkdir -p "${INSTALL_PREFIX}/Cubelet/config"
printf '[plugins."x".cow.s3]\nenable = false\n' > "${INSTALL_PREFIX}/Cubelet/config/config.toml"
run_gate >/dev/null 2>&1 || fail "a disabled [cow.s3] block must not block"

# 10. Cold files only gate the removal-boundary upgrade.
for version in "v0.9.0" "v0.9.0-amd64" "v1.0.0-rc1" "1.0.0-dev" ""; do
  ( source "${TMP_DIR}/gate.sh"; cubes3lvol_cold_files_matter "${version}" ) \
    || fail "cold files must gate upgrade from version '${version}'"
done
for version in "v1.0.0" "v1.0.0-amd64" "v1.0.0-arm64" "v1.0.1-amd64" "v1.1.0"; do
  if ( source "${TMP_DIR}/gate.sh"; cubes3lvol_cold_files_matter "${version}" ); then
    fail "cold files must not gate upgrade from version '${version}'"
  fi
done

# 11. Fail-Closed: a live target, a live unit, a leftover controller or an
#     unknown state refuses artifact removal without touching anything.
for guard_case in live active nvme unknown; do
  reset_case
  case "${guard_case}" in
    live) add_proc 301 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0 ;;
    active) stub_active_state="active" ;;
    nvme) add_nvme "nqn.2026-08.io.spdk:rcow-02" 0 ;;
    unknown) stub_show_status=1 ;;
  esac
  if ( source "${TMP_DIR}/gate.sh"; remove_obsolete_cubes3lvol_artifacts "${PROC_ROOT}" "${NVME_ROOT}" ) \
       >"${TMP_DIR}/guard-${guard_case}.out" 2>&1; then
    fail "the guard must refuse on ${guard_case}"
  fi
  [[ ! -s "${rm_calls}" ]] || fail "the guard must not delete on ${guard_case}"
  assert_gate_never_controls
done

# 12. Removal succeeds only after the guard; disable follows the state query.
reset_case
( source "${TMP_DIR}/gate.sh"; remove_obsolete_cubes3lvol_artifacts "${PROC_ROOT}" "${NVME_ROOT}" ) \
  >/dev/null 2>&1 || fail "removal must succeed with no live data plane"
grep -q 'disable cube-sandbox-s3lvol.service' "${systemctl_calls}" || fail "removal must disable the old unit"
if grep -q -- ' --now' "${systemctl_calls}"; then
  fail "removal must not stop the service"
fi
if grep -q '^stop ' "${systemctl_calls}"; then
  fail "removal must not stop the service"
fi
grep -q 'logrotate.d/s3lvol' "${rm_calls}" || fail "removal must remove the old policy"
grep -q 'CubeS3lvol' "${rm_calls}" || fail "removal must remove the old program tree"
grep -qF '.CubeS3lvol.stage' "${rm_calls}" || fail "removal must remove staged trees"
grep -qF '.CubeS3lvol.new' "${rm_calls}" || fail "removal must remove switch symlinks"
grep -qF '.CubeS3lvol.rollback' "${rm_calls}" || fail "removal must remove rollback symlinks"
grep -qF '.s3lvol-lifecycle.lock' "${rm_calls}" || fail "removal must remove the lifecycle lock"
if grep -q '/data/cubelet' "${rm_calls}"; then
  fail "removal must keep local WAL/config/storage data"
fi
[[ ! -s "${kill_calls}" && ! -s "${nvme_calls}" ]] || fail "removal must not signal or disconnect"
first_disable="$(grep -n '^disable ' "${systemctl_calls}" | head -1 | cut -d: -f1)"
first_show="$(grep -n '^show ' "${systemctl_calls}" | head -1 | cut -d: -f1)"
[[ -n "${first_disable}" && -n "${first_show}" && "${first_disable}" -gt "${first_show}" ]] \
  || fail "disable must follow the state query"

# 13. A fresh host passes without destructive side effects.
reset_case
stub_load_state="not-found"
run_gate >/dev/null 2>&1 || fail "fresh host must pass the gate"
if grep -qE '(^|[[:space:]])(stop|disable|start|restart|try-restart|reload)([[:space:]]|$)' "${systemctl_calls}"; then
  fail "the gate must not control anything on a fresh host"
fi
[[ ! -s "${kill_calls}" && ! -s "${pkill_calls}" && ! -s "${killall_calls}" && ! -s "${nvme_calls}" && ! -s "${rm_calls}" ]] \
  || fail "the gate must not signal, disconnect, or delete on a fresh host"

# 14. The instruction printer uses the collected snapshot, not a second scan.
reset_case
add_proc 401 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
snapshot="$(
  # shellcheck disable=SC1090
  ( source "${TMP_DIR}/gate.sh"; cubes3lvol_collect_live "${PROC_ROOT}" "${NVME_ROOT}"
    command rm -rf "${PROC_ROOT}/401"
    add_proc 402 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
    cubes3lvol_stop_instructions ) 2>&1
)"
grep -q '401' <<<"${snapshot}" || fail "the printer must show the collected pid"
if grep -q '402' <<<"${snapshot}"; then
  fail "the printer must not rescan /proc"
fi

# 15. Multiple blockers are all listed.
reset_case
stub_active_state="active"
add_proc 501 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0 0
add_nvme "nqn.2026-08.io.spdk:rcow-03" 0
run_gate >"${TMP_DIR}/multi.out" 2>&1 || true
grep -q 'service: cube-sandbox-s3lvol.service is active' "${TMP_DIR}/multi.out" \
  || fail "the unit blocker must be listed"
grep -q 'process: s3lvol_tgt is running' "${TMP_DIR}/multi.out" \
  || fail "the process blocker must be listed"
grep -q 'nvme: leftover rcow controllers' "${TMP_DIR}/multi.out" \
  || fail "the controller blocker must be listed"

echo "ok: CubeS3lvol removal gate"
