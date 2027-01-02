#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Bring up cube-proxy on the control node from a release-matched image.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./common.sh
source "${SCRIPT_DIR}/common.sh"
# shellcheck source=./compose-lib.sh
source "${SCRIPT_DIR}/compose-lib.sh"

require_root
require_cmd docker
require_cmd sed
require_cmd ss

CUBE_PROXY_ENABLE="${CUBE_PROXY_ENABLE:-1}"
[[ "${CUBE_PROXY_ENABLE}" == "1" ]] || die "CUBE_PROXY_ENABLE must be 1; cube proxy is required in one-click deployment"

PROXY_DIR="${TOOLBOX_ROOT}/cubeproxy"
CUBE_PROXY_LOG_DIR="/data/log/cube-proxy"
CUBE_PROXY_CERT_DIR="${CUBE_PROXY_CERT_DIR:-${PROXY_DIR}/certs}"
CERT_DIR="${CUBE_PROXY_CERT_DIR}"
GLOBAL_TEMPLATE="${PROXY_DIR}/global.conf.template"
GLOBAL_CONF="${PROXY_DIR}/global.conf"
COMPOSE_TEMPLATE="${PROXY_DIR}/docker-compose.yaml.template"
COMPOSE_FILE="${PROXY_DIR}/docker-compose.yaml"

# Image resolution priority mirrors cube-egress / cubestord:
#   1. CUBE_SANDBOX_CUBE_PROXY_IMAGE (explicit operator override)
#   2. MIRROR=cn  -> cube-sandbox-cn.tencentcloudcr.com (China-region)
#   3. default    -> cube-sandbox-int.tencentcloudcr.com (international)
#
# Published by CubeProxy/Makefile's `make push` / release workflow to both
# registries under the release tag (kept in sync by scripts/bump-image.sh).
CUBE_PROXY_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-proxy:v1.0.0-rc2"
CUBE_PROXY_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cube-proxy:v1.0.0-rc2"
if [[ -n "${CUBE_SANDBOX_CUBE_PROXY_IMAGE:-}" ]]; then
  CUBE_PROXY_IMAGE="${CUBE_SANDBOX_CUBE_PROXY_IMAGE}"
elif [[ "${MIRROR:-}" == "cn" ]]; then
  CUBE_PROXY_IMAGE="${CUBE_PROXY_IMAGE_CN_DEFAULT}"
else
  CUBE_PROXY_IMAGE="${CUBE_PROXY_IMAGE_INT_DEFAULT}"
fi
CUBE_PROXY_CONTAINER_NAME="${CUBE_PROXY_CONTAINER_NAME:-cube-proxy}"
CUBE_SANDBOX_NODE_IP="${CUBE_SANDBOX_NODE_IP:-}"
CUBE_PROXY_REDIS_IP="${CUBE_PROXY_REDIS_IP:-127.0.0.1}"
CUBE_PROXY_REDIS_PORT="${CUBE_PROXY_REDIS_PORT:-${CUBE_SANDBOX_REDIS_PORT:-6379}}"
CUBE_PROXY_REDIS_PASSWORD="${CUBE_PROXY_REDIS_PASSWORD:-${CUBE_EXTERNAL_REDIS_PASSWORD:-${CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123}}}"
CUBE_PROXY_REDIS_CLUSTER_NODES="${CUBE_PROXY_REDIS_CLUSTER_NODES:-${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}}"
CUBE_PROXY_REDIS_MASTER_NAME="${CUBE_PROXY_REDIS_MASTER_NAME:-${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}}"
CUBE_PROXY_REDIS_SENTINEL_NODES="${CUBE_PROXY_REDIS_SENTINEL_NODES:-${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}}"
CUBE_PROXY_REDIS_SENTINEL_PASSWORD="${CUBE_PROXY_REDIS_SENTINEL_PASSWORD:-${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD:-}}"

if [[ -n "${CUBE_PROXY_REDIS_CLUSTER_NODES}" ]]; then
  [[ -z "${CUBE_PROXY_REDIS_MASTER_NAME}" && -z "${CUBE_PROXY_REDIS_SENTINEL_NODES}" ]] || die "Redis Cluster cannot use Sentinel"
