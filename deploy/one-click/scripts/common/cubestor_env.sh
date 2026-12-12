#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
# Shared Cubestor metadata defaults, local Redis management, and preflight.
# Sourced by install.sh, enable.sh, init.sh, and cubestor-mount.sh.

# The named policy takes precedence over the old boolean on upgrades.
cubestor_local_cache() {
  local mode="${CUBE_CUBESTOR_LOCAL_CACHE:-}" legacy="${CUBE_CUBESTOR_DIRECT_IO:-false}"
  case "${mode,,}" in
    buffered|direct) printf '%s' "${mode,,}" ;;
    "")
      case "${legacy,,}" in
        true|1|yes|on) printf direct ;;
        false|0|no|off) printf buffered ;;
        *) die "CUBE_CUBESTOR_DIRECT_IO must be true or false" ;;
      esac ;;
    *) die "CUBE_CUBESTOR_LOCAL_CACHE must be buffered or direct" ;;
  esac
}

cubestor_url_has_password() {
  [[ "${1:-}" =~ ^[A-Za-z][A-Za-z0-9+.-]*://[^/@]*:[^/@]+@ ]]
}

cubestor_generate_secret() {
  local length="${1:-24}" pass=""
  if command -v openssl >/dev/null 2>&1; then
    pass="$(openssl rand -hex "$(( (length + 1) / 2 ))" | tr -d '\n')"
    pass="${pass:0:${length}}"
  else
    pass="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | dd bs=1 count="${length}" 2>/dev/null || true)"
  fi
  [[ ${#pass} -ge 16 ]] || die "failed to generate random Cubestor Redis password"
  printf '%s' "${pass}"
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

# Fill CUBE_CUBESTOR_META_URL when it is empty. A random password is generated
# only on control nodes for that derived built-in Redis, never for an external
# URL the operator supplied.
cubestor_derive_meta_defaults() {
  local role="$1" host
  CUBESTOR_META_URL_DERIVED=0
  CUBESTOR_META_PASSWORD_GENERATED=0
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
  if [[ "${CUBESTOR_META_URL_DERIVED}" == "1" && "${role}" != "compute" \
        && -z "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
    CUBE_CUBESTOR_META_PASSWORD="$(cubestor_generate_secret 24)"
    CUBESTOR_META_PASSWORD_GENERATED=1
  fi
}

cubestor_require_compute_meta_password() {
  local role="$1"
  [[ "${role}" == "compute" && "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" \
     && "${CUBESTOR_META_URL_DERIVED:-0}" == "1" ]] || return 0
  if [[ -z "${CUBE_CUBESTOR_META_PASSWORD:-}" ]] && ! cubestor_url_has_password "${CUBE_CUBESTOR_META_URL:-}"; then
    die "CUBE_CUBESTOR_META_PASSWORD is required on compute nodes using the control-plane Cubestor Redis. Copy it from the control node (grep '^CUBE_CUBESTOR_META_PASSWORD=' /usr/local/services/cubetoolbox/.one-click.env) into .env, or set ONE_CLICK_ENABLE_CUBESTOR=0."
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

# Start or rotate the host-local dedicated Cubestor Redis container when
# meta_url targets a local IPv4 address. Changing CUBE_CUBESTOR_META_PASSWORD
# recreates the container while preserving the persistent data volume.
cubestor_ensure_local_redis() {
  local meta_url="$1" allow_create="${2:-0}"
  local redis_password="" redis_host="" redis_port=""
  if [[ "${meta_url}" =~ ^redis://:([^@]+)@([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+):([0-9]+)/[0-9]+$ ]]; then
    redis_password="${BASH_REMATCH[1]}"
    redis_host="${BASH_REMATCH[2]}"
    redis_port="${BASH_REMATCH[3]}"
  elif [[ "${meta_url}" =~ ^redis://([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+):([0-9]+)/[0-9]+$ \
      && -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
    redis_password="${CUBE_CUBESTOR_META_PASSWORD}"
    redis_host="${BASH_REMATCH[1]}"
    redis_port="${BASH_REMATCH[2]}"
  else
    return 0
  fi
  ip -o -4 addr show 2>/dev/null | awk '{print $4}' | cut -d/ -f1 |
    grep -qxF "${redis_host}" || return 0

  local container="cube-sandbox-cubestor-redis"
  local volume="cube-sandbox-cubestor-redis-data"
  local image="${CUBE_SANDBOX_REDIS_IMAGE:-cube-sandbox-image.tencentcloudcr.com/opensource/redis:7-alpine}"
  local need_create=0 current_pw=""

  if docker container inspect "${container}" >/dev/null 2>&1; then
    current_pw="$(docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${container}" 2>/dev/null \
      | sed -n 's/^REDIS_PASSWORD=//p' | head -n1 || true)"
    if [[ "${current_pw}" != "${redis_password}" ]]; then
      log "recreating dedicated Cubestor Redis ${container} with updated password (preserving volume ${volume})"
      docker rm -f "${container}" >/dev/null
      need_create=1
    else
      docker start "${container}" >/dev/null 2>&1 || true
    fi
  elif [[ "${allow_create}" == "1" ]]; then
    need_create=1
  else
    die "dedicated Cubestor Redis ${container} is missing; run scripts/cubestor/init.sh on the control node"
  fi

  if [[ "${need_create}" == "1" ]]; then
    docker volume create "${volume}" >/dev/null
    log "starting dedicated Cubestor JuiceFS Redis on ${redis_host}:${redis_port}"
    REDIS_PASSWORD="${redis_password}" docker run -d --restart unless-stopped --name "${container}" \
      --env REDIS_PASSWORD \
      -p "${redis_host}:${redis_port}:6379" \
      -v "${volume}:/data" \
      "${image}" sh -c 'exec redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"' >/dev/null
  fi

  local _
  for _ in $(seq 1 30); do
    docker exec "${container}" redis-cli -a "${redis_password}" ping 2>/dev/null |
      grep -qx PONG && return 0
    sleep 1
  done
  die "dedicated Cubestor Redis did not become ready; check docker logs ${container}"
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
