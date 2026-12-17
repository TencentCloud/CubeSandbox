#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the CubeS3lvol removal gate in install.sh. The gate functions
# are extracted from install.sh and sourced with stubbed systemctl/docker/rm so
# the decision logic is exercised without touching the host.
#
# v1.0.0 removal gate contract: a live service, target process, or leftover
# rcow NVMe initiator is a hard stop. The installer prints the operator's
# stop commands but never signals or disconnects anything itself.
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

# Pull the gate functions verbatim out of install.sh (the block begins after
# the CLI overrides and ends before require_root).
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

# Uninstall reports the target but must not pkill it.
grep -q 's3lvol_tgt' "${ONE_CLICK_DIR}/scripts/one-click/uninstall.sh" \
  || fail "uninstall must report s3lvol_tgt"
if sed -n '/^stop_remaining_processes()/,/^}/p' "${ONE_CLICK_DIR}/scripts/one-click/uninstall.sh" \
     | grep -q 's3lvol_tgt'; then
  fail "uninstall stop_remaining_processes must not pkill s3lvol_tgt"
fi

systemctl_calls="${TMP_DIR}/systemctl.calls"
rm_calls="${TMP_DIR}/rm.calls"
kill_calls="${TMP_DIR}/kill.calls"
nvme_calls="${TMP_DIR}/nvme.calls"
docker_exec_calls_file="${TMP_DIR}/docker.exec.calls"
stub_active_state="inactive"
stub_service_enabled=0
docker_mode="absent"
docker_exec_status=0
systemctl() {
  printf '%s\n' "$*" >> "${systemctl_calls}"
  case "$1" in
    show) printf '%s\n' "${stub_active_state}" ;;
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
nvme() { printf '%s\n' "$*" >> "${nvme_calls}"; }
udevadm() { :; }
sleep() { :; }

reset_case() {
  INSTALL_PREFIX="${TMP_DIR}/prefix"
  _ONE_CLICK_S3LVOL_PROC_ROOT="${TMP_DIR}/proc"
  RCOW_NVME_SYSFS_ROOT="${TMP_DIR}/nvme"
  RCOW_RUN_DIR="${TMP_DIR}/rcow"
  RCOW_RPC_SOCK="${TMP_DIR}/rcow/s3lvol.sock"
  DEPLOY_ROLE=control
  ONE_CLICK_ENABLE_S3LVOL=0
  ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=0
  ONE_CLICK_ASSUME_YES=0
  command rm -rf \
    "${INSTALL_PREFIX}" \
    "${_ONE_CLICK_S3LVOL_PROC_ROOT}" \
    "${RCOW_NVME_SYSFS_ROOT}" \
    "${RCOW_RUN_DIR}"
  mkdir -p \
    "${INSTALL_PREFIX}" \
    "${_ONE_CLICK_S3LVOL_PROC_ROOT}" \
    "${RCOW_NVME_SYSFS_ROOT}" \
    "${RCOW_RUN_DIR}"
  printf 'release_version=v1.0.0\n' > "${INSTALL_PREFIX}/VERSION.txt"
  : > "${systemctl_calls}"
  : > "${rm_calls}"
  : > "${kill_calls}"
  : > "${nvme_calls}"
  : > "${docker_exec_calls_file}"
  stub_active_state="inactive"
  stub_service_enabled=0
  docker_mode="absent"
  docker_exec_status=0
  CUBE_DATABASE_DRIVER=""
  CUBE_EXTERNAL_MYSQL_HOST=""
  CUBE_EXTERNAL_POSTGRES_HOST=""
}

add_proc() {
  # add_proc PID EXE_PATH [STATE|none] [with-sock]
  local pid="$1" exe="$2" state="${3:-S}" with_sock="${4:-0}"
  local dir="${_ONE_CLICK_S3LVOL_PROC_ROOT}/${pid}"
  mkdir -p "${dir}" "$(dirname "${exe}")"
  [[ -e "${exe}" ]] || : > "${exe}"
  ln -sfn "${exe}" "${dir}/exe"
  if [[ "${state}" != "none" ]]; then
    printf 'State:\t%s (test)\n' "${state}" > "${dir}/status"
  fi
  if [[ "${with_sock}" == "1" ]]; then
    printf 's3lvol_tgt\0-r\0%s\0' "${RCOW_RPC_SOCK}" > "${dir}/cmdline"
  else
    printf 's3lvol_tgt\0' > "${dir}/cmdline"
  fi
}