fi

CUBE_PROXY_HTTPS_PORT="${CUBE_PROXY_HTTPS_PORT:-443}"
CUBE_PROXY_HTTP_PORT="${CUBE_PROXY_HTTP_PORT:-80}"
CUBE_PROXY_GRPC_PORT="${CUBE_PROXY_GRPC_PORT:-9090}"
CUBE_PROXY_SSL_CERT="${CUBE_PROXY_SSL_CERT:-cube.app+3.pem}"
CUBE_PROXY_SSL_KEY="${CUBE_PROXY_SSL_KEY:-cube.app+3-key.pem}"
# Master must reach this listener to invalidate stale routes. Restrict the
# admin listener to the trusted control plane.
CUBE_PROXY_ADMIN_LISTEN="${CUBE_PROXY_ADMIN_LISTEN:-${CUBE_SANDBOX_NODE_IP}}"
# Port the /admin/* server binds to. cube-proxy uses host networking, so this
# port must be free on the host; override when 8082 is already taken.
CUBE_PROXY_ADMIN_PORT="${CUBE_PROXY_ADMIN_PORT:-8082}"

# CubeProxy Prometheus request metrics (enabled by default).
CUBE_PROXY_METRICS_ENABLE="${CUBE_PROXY_METRICS_ENABLE:-1}"
CUBE_PROXY_METRICS_LISTEN="${CUBE_PROXY_METRICS_LISTEN:-127.0.0.1:18082}"
CUBE_PROXY_OTEL_ENDPOINT="${CUBE_PROXY_OTEL_ENDPOINT:-}"
CUBE_PROXY_OTEL_SERVICE_NAME="${CUBE_PROXY_OTEL_SERVICE_NAME:-cube-proxy}"
CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS="${CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS:-2000}"
CUBE_PROXY_OTEL_TIMEOUT_MS="${CUBE_PROXY_OTEL_TIMEOUT_MS:-2000}"

# Master discovers replicas for route-cache invalidation.
load_idle_role_env cube-proxy
CUBE_PROXY_REGISTRY_ENABLE="${CUBE_PROXY_REGISTRY_ENABLE:-1}"
CUBE_PROXY_ID="${CUBE_PROXY_ID:-${CUBE_SANDBOX_NODE_IP}:${CUBE_PROXY_ADMIN_PORT}}"
CUBE_PROXY_ADMIN_URL="${CUBE_PROXY_ADMIN_URL:-http://${CUBE_SANDBOX_NODE_IP}:${CUBE_PROXY_ADMIN_PORT}}"
CUBE_PROXY_NODE_IP="${CUBE_PROXY_NODE_IP:-${CUBE_SANDBOX_NODE_IP}}"
CUBE_PROXY_VERSION="${CUBE_PROXY_VERSION:-}"
CUBE_PROXY_HEARTBEAT_INTERVAL_MS="${CUBE_PROXY_HEARTBEAT_INTERVAL_MS:-5000}"
CUBE_PROXY_REGISTRY_REDIS_HOST="${CUBE_PROXY_REGISTRY_REDIS_HOST:-${CUBE_PROXY_REDIS_IP}}"
CUBE_PROXY_REGISTRY_REDIS_PORT="${CUBE_PROXY_REGISTRY_REDIS_PORT:-${CUBE_PROXY_REDIS_PORT}}"
CUBE_PROXY_REGISTRY_REDIS_PASSWORD="${CUBE_PROXY_REGISTRY_REDIS_PASSWORD:-${CUBE_PROXY_REDIS_PASSWORD}}"
# Prefer CUBE_EXTERNAL_REDIS_DB; keep legacy per-component knobs as fallback
# for hand-written envs that still set them alone.
if [[ -z "${CUBE_EXTERNAL_REDIS_DB:-}" \
   && -n "${CUBE_PROXY_REDIS_DB:-}" \
   && -n "${CUBE_PROXY_REGISTRY_REDIS_DB:-}" ]]; then
  CUBE_PROXY_REDIS_DB="$(normalize_redis_db "${CUBE_PROXY_REDIS_DB}" "CUBE_PROXY_REDIS_DB")"
  CUBE_PROXY_REGISTRY_REDIS_DB="$(normalize_redis_db \
    "${CUBE_PROXY_REGISTRY_REDIS_DB}" "CUBE_PROXY_REGISTRY_REDIS_DB")"
  [[ "${CUBE_PROXY_REDIS_DB}" == "${CUBE_PROXY_REGISTRY_REDIS_DB}" ]] \
    || die "CUBE_PROXY_REDIS_DB (${CUBE_PROXY_REDIS_DB}) and CUBE_PROXY_REGISTRY_REDIS_DB (${CUBE_PROXY_REGISTRY_REDIS_DB}) conflict; set CUBE_EXTERNAL_REDIS_DB or make them equal"
