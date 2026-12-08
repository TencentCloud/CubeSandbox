#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
# Initialize the JuiceFS volume used only by backend=cubestor.

set -euo pipefail
PREFIX="${CUBE_INSTALL_PREFIX:-/usr/local/services/cubetoolbox}"
ENV_FILE="${PREFIX}/.one-click.env"

log() { printf '[cubestor-init] %s\n' "$*"; }
die() { printf '[cubestor-init] ERROR: %s\n' "$*" >&2; exit 1; }
[[ "$(id -u)" -eq 0 ]] || die "run as root"
[[ -f "${ENV_FILE}" ]] || die "missing ${ENV_FILE}"
set -a
# shellcheck disable=SC1090
source "${ENV_FILE}"
set +a
[[ "${ONE_CLICK_DEPLOY_ROLE:-control}" != "compute" ]] || die "run this script on the control node"
[[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] || die "set ONE_CLICK_ENABLE_CUBESTOR=1 in ${ENV_FILE}"
command -v docker >/dev/null 2>&1 || die "docker is not installed"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common/cubestor_env.sh
source "${SCRIPT_DIR}/../common/cubestor_env.sh"
role="${ONE_CLICK_DEPLOY_ROLE:-control}"
cubestor_derive_meta_defaults "${role}"
cubestor_derive_bucket_default "${role}"

start_local_redis_if_configured() {
  local meta_url="$1"
  local redis_password redis_host redis_port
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
  docker volume create "${volume}" >/dev/null
  if docker container inspect "${container}" >/dev/null 2>&1; then
    docker start "${container}" >/dev/null
  else
    log "starting dedicated Cubestor JuiceFS Redis on ${redis_host}:${redis_port}"
    REDIS_PASSWORD="${redis_password}" docker run -d --restart unless-stopped --name "${container}" \
      --env REDIS_PASSWORD \
      -p "${redis_host}:${redis_port}:6379" \
      -v "${volume}:/data" \
      "${image}" sh -c 'exec redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"' >/dev/null
  fi
  for _ in $(seq 1 30); do
    docker exec "${container}" redis-cli -a "${redis_password}" ping 2>/dev/null |
      grep -qx PONG && return 0
    sleep 1
  done
  die "dedicated Cubestor Redis did not become ready; check docker logs ${container}"
}

image_int="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
image_cn="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
if [[ -n "${CUBE_CUBESTOR_JFS_IMAGE:-}" ]]; then
  image="${CUBE_CUBESTOR_JFS_IMAGE}"
elif [[ "${MIRROR:-}" == "cn" ]]; then
  image="${image_cn}"
else
  image="${image_int}"
fi
name="${CUBE_CUBESTOR_VOLUME_NAME:-cubestor}"
storage="${CUBE_CUBESTOR_STORAGE:-s3}"
bucket="${CUBE_CUBESTOR_BUCKET:-}"
access_key="${CUBE_CUBESTOR_ACCESS_KEY:-${CUBE_S3_ACCESS_KEY_ID:-}}"
secret_key="${CUBE_CUBESTOR_SECRET_KEY:-${CUBE_S3_SECRET_ACCESS_KEY:-}}"
: "${CUBE_CUBESTOR_META_URL:?set CUBE_CUBESTOR_META_URL in ${ENV_FILE}}"
if cubestor_url_has_password "${CUBE_CUBESTOR_META_URL}" && [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
  die "do not set both CUBE_CUBESTOR_META_PASSWORD and a password in CUBE_CUBESTOR_META_URL"
fi
[[ -n "${bucket}" ]] || die "set CUBE_CUBESTOR_BUCKET in ${ENV_FILE}"
if [[ -n "${access_key}" && -z "${secret_key}" ]] || [[ -z "${access_key}" && -n "${secret_key}" ]]; then
  die "object-storage access key and secret key must be set together"
fi

start_local_redis_if_configured "${CUBE_CUBESTOR_META_URL}"
meta_env_args=()
if [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
  export META_PASSWORD="${CUBE_CUBESTOR_META_PASSWORD}"
  meta_env_args+=(--env META_PASSWORD)
fi
if docker image inspect "${image}" >/dev/null 2>&1; then
  log "using local JuiceFS image ${image}"
else
  log "pulling JuiceFS image ${image}"
  docker pull "${image}" >/dev/null || die "pull failed for ${image}"
fi
juicefs_status() {
  docker run --rm "${meta_env_args[@]}" --entrypoint juicefs "${image}" \
    status "${CUBE_CUBESTOR_META_URL}" >/dev/null 2>&1
}
if juicefs_status; then
  log "Cubestor JuiceFS volume ${name} already exists"
  exit 0
fi
log "initializing Cubestor JuiceFS volume ${name} when absent"
ACCESS_KEY="${access_key}" SECRET_KEY="${secret_key}" \
docker run --rm --env ACCESS_KEY --env SECRET_KEY "${meta_env_args[@]}" \
  --entrypoint juicefs "${image}" format \
  --no-update \
  --storage "${storage}" \
  --bucket "${bucket}" \
  --block-size "${CUBE_CUBESTOR_BLOCK_SIZE:-1M}" \
  --compress "${CUBE_CUBESTOR_COMPRESS:-lz4}" \
  "${CUBE_CUBESTOR_META_URL}" "${name}"
juicefs_status || die "Cubestor JuiceFS volume ${name} did not become ready"
log "Cubestor JuiceFS volume is ready"
