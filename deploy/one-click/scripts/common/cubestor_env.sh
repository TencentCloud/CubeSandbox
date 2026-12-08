#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
# Shared Cubestor metadata defaults and read-only kernel preflight.
# Sourced by install.sh, enable.sh, init.sh, and cubestor-mount.sh.

cubestor_url_has_password() {
  [[ "${1:-}" =~ ^[A-Za-z][A-Za-z0-9+.-]*://[^/@]*:[^/@]+@ ]]
}

cubestor_kernel_module_ready() {
  local module="$1" filename sysfs
  filename="$(modinfo -F filename "${module}" 2>/dev/null || true)"
  if [[ -n "${filename}" ]]; then
    return 0
  fi
  sysfs="/sys/module/${module//-/_}"
  [[ -d "${sysfs}" ]]
}

# Fill CUBE_CUBESTOR_META_URL when it is empty. The default password is applied
# only for that derived built-in Redis, never for a URL the operator supplied.
cubestor_derive_meta_defaults() {
  local role="$1" host
  CUBESTOR_META_URL_DERIVED=0
  if [[ -z "${CUBE_CUBESTOR_META_URL:-}" ]]; then
    if [[ "${role}" == "compute" && -n "${ONE_CLICK_CONTROL_PLANE_IP:-}" ]]; then
      CUBE_CUBESTOR_META_URL="redis://${ONE_CLICK_CONTROL_PLANE_IP}:6381/0"
      CUBESTOR_META_URL_DERIVED=1
    elif [[ "${role}" == "compute" && -n "${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR:-}" ]]; then
      host="${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR%%:*}"
      CUBE_CUBESTOR_META_URL="redis://${host}:6381/0"
      CUBESTOR_META_URL_DERIVED=1
    elif [[ "${role}" != "compute" && -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
      CUBE_CUBESTOR_META_URL="redis://${CUBE_SANDBOX_NODE_IP}:6381/0"
      CUBESTOR_META_URL_DERIVED=1
    fi
  fi
  if [[ "${CUBESTOR_META_URL_DERIVED}" == "1" && -z "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
    CUBE_CUBESTOR_META_PASSWORD="cube_stor_redis_pass"
  fi
}

cubestor_tcp_reachable() {
  local host="$1" port="$2" wait_s="${3:-2}"
  if command -v timeout >/dev/null 2>&1; then
    timeout "${wait_s}" bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "${host}" "${port}" >/dev/null 2>&1
  else
    bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "${host}" "${port}" >/dev/null 2>&1
  fi
}

# For a compute node using default-derived built-in Redis (not explicitly forced
# on), keep Cubestor off when the control plane does not expose :6381.
cubestor_compute_probe_default_redis() {
  local role="$1" explicit="${2:-0}"
  [[ "${role}" == "compute" && "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" \
     && "${CUBESTOR_META_URL_DERIVED:-0}" == "1" && "${explicit}" != "1" ]] || return 0
  if [[ "${CUBE_CUBESTOR_META_URL}" =~ ^redis://([^/:@]+):([0-9]+)/ ]]; then
    local host="${BASH_REMATCH[1]}" port="${BASH_REMATCH[2]}"
    if ! cubestor_tcp_reachable "${host}" "${port}" "${CUBE_CUBESTOR_PROBE_TIMEOUT_S:-2}"; then
      ONE_CLICK_ENABLE_CUBESTOR=0
      return 1
    fi
  fi
  return 0
}

cubestor_derive_bucket_default() {
  local role="$1"
  if [[ -z "${CUBE_CUBESTOR_BUCKET:-}" && "${role}" != "compute" \
        && "${CUBE_SANDBOX_MINIO_ENABLED:-0}" == "1" && -n "${CUBE_S3_ENDPOINT:-}" ]]; then
    CUBE_CUBESTOR_BUCKET="${CUBE_S3_ENDPOINT%/}/cubestor"
  fi
}

cubestor_check_kernel_and_ports() {
  local frontend="${1:-nvme}"
  if [[ ! -c /dev/fuse ]] && ! cubestor_kernel_module_ready fuse; then
    die "Cubestor requires kernel FUSE (/dev/fuse is missing). Load the fuse module, or set ONE_CLICK_ENABLE_CUBESTOR=0."
  fi
  case "${frontend}" in
    nvme)
      cubestor_kernel_module_ready nvme_tcp \
        || die "Cubestor NVMe frontend requires the nvme-tcp kernel module. Install it, set CUBE_CUBESTOR_FRONTEND=nbd, or set ONE_CLICK_ENABLE_CUBESTOR=0."
      ;;
    nbd)
      cubestor_kernel_module_ready nbd \
        || die "Cubestor NBD frontend requires the nbd kernel module. Install it, set CUBE_CUBESTOR_FRONTEND=nvme, or set ONE_CLICK_ENABLE_CUBESTOR=0."
      ;;
    *)
      die "CUBE_CUBESTOR_FRONTEND must be nvme or nbd (got: '${frontend}')"
      ;;
  esac
  if [[ "${ONE_CLICK_ENABLE_S3LVOL:-0}" == "1" && "${frontend}" == "nvme" \
        && "${CUBE_CUBESTOR_NVME_PORT:-4420}" == "${RCOW_LISTEN_PORT:-4420}" ]]; then
    die "CUBE_CUBESTOR_NVME_PORT (${CUBE_CUBESTOR_NVME_PORT:-4420}) collides with CubeS3lvol RCOW_LISTEN_PORT (${RCOW_LISTEN_PORT:-4420}). Set a different CUBE_CUBESTOR_NVME_PORT, or turn off ONE_CLICK_ENABLE_S3LVOL or ONE_CLICK_ENABLE_CUBESTOR."
  fi
}