fi
CUBE_PROXY_REDIS_DB="$(normalize_redis_db \
  "${CUBE_EXTERNAL_REDIS_DB:-${CUBE_PROXY_REDIS_DB:-${CUBE_PROXY_REGISTRY_REDIS_DB:-0}}}" \
  "CUBE_EXTERNAL_REDIS_DB/CUBE_PROXY_REDIS_DB")"
CUBE_PROXY_REGISTRY_REDIS_DB="${CUBE_PROXY_REDIS_DB}"
if [[ -n "${CUBE_PROXY_REDIS_CLUSTER_NODES}" ]]; then
  [[ "${CUBE_PROXY_REDIS_DB}" == "0" ]] || die "Redis Cluster requires DB 0"
fi
CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES="${CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES:-${CUBE_PROXY_REDIS_CLUSTER_NODES}}"
CUBE_PROXY_REGISTRY_REDIS_MASTER_NAME="${CUBE_PROXY_REGISTRY_REDIS_MASTER_NAME:-${CUBE_PROXY_REDIS_MASTER_NAME}}"
CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES="${CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES:-${CUBE_PROXY_REDIS_SENTINEL_NODES}}"
CUBE_PROXY_REGISTRY_REDIS_SENTINEL_PASSWORD="${CUBE_PROXY_REGISTRY_REDIS_SENTINEL_PASSWORD:-${CUBE_PROXY_REDIS_SENTINEL_PASSWORD}}"
COMPOSE_DETACH="${ONE_CLICK_COMPOSE_DETACH:-1}"
MKCERT_BUNDLED_BIN="${TOOLBOX_ROOT}/support/bin/mkcert"
PREPARE_ONLY="${ONE_CLICK_PREPARE_ONLY:-0}"

ensure_dir "${PROXY_DIR}"
mkdir -p "${CUBE_PROXY_LOG_DIR}"
mkdir -p "${CERT_DIR}"
ensure_file "${GLOBAL_TEMPLATE}"
ensure_file "${COMPOSE_TEMPLATE}"
[[ -n "${CUBE_SANDBOX_NODE_IP}" ]] || die "CUBE_SANDBOX_NODE_IP is required for cube proxy"
case "${COMPOSE_DETACH}" in
  0|1) ;;
  *) die "unsupported ONE_CLICK_COMPOSE_DETACH: ${COMPOSE_DETACH} (expected 0 or 1)" ;;
esac