add_nvme() {
  # add_nvme NQN [INDEX]
  local nqn="$1" idx="${2:-0}"
  mkdir -p "${RCOW_NVME_SYSFS_ROOT}/nvme${idx}"
  printf '%s\n' "${nqn}" > "${RCOW_NVME_SYSFS_ROOT}/nvme${idx}/subsysnqn"
}

run_gate() {
  # shellcheck disable=SC1090
  ( source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate )
}

run_gate_confirmed() {
  # shellcheck disable=SC1090
  ( ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1; source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate )
}

assert_gate_never_controls() {
  if grep -qE '^(stop|disable|start|restart|try-restart|reload) ' "${systemctl_calls}"; then
    fail "the gate must not control the old unit"
  fi
  [[ ! -s "${kill_calls}" ]] || fail "the gate must not signal a process"
  [[ ! -s "${nvme_calls}" ]] || fail "the gate must not disconnect controllers"
}

# 1. Process detection: install-prefix and socket matches are ours; unrelated
#    same-name processes, zombies, and unreadable pids are not.
reset_case
add_proc 101 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0
add_proc 102 "${INSTALL_PREFIX}/CubeS3lvol/bin/s3lvol_tgt (deleted)" S 0
add_proc 103 "${TMP_DIR}/other/bin/s3lvol_tgt" S 1
add_proc 104 "${TMP_DIR}/other/bin/s3lvol_tgt" S 0
add_proc 105 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" Z 0
add_proc 106 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" none 0
mkdir -p "${_ONE_CLICK_S3LVOL_PROC_ROOT}/107"
printf 'State:\tS (test)\n' > "${_ONE_CLICK_S3LVOL_PROC_ROOT}/107/status"
printf 's3lvol_tgt\0' > "${_ONE_CLICK_S3LVOL_PROC_ROOT}/107/cmdline"
# A sock match followed by a large argv must not lose the pid to a SIGPIPE
# under pipefail (the old `tr | grep -q` pipeline did).
add_proc 108 "${TMP_DIR}/big/bin/s3lvol_tgt" S 0
{
  printf 's3lvol_tgt\0%s\0' "${RCOW_RPC_SOCK}"
  head -c 200000 /dev/zero | tr '\0' 'x'
} > "${_ONE_CLICK_S3LVOL_PROC_ROOT}/108/cmdline"
detected="$(
  # shellcheck disable=SC1090
  source "${TMP_DIR}/gate.sh"; cubes3lvol_target_pids
)"
for pid in 101 102 103 106 108; do
  grep -qx "${pid}" <<<"${detected}" || fail "target_pids must find pid ${pid}"
done
for pid in 104 105 107; do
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
      ( ONE_CLICK_ASSUME_YES=1; source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate ) \
        >"${TMP_DIR}/active.out" 2>&1 && fail "--yes must not bypass a running service"
      ;;
  esac
done
grep -q 'systemctl stop cube-sandbox-s3lvol.service' "${TMP_DIR}/active.out" \
  || fail "a running service must print the stop command"
grep -q 'does not stop or kill' "${TMP_DIR}/active.out" \
  || fail "the gate must state that the installer does not stop the data plane"
[[ ! -s "${rm_calls}" ]] || fail "a hard stop must not delete files"
assert_gate_never_controls

# 3b. An activating/auto-restart unit is also a hard stop.
reset_case
stub_active_state="activating"
if run_gate >"${TMP_DIR}/activating.out" 2>&1; then
  fail "an activating unit must block the upgrade"
fi
grep -q 'is activating' "${TMP_DIR}/activating.out" \
  || fail "the blocker must name the activating state"
assert_gate_never_controls

