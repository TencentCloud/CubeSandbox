#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./common.sh
source "${SCRIPT_DIR}/common.sh"

require_root
require_cmd pgrep
ensure_systemd_runtime_dirs
"${SCRIPT_DIR}/prepare-compute-role.sh"

CUBELET_BIN="${TOOLBOX_ROOT}/Cubelet/bin/cubelet"
CUBELET_CONFIG="${TOOLBOX_ROOT}/Cubelet/config/config.toml"
CUBELET_DYNAMICCONF="${TOOLBOX_ROOT}/Cubelet/dynamicconf/conf.yaml"
PID_FILE="${SYSTEMD_RUNTIME_DIR}/cubelet.pid"
PATTERN="^${CUBELET_BIN} --config"

ensure_executable "${CUBELET_BIN}"
ensure_file "${CUBELET_CONFIG}"
ensure_file "${CUBELET_DYNAMICCONF}"
write_cubelet_s3lvol_enable "${CUBELET_CONFIG}" "${ONE_CLICK_ENABLE_S3LVOL:-0}"
write_cubelet_jfs_config \
  "${CUBELET_CONFIG}" \
  "${CUBE_JFS_MOUNT_PATH:-/data/cubelet/storage/jfs}" \
  "${CUBE_JFS_ROOT:-.}" \
  "${CUBE_JFS_CACHE_DIR:-/data/cubelet/jfs-cache}" \
  "${ONE_CLICK_ENABLE_JFS:-0}"
# Re-apply the Cubestor desired state on every start: a package upgrade replaces
# config.toml, which would otherwise silently disable a working Cubestor backend.
# The unit itself still enables the mount explicitly (scripts/cubestor).
write_cubelet_cubestor_config \
  "${CUBELET_CONFIG}" \
  "${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}" \
  "${CUBE_CUBESTOR_SHARE_DIR:-/data/cubelet/storage/cubestor/share}" \
  "${CUBE_CUBESTOR_CUBESTORCLI_PATH:-/usr/local/bin/cubestorcli}" \
  "${CUBE_CUBESTOR_CONTROL_SOCKET:-/run/cubestor/cubestord.ctl}" \
  "${ONE_CLICK_ENABLE_CUBESTOR:-0}" \
  "${CUBE_CUBESTOR_CONFIG_PATH:-${TOOLBOX_ROOT}/Cubelet/config/cubestor.conf}" \
  "${CUBE_CUBESTOR_COMMAND_TIMEOUT_MS:-}" \
  "${CUBE_CUBESTOR_SYNC_TIMEOUT_MS:-}" \
  "${CUBE_CUBESTOR_VERIFY_CRC:-false}"
mkdir -p \
  "${TOOLBOX_ROOT}/cube-vs/network" \
  "${TOOLBOX_ROOT}/cube-snapshot" \
  /tmp/cube \
  /data/log/Cubelet \
  /data/log/CubeShim \
  /data/log/CubeVmm \
  /data/cube-shim/disks \
  /data/snapshot_pack/disks \
  /data/cube-shared \
  /data/cube-shared/volume \
  /data/cubelet/state

if [[ -f "${PID_FILE}" ]]; then
  existing_pid="$(<"${PID_FILE}")"
  if [[ -n "${existing_pid}" ]] && kill -0 "${existing_pid}" >/dev/null 2>&1 && pid_matches_pattern "${existing_pid}" "${PATTERN}"; then
    log "cubelet already running pid=${existing_pid}"
    exit 0
  fi
  rm -f "${PID_FILE}"
fi

# Compute-plane process must not inherit the control-plane token on all-in-one hosts.
unset CUBE_CONTROL_PLANE_TOKEN

if [[ -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
  (
    export CUBE_SANDBOX_NODE_IP="${CUBE_SANDBOX_NODE_IP}"
    exec "${CUBELET_BIN}" --config "${CUBELET_CONFIG}" --dynamic-conf-path "${CUBELET_DYNAMICCONF}"
  ) &
else
  "${CUBELET_BIN}" --config "${CUBELET_CONFIG}" --dynamic-conf-path "${CUBELET_DYNAMICCONF}" &
fi
initial_pid=$!
log "cubelet initial pid=${initial_pid}"

for _ in {1..20}; do
  if ! kill -0 "${initial_pid}" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

refresh_pidfile_from_pattern "${PID_FILE}" "${PATTERN}" 20 1 || die "failed to determine cubelet child pid"
log "cubelet stable pid=$(<"${PID_FILE}")"