# Host-network ports cube-proxy binds must be valid TCP ports.
_validate_host_port() {
  local name="$1" port="$2"
  [[ "${port}" =~ ^[0-9]+$ ]] && (( port >= 1 && port <= 65535 )) \
    || die "${name} must be a valid TCP port (1-65535), got: '${port}'"
}
_validate_host_port CUBE_PROXY_HTTP_PORT  "${CUBE_PROXY_HTTP_PORT}"
_validate_host_port CUBE_PROXY_HTTPS_PORT "${CUBE_PROXY_HTTPS_PORT}"
_validate_host_port CUBE_PROXY_GRPC_PORT  "${CUBE_PROXY_GRPC_PORT}"
_validate_host_port CUBE_PROXY_ADMIN_PORT "${CUBE_PROXY_ADMIN_PORT}"
if [[ "${CUBE_PROXY_ADMIN_PORT}" == "${CUBE_PROXY_HTTP_PORT}" \
   || "${CUBE_PROXY_ADMIN_PORT}" == "${CUBE_PROXY_HTTPS_PORT}" \
   || "${CUBE_PROXY_ADMIN_PORT}" == "${CUBE_PROXY_GRPC_PORT}" ]]; then
  die "CUBE_PROXY_ADMIN_PORT (${CUBE_PROXY_ADMIN_PORT}) must differ from CUBE_PROXY_HTTP_PORT (${CUBE_PROXY_HTTP_PORT}), CUBE_PROXY_HTTPS_PORT (${CUBE_PROXY_HTTPS_PORT}) and CUBE_PROXY_GRPC_PORT (${CUBE_PROXY_GRPC_PORT})"
fi

install_mkcert() {
  if command -v mkcert >/dev/null 2>&1; then
    return 0
  fi

  local target="/usr/local/bin/mkcert"
  if [[ -x "${MKCERT_BUNDLED_BIN}" ]]; then
    install -m 0755 "${MKCERT_BUNDLED_BIN}" "${target}"
  else
    die "mkcert not found in PATH or bundled location (${MKCERT_BUNDLED_BIN})"
  fi

  command -v mkcert >/dev/null 2>&1 || die "failed to install mkcert from bundled binary"
}

prepare_proxy_certs() {
  mkdir -p "${CERT_DIR}"
  if [[ -f "${CERT_DIR}/${CUBE_PROXY_SSL_CERT}" && -f "${CERT_DIR}/${CUBE_PROXY_SSL_KEY}" ]]; then
    return 0
  fi

  # Only auto-generate when using mkcert's default file naming. If the user
  # overrode CUBE_PROXY_SSL_CERT/KEY, they are expected to provision the cert
  # files themselves under CERT_DIR.
  if [[ "${CUBE_PROXY_SSL_CERT}" != "cube.app+3.pem" || "${CUBE_PROXY_SSL_KEY}" != "cube.app+3-key.pem" ]]; then
    die "TLS cert/key not found at ${CERT_DIR}/${CUBE_PROXY_SSL_CERT} or ${CERT_DIR}/${CUBE_PROXY_SSL_KEY}; place them manually when overriding CUBE_PROXY_SSL_CERT/KEY"
  fi

  install_mkcert
  (
    cd "${CERT_DIR}"
    mkcert -install
    mkcert cube.app "*.cube.app" localhost 127.0.0.1
  ) >&2
}

prepare_proxy_certs

