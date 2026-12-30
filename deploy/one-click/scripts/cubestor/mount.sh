#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
# Enable or disable the node-local Cubestor JuiceFS + cubestord data plane.

set -euo pipefail
PREFIX="${CUBE_INSTALL_PREFIX:-/usr/local/services/cubetoolbox}"
ENV_FILE="${PREFIX}/.one-click.env"
CUBELET_CONFIG="${PREFIX}/Cubelet/config/config.toml"

log() { printf '[cubestor-mount] %s\n' "$*"; }
die() { printf '[cubestor-mount] ERROR: %s\n' "$*" >&2; exit 1; }
[[ "$(id -u)" -eq 0 ]] || die "run as root"
[[ -f "${ENV_FILE}" ]] || die "missing ${ENV_FILE}"
[[ -f "${CUBELET_CONFIG}" ]] || die "missing ${CUBELET_CONFIG}"
set -a
# shellcheck disable=SC1090
source "${ENV_FILE}"
set +a

action="${1:-mount}"
case "${action}" in mount|unmount) ;; *) die "usage: $0 [mount|unmount]" ;; esac

local_dir="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
share_dir="${CUBE_CUBESTOR_SHARE_DIR:-/data/cubelet/storage/cubestor/share}"
# Readiness is the cubestord control endpoint written into cubestor.conf
# (control-socket), not a data-plane socket. Cubelet reads the same value from
# that file, so config_path there is what actually matters.
socket_path="${CUBE_CUBESTOR_CONTROL_SOCKET:-/run/cubestor/cubestord.ctl}"
cubestorcli_path="${CUBE_CUBESTOR_CUBESTORCLI_PATH:-/usr/local/bin/cubestorcli}"
cubestor_conf="${CUBE_CUBESTOR_CONFIG_PATH:-${PREFIX}/Cubelet/config/cubestor.conf}"

# shellcheck source=../common/cubelet_config.sh
source "${PREFIX}/scripts/common/cubelet_config.sh"

patch_cubelet_cubestor() {
  local enabled_flag="$1"
  local baseline_dir="${PREFIX}/.config-baseline"
  local baseline_cfg="${baseline_dir}/Cubelet/config/config.toml"
  local target
  for target in "${CUBELET_CONFIG}" "${baseline_cfg}"; do
    if [[ "${target}" == "${baseline_cfg}" ]]; then
      [[ ! -L "${baseline_dir}" && ! -L "${baseline_cfg}" && -f "${baseline_cfg}" ]] || continue
    fi
    write_cubelet_cubestor_config \
      "${target}" \
      "${local_dir}" \
      "${share_dir}" \
      "${cubestorcli_path}" \
      "${socket_path}" \
      "${enabled_flag}" \
      "${cubestor_conf}" \
      "${CUBE_CUBESTOR_COMMAND_TIMEOUT_MS:-}" \
      "${CUBE_CUBESTOR_SYNC_TIMEOUT_MS:-}" \
      "${CUBE_CUBESTOR_VERIFY_CRC:-false}" \
      "${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL:-}"
    if [[ "${target}" == "${baseline_cfg}" ]]; then
      chmod 600 "${baseline_cfg}"
    fi
  done
}

if [[ "${action}" == "unmount" ]]; then
  patch_cubelet_cubestor 0
  systemctl restart cube-sandbox-cubelet.service
  systemctl disable --now cube-sandbox-cubestor.service
  log "Cubestor storage is disabled"
  exit 0
fi

[[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] \
  || die "set ONE_CLICK_ENABLE_CUBESTOR=1 in ${ENV_FILE}"
[[ -x "${cubestorcli_path}" ]] || die "cubestorcli is not executable: ${cubestorcli_path}"
mkdir -p "${local_dir}" "${share_dir}"
patch_cubelet_cubestor 1
systemctl daemon-reload
systemctl enable cube-sandbox-cubestor.service
systemctl restart cube-sandbox-cubestor.service
systemctl is-active --quiet cube-sandbox-cubestor.service \
  || die "cube-sandbox-cubestor.service did not become active"
is_endpoint_ready() {
  local endpoint="$1"
  if [[ "${endpoint}" == /* ]]; then
    [[ -S "${endpoint}" ]]
    return $?
  fi
  local host="${endpoint%:*}"
  local port="${endpoint##*:}"
  [[ -n "${host}" && "${port}" =~ ^[0-9]+$ ]] && (exec 3<>"/dev/tcp/${host}/${port}") >/dev/null 2>&1
}

for _ in $(seq 1 50); do
  is_endpoint_ready "${socket_path}" && break
  sleep 0.1
done
is_endpoint_ready "${socket_path}" || die "Cubestor control endpoint did not become ready: ${socket_path}"
systemctl restart cube-sandbox-cubelet.service
log "Cubestor storage is ready: local=${local_dir} share=${share_dir} socket=${socket_path}"
