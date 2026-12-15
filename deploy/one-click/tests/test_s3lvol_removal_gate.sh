#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Unit tests for the CubeS3lvol removal gate in install.sh. The gate functions
# are extracted from install.sh and sourced with stubbed systemctl/docker/rm so
# the decision logic is exercised without touching the host.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ONE_CLICK_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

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

systemctl_calls="${TMP_DIR}/systemctl.calls"
rm_calls="${TMP_DIR}/rm.calls"
docker_mode="absent"
docker_exec_status=0
docker_exec_calls_file="${TMP_DIR}/docker.exec.calls"
service_state="absent"
systemctl() {
  printf '%s\n' "$*" >> "${systemctl_calls}"
  case "$1" in
    is-active|is-enabled)
      [[ "${service_state}" == "enabled" ]] && return 0
      return 1
      ;;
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

reset_case() {
  INSTALL_PREFIX="${TMP_DIR}/prefix"
  DEPLOY_ROLE=control
  ONE_CLICK_ENABLE_S3LVOL=0
  ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=0
  ONE_CLICK_ASSUME_YES=0
  command rm -rf "${INSTALL_PREFIX}"
  mkdir -p "${INSTALL_PREFIX}"
  : > "${systemctl_calls}"
  : > "${rm_calls}"
  docker_mode="absent"
  docker_exec_status=0
  : > "${docker_exec_calls_file}"
  service_state="absent"
  CUBE_DATABASE_DRIVER=""
  CUBE_EXTERNAL_MYSQL_HOST=""
  CUBE_EXTERNAL_POSTGRES_HOST=""
}

run_gate() {
  # shellcheck disable=SC1090
  ( source "${TMP_DIR}/gate.sh"; check_cubes3lvol_removal_gate )
}

# 1. The removed switch blocks the upgrade without confirmation.
reset_case
if ( ONE_CLICK_ENABLE_S3LVOL=1; source "${TMP_DIR}/gate.sh"; die() { echo "$*"; exit 9; }; check_cubes3lvol_removal_gate ) >"${TMP_DIR}/env.out" 2>&1; then
  fail "ONE_CLICK_ENABLE_S3LVOL=1 must be rejected"
fi

# 2. No residue: the gate is a no-op.
reset_case
run_gate || fail "clean host must pass the gate"

# 3. An enabled s3lvol unit blocks by default, even with ASSUME_YES.
reset_case
service_state="enabled"
ONE_CLICK_ASSUME_YES=1
if run_gate >"${TMP_DIR}/service.out" 2>&1; then
  fail "an enabled s3lvol unit must block the upgrade"
fi
grep -q 'cube-sandbox-s3lvol.service is enabled' "${TMP_DIR}/service.out" \
  || fail "blocking output must name the service"
grep -q 'ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1' "${TMP_DIR}/service.out" \
  || fail "blocking output must name the confirmation switch"

# 4. Explicit confirmation passes and leaves the host untouched; retirement is
#    deferred until after the preflight and the upgrade backup.
reset_case
service_state="enabled"
ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1
run_gate >"${TMP_DIR}/confirmed.out" 2>&1 || fail "explicit confirmation must pass"
if grep -q 'disable --now cube-sandbox-s3lvol.service' "${systemctl_calls}"; then
  fail "confirmation must not stop the old service during preflight"
fi
[[ ! -s "${rm_calls}" ]] || fail "confirmation must not delete files during preflight"

# 4b. A switch restored from .one-click.env is residue, and confirmation passes.
reset_case
ONE_CLICK_ENABLE_S3LVOL=1
ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1
run_gate >"${TMP_DIR}/persisted.out" 2>&1 || fail "confirmation must allow the persisted switch"
grep -q '.one-click.env' "${TMP_DIR}/persisted.out" \
  || fail "persisted switch must be reported as residue"

# 5. DB residue blocks a control-plane upgrade.
reset_case
docker_mode="present"
if run_gate >"${TMP_DIR}/db.out" 2>&1; then
  fail "s3 DB rows must block the upgrade"
fi
grep -q 't_cube_template_definition' "${TMP_DIR}/db.out" || fail "DB residue must be listed"
grep -q 't_cube_sandbox_spec' "${TMP_DIR}/db.out" || fail "sandbox spec residue must be listed"

# 6. DB residue is allowed with the confirmation switch.
reset_case
docker_mode="present"
ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1
run_gate >/dev/null 2>&1 || fail "confirmation must allow DB residue"

# 7. Retirement removes the unit, its policy and the program tree, keeps data.
reset_case
service_state="enabled"
( source "${TMP_DIR}/gate.sh"; retire_cubes3lvol_service )
grep -q 'disable --now cube-sandbox-s3lvol.service' "${systemctl_calls}" \
  || fail "retirement must disable the old service"
grep -q 'logrotate.d/s3lvol' "${rm_calls}" || fail "retirement must remove the old policy"
grep -q 'CubeS3lvol' "${rm_calls}" || fail "retirement must remove the old program tree"
if grep -q '/data/cubelet' "${rm_calls}"; then
  fail "retirement must keep local WAL/config/storage data"
fi

# 5b. A failing DB query warns instead of silently passing.
reset_case
docker_mode="present"
docker_exec_status=1
run_gate >"${TMP_DIR}/dbfail.out" 2>&1 || fail "a failed DB query must not block the gate on its own"
grep -q 'WARNING: cannot query the database' "${TMP_DIR}/dbfail.out" \
  || fail "a failed DB query must warn"
[[ "$(wc -l < "${docker_exec_calls_file}")" -eq 1 ]] || fail "failed DB query must run exactly once"

# 5c. External databases cannot be preflighted; the gate warns and lets
#     CubeMaster enforce the same check at startup.
reset_case
docker_mode="present"
CUBE_EXTERNAL_MYSQL_HOST="mysql.example"
run_gate >"${TMP_DIR}/extdb.out" 2>&1 || fail "external DB must not block on preflight"
grep -q 'external database' "${TMP_DIR}/extdb.out" || fail "external DB must warn"
[[ ! -s "${docker_exec_calls_file}" ]] || fail "external DB must not query the bundled container"

# 5d. Compute nodes do not own the database.
reset_case
DEPLOY_ROLE="compute"
docker_mode="present"
run_gate >/dev/null 2>&1 || fail "compute role must skip the DB query"
[[ ! -s "${docker_exec_calls_file}" ]] || fail "compute role must not query the database"

# 5e. A stale [cow.s3] enable=true config blocks; enable=false does not.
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

# 8. Cold files only gate the removal-boundary upgrade, including the
#    arch-suffixed release versions the packages actually ship.
for version in "v0.9.0" "v0.9.0-amd64" "v1.0.0-rc1" "1.0.0-dev" ""; do
  ( source "${TMP_DIR}/gate.sh"; cubes3lvol_cold_files_matter "${version}" ) \
    || fail "cold files must gate upgrade from version '${version}'"
done
for version in "v1.0.0" "v1.0.0-amd64" "v1.0.0-arm64" "v1.0.1-amd64" "v1.1.0"; do
  if ( source "${TMP_DIR}/gate.sh"; cubes3lvol_cold_files_matter "${version}" ); then
    fail "cold files must not gate upgrade from version '${version}'"
  fi
done

echo "ok: CubeS3lvol removal gate"