render_template_atomic \
  "${GLOBAL_TEMPLATE}" \
  "${GLOBAL_CONF}" \
  -e "s/__CUBE_PROXY_REDIS_IP__/$(escape_sed "${CUBE_PROXY_REDIS_IP}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_PORT__/$(escape_sed "${CUBE_PROXY_REDIS_PORT}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_PASSWORD__/$(escape_sed "${CUBE_PROXY_REDIS_PASSWORD}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_CLUSTER_NODES__/$(escape_sed "${CUBE_PROXY_REDIS_CLUSTER_NODES}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_MASTER_NAME__/$(escape_sed "${CUBE_PROXY_REDIS_MASTER_NAME}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_SENTINEL_NODES__/$(escape_sed "${CUBE_PROXY_REDIS_SENTINEL_NODES}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_SENTINEL_PASSWORD__/$(escape_sed "${CUBE_PROXY_REDIS_SENTINEL_PASSWORD}" '/')/g" \
  -e "s/__CUBE_PROXY_REDIS_DB__/$(escape_sed "${CUBE_PROXY_REDIS_DB}" '/')/g" \
  -e "s/__CUBE_PROXY_HOST_IP__/$(escape_sed "${CUBE_SANDBOX_NODE_IP}" '/')/g"

# Default worker_processes to min(nproc, 16). Unbounded worker_processes=auto
# on 128-512 CPU hosts opens 3*N reuseport sockets + 2*N IPC FDs in the master
# process and faults ~42 MB/worker for worker_connections=100000 (>20 GB idle
# RSS at 512 CPUs) while multiplying per-worker Redis pools and OTLP timers.
resolve_cube_proxy_worker_processes() {
  local want="${CUBE_PROXY_WORKER_PROCESSES:-}"
  local max_auto=16
  local detected

  if [[ -z "${want}" ]]; then
    detected="$(nproc 2>/dev/null || echo 4)"
    if [[ ! "${detected}" =~ ^[1-9][0-9]*$ ]]; then
      detected=4
    elif (( detected > max_auto )); then
      detected="${max_auto}"
    fi
    CUBE_PROXY_WORKER_PROCESSES="${detected}"
    return 0
  fi

  if [[ "${want}" == "auto" ]]; then
    CUBE_PROXY_WORKER_PROCESSES="${want}"
    return 0
  fi

  if [[ "${want}" =~ ^[1-9][0-9]*$ ]]; then
    if (( want > 64 )); then
      log "WARNING: CUBE_PROXY_WORKER_PROCESSES=${want} is high; each worker allocates ~42 MB for worker_connections=100000 plus per-worker Redis pools"
    fi
    CUBE_PROXY_WORKER_PROCESSES="${want}"
    return 0
  fi

  die "CUBE_PROXY_WORKER_PROCESSES must be a positive integer or 'auto', got: '${want}'"
}

# Resolve container ulimits.nofile (soft/hard) and clamp to host fs.nr_open.
# Unlike systemd's LimitNOFILE=, OCI runtimes (runc) fail container creation
# with EPERM if nofile exceeds fs.nr_open. Clamping keeps hardened hosts
# bootable (if fs.nr_open < 100000, nginx logs a non-fatal alert and runs with
# the clamped ceiling), while standard hosts (fs.nr_open >= 100000) keep master
# well above 1024 and give workers a hard ceiling >= worker_rlimit_nofile
# (100000) without CAP_SYS_RESOURCE.
resolve_cube_proxy_nofile_limits() {
  local soft="${CUBE_PROXY_NOFILE_SOFT:-65536}"
  local hard="${CUBE_PROXY_NOFILE_HARD:-524288}"
  local nr_open_path="${CUBE_PROXY_NR_OPEN_PATH:-/proc/sys/fs/nr_open}"
  local nr_open=""

  [[ "${soft}" =~ ^[1-9][0-9]*$ ]] \
    || die "CUBE_PROXY_NOFILE_SOFT must be a positive integer, got: '${soft}'"
  [[ "${hard}" =~ ^[1-9][0-9]*$ ]] \
    || die "CUBE_PROXY_NOFILE_HARD must be a positive integer, got: '${hard}'"
  (( soft <= hard )) \
    || die "CUBE_PROXY_NOFILE_SOFT (${soft}) must be <= CUBE_PROXY_NOFILE_HARD (${hard})"

  if [[ -r "${nr_open_path}" ]]; then
    nr_open="$(<"${nr_open_path}")"
    nr_open="${nr_open//[[:space:]]/}"
    if [[ "${nr_open}" =~ ^[1-9][0-9]*$ ]]; then
      if (( hard > nr_open )); then
        log "clamping cube-proxy nofile hard limit from ${hard} to host fs.nr_open (${nr_open})"
        hard="${nr_open}"
      fi
      if (( soft > hard )); then
        log "clamping cube-proxy nofile soft limit from ${soft} to ${hard}"
        soft="${hard}"
      fi
    fi
  fi

  CUBE_PROXY_NOFILE_SOFT="${soft}"
  CUBE_PROXY_NOFILE_HARD="${hard}"
}

resolve_cube_proxy_worker_processes
resolve_cube_proxy_nofile_limits
log "cube-proxy worker_processes=${CUBE_PROXY_WORKER_PROCESSES} nofile=${CUBE_PROXY_NOFILE_SOFT}:${CUBE_PROXY_NOFILE_HARD}"

NGINX_TEMPLATE="${PROXY_DIR}/nginx.conf.template"
NGINX_CONF="${PROXY_DIR}/nginx.conf"
ensure_file "${NGINX_TEMPLATE}"
render_template_atomic \
  "${NGINX_TEMPLATE}" \
  "${NGINX_CONF}" \
  -e "s/__CUBE_PROXY_WORKER_PROCESSES__/$(escape_sed "${CUBE_PROXY_WORKER_PROCESSES}")/g" \
  -e "s/__CUBE_PROXY_HTTPS_PORT__/$(escape_sed "${CUBE_PROXY_HTTPS_PORT}")/g" \
  -e "s/__CUBE_PROXY_HTTP_PORT__/$(escape_sed "${CUBE_PROXY_HTTP_PORT}")/g" \
  -e "s/__CUBE_PROXY_GRPC_PORT__/$(escape_sed "${CUBE_PROXY_GRPC_PORT}")/g" \
  -e "s/__CUBE_PROXY_ADMIN_LISTEN__/$(escape_sed "${CUBE_PROXY_ADMIN_LISTEN}")/g" \
  -e "s/__CUBE_PROXY_ADMIN_PORT__/$(escape_sed "${CUBE_PROXY_ADMIN_PORT}")/g" \
  -e "s/__CUBE_PROXY_SSL_CERT__/$(escape_sed "${CUBE_PROXY_SSL_CERT}")/g" \
  -e "s/__CUBE_PROXY_SSL_KEY__/$(escape_sed "${CUBE_PROXY_SSL_KEY}")/g"

# Escape YAML double-quoted content and Compose interpolation before sed.
escape_compose_value() {
  local value="$1"
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  value="${value//\$/\$\$}"
  value="${value//$'\r'/\\r}"
  value="${value//$'\n'/\\n}"
  value="${value//$'\t'/\\t}"
  escape_sed "${value}" '#'
}

render_template_atomic \
  "${COMPOSE_TEMPLATE}" \
  "${COMPOSE_FILE}" \
  -e "s#__CUBE_PROXY_IMAGE__#$(escape_sed "${CUBE_PROXY_IMAGE}" '#')#g" \
  -e "s#__CUBE_PROXY_CONTAINER_NAME__#$(escape_sed "${CUBE_PROXY_CONTAINER_NAME}" '#')#g" \
  -e "s#__CUBE_PROXY_NOFILE_SOFT__#$(escape_sed "${CUBE_PROXY_NOFILE_SOFT}" '#')#g" \
  -e "s#__CUBE_PROXY_NOFILE_HARD__#$(escape_sed "${CUBE_PROXY_NOFILE_HARD}" '#')#g" \
  -e "s#__CUBE_PROXY_CERT_DIR__#$(escape_sed "${CERT_DIR}" '#')#g" \
  -e "s#__CUBE_PROXY_GLOBAL_CONF__#$(escape_sed "${GLOBAL_CONF}" '#')#g" \
  -e "s#__CUBE_PROXY_NGINX_CONF__#$(escape_sed "${NGINX_CONF}" '#')#g" \
  -e "s#__CUBE_PROXY_METRICS_ENABLE__#$(escape_sed "${CUBE_PROXY_METRICS_ENABLE}" '#')#g" \
  -e "s#__CUBE_PROXY_METRICS_LISTEN__#$(escape_sed "${CUBE_PROXY_METRICS_LISTEN}" '#')#g" \
  -e "s#__CUBE_PROXY_OTEL_ENDPOINT__#$(escape_compose_value "${CUBE_PROXY_OTEL_ENDPOINT}")#g" \
  -e "s#__CUBE_PROXY_OTEL_SERVICE_NAME__#$(escape_compose_value "${CUBE_PROXY_OTEL_SERVICE_NAME}")#g" \
  -e "s#__CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS__#$(escape_compose_value "${CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS}")#g" \
  -e "s#__CUBE_PROXY_OTEL_TIMEOUT_MS__#$(escape_compose_value "${CUBE_PROXY_OTEL_TIMEOUT_MS}")#g" \
  -e "s#__CUBE_PROXY_REGISTRY_ENABLE__#$(escape_sed "${CUBE_PROXY_REGISTRY_ENABLE}" '#')#g" \
  -e "s#__CUBE_PROXY_ID__#$(escape_sed "${CUBE_PROXY_ID}" '#')#g" \
  -e "s#__CUBE_PROXY_ADMIN_URL__#$(escape_sed "${CUBE_PROXY_ADMIN_URL}" '#')#g" \
  -e "s#__CUBE_PROXY_NODE_IP__#$(escape_sed "${CUBE_PROXY_NODE_IP}" '#')#g" \
  -e "s#__CUBE_PROXY_VERSION__#$(escape_sed "${CUBE_PROXY_VERSION}" '#')#g" \
  -e "s#__CUBE_PROXY_HEARTBEAT_INTERVAL_MS__#$(escape_sed "${CUBE_PROXY_HEARTBEAT_INTERVAL_MS}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_HOST__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_HOST}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_PORT__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_PORT}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_PASSWORD__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_PASSWORD}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_DB__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_DB}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_CLUSTER_NODES}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_MASTER_NAME__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_MASTER_NAME}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_SENTINEL_NODES}" '#')#g" \
  -e "s#__CUBE_PROXY_REGISTRY_REDIS_SENTINEL_PASSWORD__#$(escape_sed "${CUBE_PROXY_REGISTRY_REDIS_SENTINEL_PASSWORD}" '#')#g"