# 4. A live target with an inactive/failed unit is still a hard stop.
reset_case
stub_active_state="inactive"
add_proc 201 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0
if run_gate >"${TMP_DIR}/orphan.out" 2>&1; then
  fail "an orphan target must block the upgrade"
fi
grep -q 's3lvol_tgt is running' "${TMP_DIR}/orphan.out" \
  || fail "orphan output must name the process"
grep -q 'rcow_stop.sh' "${TMP_DIR}/orphan.out" \
  || fail "orphan output must point at rcow_stop.sh"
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

# 6. Enabled alone starts nothing and must pass.
reset_case
stub_service_enabled=1
run_gate >"${TMP_DIR}/enabled.out" 2>&1 || fail "an enabled-only unit must not block"
grep -q 'enabled but not running' "${TMP_DIR}/enabled.out" \
  || fail "an enabled-only unit must be reported as handled"

# 7. A clean host passes the gate.
reset_case
run_gate >/dev/null 2>&1 || fail "clean host must pass the gate"

# 8. DB residue blocks a control-plane upgrade and is confirmable.
reset_case
docker_mode="present"
if run_gate >"${TMP_DIR}/db.out" 2>&1; then
  fail "s3 DB rows must block the upgrade"
fi
grep -q 't_cube_template_definition' "${TMP_DIR}/db.out" || fail "DB residue must be listed"
grep -q 't_cube_sandbox_spec' "${TMP_DIR}/db.out" || fail "sandbox spec residue must be listed"
run_gate_confirmed >/dev/null 2>&1 || fail "confirmation must allow DB residue"

# 9. A failing DB query warns instead of silently passing.
reset_case
docker_mode="present"
docker_exec_status=1
run_gate >"${TMP_DIR}/dbfail.out" 2>&1 || fail "a failed DB query must not block the gate on its own"
grep -q 'WARNING: cannot query the database' "${TMP_DIR}/dbfail.out" \
  || fail "a failed DB query must warn"
[[ "$(wc -l < "${docker_exec_calls_file}")" -eq 1 ]] || fail "failed DB query must run exactly once"

# 10. External databases warn and are left to CubeMaster.
reset_case
docker_mode="present"
CUBE_EXTERNAL_MYSQL_HOST="mysql.example"
run_gate >"${TMP_DIR}/extdb.out" 2>&1 || fail "external DB must not block on preflight"
grep -q 'external database' "${TMP_DIR}/extdb.out" || fail "external DB must warn"
[[ ! -s "${docker_exec_calls_file}" ]] || fail "external DB must not query the bundled container"

# 11. Compute nodes do not own the database.
reset_case
DEPLOY_ROLE="compute"
docker_mode="present"
run_gate >/dev/null 2>&1 || fail "compute role must skip the DB query"
[[ ! -s "${docker_exec_calls_file}" ]] || fail "compute role must not query the database"

# 12. A stale [cow.s3] enable=true config blocks; enable=false does not.
reset_case
mkdir -p "${INSTALL_PREFIX}/Cubelet/config"
printf '[plugins."x".cow.s3]\nenable = true\n' > "${INSTALL_PREFIX}/Cubelet/config/config.toml"
if run_gate >"${TMP_DIR}/cowcfg.out" 2>&1; then
  fail "an enabled [cow.s3] block must block the upgrade"
fi
grep -q 'cow.s3' "${TMP_DIR}/cowcfg.out" || fail "cow.s3 residue must be listed"
reset_case
mkdir -p "${INSTALL_PREFIX}/Cubelet/config"
printf '[plugins."x".cow.s3]\nenable = false\n' > "${INSTALL_PREFIX}/Cubelet/config/config.toml"
run_gate >/dev/null 2>&1 || fail "a disabled [cow.s3] block must not block"

# 13. Cold files only gate the removal-boundary upgrade.
for version in "v0.9.0" "v0.9.0-amd64" "v1.0.0-rc1" "1.0.0-dev" ""; do
  ( source "${TMP_DIR}/gate.sh"; cubes3lvol_cold_files_matter "${version}" ) \
    || fail "cold files must gate upgrade from version '${version}'"