if [[ "${PREPARE_ONLY}" == "1" ]]; then
  log "cube proxy runtime files prepared under ${PROXY_DIR}"
  exit 0
fi

compose_run down --remove-orphans >/dev/null 2>&1 || true
docker_rm_if_exists "${CUBE_PROXY_CONTAINER_NAME}"

# Host networking: HTTP/HTTPS/gRPC/admin (and metrics when enabled) must be
# free. Name the specific override variable so a collision on 80 does not tell
# the operator to change CUBE_PROXY_ADMIN_PORT.
proxy_ports=(
  "${CUBE_PROXY_HTTP_PORT}:CUBE_PROXY_HTTP_PORT"
  "${CUBE_PROXY_HTTPS_PORT}:CUBE_PROXY_HTTPS_PORT"
  "${CUBE_PROXY_GRPC_PORT}:CUBE_PROXY_GRPC_PORT"
  "${CUBE_PROXY_ADMIN_PORT}:CUBE_PROXY_ADMIN_PORT"
)
case "${CUBE_PROXY_METRICS_ENABLE,,}" in
  1|on|true|yes)
    metrics_port="${CUBE_PROXY_METRICS_LISTEN##*:}"
    if [[ "${metrics_port}" =~ ^[0-9]+$ ]]; then
      proxy_ports+=("${metrics_port}:CUBE_PROXY_METRICS_LISTEN")
    fi
    ;;
esac
for entry in "${proxy_ports[@]}"; do
  port="${entry%%:*}"
  override_var="${entry##*:}"
  if command_output_contains_fixed_string "LISTEN" ss -lnt "( sport = :${port} )"; then
    die "port ${port} is already in use; cube-proxy uses host networking and requires it to be free. Set ${override_var} to a free port (or stop the occupying process) and retry."
  fi
done

# Verify the resolved image supports Master-wake before replacing the running
# proxy so a stale custom override cannot silently break cold-route wakes.
verify_cube_proxy_master_wake_support() {
  local image="$1"
  if ! docker run --rm --entrypoint test "${image}" -f /usr/local/openresty/nginx/conf/includes/master_wake.inc >/dev/null 2>&1; then
    die "cube-proxy image ${image} is incompatible (missing Master-wake support); use a release-matched image or update CUBE_SANDBOX_CUBE_PROXY_IMAGE"
  fi
}

# Prefer an exact local image reference. This supports preloaded/offline images
# and avoids blocking startup on a registry lookup for operator overrides such
# as CUBE_SANDBOX_CUBE_PROXY_IMAGE=cube-proxy:<local-tag>.
if docker_image_exists "${CUBE_PROXY_IMAGE}"; then
  log "using local image ${CUBE_PROXY_IMAGE}"