done
for version in "v1.0.0" "v1.0.0-amd64" "v1.0.0-arm64" "v1.0.1-amd64" "v1.1.0"; do
  if ( source "${TMP_DIR}/gate.sh"; cubes3lvol_cold_files_matter "${version}" ); then
    fail "cold files must not gate upgrade from version '${version}'"
  fi
done

# 14. Fail-Closed: a live target refuses to remove the program tree.
reset_case
add_proc 301 "${INSTALL_PREFIX}/CubeS3lvol-0.9.0/bin/s3lvol_tgt" S 0
if ( source "${TMP_DIR}/gate.sh"; remove_obsolete_cubes3lvol_artifacts ) \
     >"${TMP_DIR}/guard.out" 2>&1; then
  fail "a live target must refuse artifact removal"
fi
grep -q 'refusing to remove CubeS3lvol artifacts' "${TMP_DIR}/guard.out" \
  || fail "the guard must explain why it refused"
if grep -qE 'CubeS3lvol|cube-sandbox-s3lvol\.service' "${rm_calls}"; then
  fail "the guard must not delete the program tree or unit"
fi
[[ ! -s "${rm_calls}" ]] || fail "the guard must not delete anything (pidfile/socket included)"
[[ ! -s "${kill_calls}" ]] || fail "the installer must not signal the process"
[[ ! -s "${nvme_calls}" ]] || fail "the installer must not disconnect controllers"
assert_gate_never_controls

# 14b. An active unit refuses removal even when no target pid is visible.
reset_case
stub_active_state="active"
if ( source "${TMP_DIR}/gate.sh"; remove_obsolete_cubes3lvol_artifacts ) \
     >"${TMP_DIR}/guard-active.out" 2>&1; then
  fail "an active unit must refuse artifact removal"
fi
grep -q 'is active' "${TMP_DIR}/guard-active.out" \
  || fail "the guard must explain the active unit"
if grep -qE 'CubeS3lvol|cube-sandbox-s3lvol\.service' "${rm_calls}"; then
  fail "the active-unit guard must not delete the program tree or unit"
fi
[[ ! -s "${rm_calls}" ]] || fail "the active-unit guard must not delete anything"
assert_gate_never_controls

# 15. Retirement removes dead artifacts and disables; it never stops.
reset_case
( source "${TMP_DIR}/gate.sh"; retire_cubes3lvol_service ) >/dev/null 2>&1 \
  || fail "retirement must succeed with no live target"
grep -q 'disable cube-sandbox-s3lvol.service' "${systemctl_calls}" \
  || fail "retirement must disable the old service"
if grep -q -- ' --now' "${systemctl_calls}"; then
  fail "retirement must not stop the service"
fi
if grep -q '^stop ' "${systemctl_calls}"; then
  fail "retirement must not stop the service"
fi
grep -q 'logrotate.d/s3lvol' "${rm_calls}" || fail "retirement must remove the old policy"
grep -q 'CubeS3lvol' "${rm_calls}" || fail "retirement must remove the old program tree"
grep -qF '.CubeS3lvol.stage' "${rm_calls}" || fail "retirement must remove staged trees"
grep -qF '.CubeS3lvol.new' "${rm_calls}" || fail "retirement must remove switch symlinks"
if grep -q '/data/cubelet' "${rm_calls}"; then
  fail "retirement must keep local WAL/config/storage data"
fi
[[ ! -s "${kill_calls}" ]] || fail "retirement must not signal a process"
[[ ! -s "${nvme_calls}" ]] || fail "retirement must not disconnect controllers"

# 16. A fresh host produces no destructive side effects during the gate.
reset_case
run_gate >/dev/null 2>&1 || fail "fresh host must pass the gate"
if grep -qE 'disable|stop' "${systemctl_calls}"; then
  fail "the gate must not stop or disable anything on a fresh host"
fi
[[ ! -s "${kill_calls}" && ! -s "${nvme_calls}" && ! -s "${rm_calls}" ]] \
  || fail "the gate must not signal, disconnect, or delete on a fresh host"

echo "ok: CubeS3lvol removal gate"