else
  log "local image not found; pulling ${CUBE_PROXY_IMAGE}"
  docker pull "${CUBE_PROXY_IMAGE}" >/dev/null || \
    die "pull failed for ${CUBE_PROXY_IMAGE} and no local copy is cached; check registry reachability and credentials (or set MIRROR=cn / CUBE_SANDBOX_CUBE_PROXY_IMAGE)"
fi
verify_cube_proxy_master_wake_support "${CUBE_PROXY_IMAGE}"

if [[ "${COMPOSE_DETACH}" == "0" ]]; then
  compose_run up cube-proxy
  exit $?
fi

compose_run up -d cube-proxy

for _ in {1..40}; do
  state="$(docker inspect --format '{{.State.Status}}' "${CUBE_PROXY_CONTAINER_NAME}" 2>/dev/null || true)"
  if [[ "${state}" == "running" ]]; then
    break
  fi
  sleep 2
done
[[ "${state:-}" == "running" ]] || die "cube proxy container failed to start"

http_ready=0
https_ready=0
grpc_ready=0
admin_ready=0
for _ in {1..30}; do
  if [[ "${http_ready}" == "0" ]] && \
     command_output_contains_fixed_string "LISTEN" ss -lnt "( sport = :${CUBE_PROXY_HTTP_PORT} )"; then
    http_ready=1
  fi
  if [[ "${https_ready}" == "0" ]] && \
     command_output_contains_fixed_string "LISTEN" ss -lnt "( sport = :${CUBE_PROXY_HTTPS_PORT} )"; then
    https_ready=1
  fi
  if [[ "${grpc_ready}" == "0" ]] && \
     command_output_contains_fixed_string "LISTEN" ss -lnt "( sport = :${CUBE_PROXY_GRPC_PORT} )"; then
    grpc_ready=1
  fi
  if [[ "${admin_ready}" == "0" ]] && \
     command_output_contains_fixed_string "LISTEN" ss -lnt "( sport = :${CUBE_PROXY_ADMIN_PORT} )"; then
    admin_ready=1
  fi
  if [[ "${http_ready}" == "1" && "${https_ready}" == "1" && "${grpc_ready}" == "1" && "${admin_ready}" == "1" ]]; then
    log "cube proxy listening on ${CUBE_PROXY_HTTP_PORT}, ${CUBE_PROXY_HTTPS_PORT}, ${CUBE_PROXY_GRPC_PORT} and admin ${CUBE_PROXY_ADMIN_PORT}"
    exit 0
  fi
  sleep 2
done

readiness_failures=()
[[ "${http_ready}"  == "1" ]] || readiness_failures+=("HTTP port ${CUBE_PROXY_HTTP_PORT} (override CUBE_PROXY_HTTP_PORT)")
[[ "${https_ready}" == "1" ]] || readiness_failures+=("HTTPS port ${CUBE_PROXY_HTTPS_PORT} (override CUBE_PROXY_HTTPS_PORT)")
[[ "${grpc_ready}"  == "1" ]] || readiness_failures+=("gRPC port ${CUBE_PROXY_GRPC_PORT} (override CUBE_PROXY_GRPC_PORT)")
[[ "${admin_ready}" == "1" ]] || readiness_failures+=("admin port ${CUBE_PROXY_ADMIN_PORT} (override CUBE_PROXY_ADMIN_PORT)")
if [[ ${#readiness_failures[@]} -gt 0 ]]; then
  die "cube proxy did not become ready on: ${readiness_failures[*]} -- check 'docker logs ${CUBE_PROXY_CONTAINER_NAME}' for a bind() failure (the listen directives bind at nginx master startup, so an already-in-use port crash-loops the container)."
fi
