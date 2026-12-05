#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Bring up cube-proxy on the control node from a pre-published image
# (mirrors up-cube-lifecycle-manager.sh / cube-egress).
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

# Image resolution priority mirrors up-cube-lifecycle-manager.sh:
#   1. CUBE_SANDBOX_CUBE_PROXY_IMAGE (explicit operator override)
#   2. MIRROR=cn  → cn.tencentcloudcr.com (China-region pull-through)
#   3. default    → int.tencentcloudcr.com (overseas/international)
#
# The image is published by CubeProxy/Makefile's `make push` to both
# registries under the same :v0.8.0 tag; either default resolves
# to whatever the operator most recently published.
#
# Compatibility: CUBE_PROXY_IMAGE_TAG is deprecated (local compose build era).
# A non-default leftover value is honored once with a warning; the old default
# cube-proxy:one-click is ignored so upgrades adopt the pre-published image.
CUBE_PROXY_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-proxy:v0.8.0"
CUBE_PROXY_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cube-proxy:v0.8.0"
if [[ -z "${CUBE_SANDBOX_CUBE_PROXY_IMAGE:-}" && -n "${CUBE_PROXY_IMAGE_TAG:-}" ]]; then
  if [[ "${CUBE_PROXY_IMAGE_TAG}" == "cube-proxy:one-click" ]]; then
    log "CUBE_PROXY_IMAGE_TAG=cube-proxy:one-click is deprecated and ignored; set CUBE_SANDBOX_CUBE_PROXY_IMAGE or MIRROR to select the pre-published cube-proxy image"
  else
    log "CUBE_PROXY_IMAGE_TAG is deprecated; using ${CUBE_PROXY_IMAGE_TAG}. Set CUBE_SANDBOX_CUBE_PROXY_IMAGE instead"
    CUBE_SANDBOX_CUBE_PROXY_IMAGE="${CUBE_PROXY_IMAGE_TAG}"
  fi
fi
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
# Address the /admin/* server binds to. Defaults to the node's
# cluster-reachable IP so cube-lifecycle-manager (running on the control
# node) can push meta / state updates here. Token auth via
# $cube_admin_token below prevents outside abuse; operators may further
# tighten this with iptables / security groups.
CUBE_PROXY_ADMIN_LISTEN="${CUBE_PROXY_ADMIN_LISTEN:-${CUBE_SANDBOX_NODE_IP}}"
# Port the /admin/* server binds to. cube-proxy uses host networking, so this
# port must be free on the host; override when 8082 is already taken.
CUBE_PROXY_ADMIN_PORT="${CUBE_PROXY_ADMIN_PORT:-8082}"

# Address of cube-lifecycle-manager reachable from this cube-proxy replica.
# Consumed by the Lua $cube_sidecar_addr variable used by the
# /_sidecar_resume internal sub-location. In the single-control-node
# deployment CLM lives on the same node as cube-proxy (both use host
# networking), so the default points at the local node IP. Override when
# CLM is elsewhere on the intra-cluster network.
CUBE_LCM_HOST="${CUBE_LCM_HOST:-${CUBE_SANDBOX_NODE_IP}}"
CUBE_LCM_PORT="${CUBE_LCM_PORT:-8083}"
CUBE_SIDECAR_NGX_ADDR="${CUBE_SIDECAR_NGX_ADDR:-${CUBE_LCM_HOST}:${CUBE_LCM_PORT}}"

# Optional shared secret accepted by CubeProxy's /admin/* endpoints. When
# admin listens on the node IP (default), setting this to a non-empty
# value gates loopback-bypass abuse; leave empty for single-host dev.
CUBE_ADMIN_TOKEN="${CUBE_ADMIN_TOKEN:-}"

# CubeProxy Prometheus request metrics (opt-in).
CUBE_PROXY_METRICS_ENABLE="${CUBE_PROXY_METRICS_ENABLE:-0}"
CUBE_PROXY_METRICS_LISTEN="${CUBE_PROXY_METRICS_LISTEN:-127.0.0.1:18082}"
CUBE_PROXY_OTEL_ENDPOINT="${CUBE_PROXY_OTEL_ENDPOINT:-}"
CUBE_PROXY_OTEL_SERVICE_NAME="${CUBE_PROXY_OTEL_SERVICE_NAME:-cube-proxy}"
CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS="${CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS:-2000}"
CUBE_PROXY_OTEL_TIMEOUT_MS="${CUBE_PROXY_OTEL_TIMEOUT_MS:-2000}"

# ── CubeProxy service registration for cube-lifecycle-manager discovery ──
# Enabled by default now that CLM owns lifecycle coordination.
CUBE_PROXY_REGISTRY_ENABLE="${CUBE_PROXY_REGISTRY_ENABLE:-1}"
CUBE_PROXY_ID="${CUBE_PROXY_ID:-${CUBE_SANDBOX_NODE_IP}:${CUBE_PROXY_ADMIN_PORT}}"
CUBE_PROXY_ADMIN_URL="${CUBE_PROXY_ADMIN_URL:-http://${CUBE_SANDBOX_NODE_IP}:${CUBE_PROXY_ADMIN_PORT}}"
CUBE_PROXY_RESUME_URL="${CUBE_PROXY_RESUME_URL:-${CUBE_PROXY_ADMIN_URL}}"
CUBE_PROXY_NODE_IP="${CUBE_PROXY_NODE_IP:-${CUBE_SANDBOX_NODE_IP}}"
CUBE_PROXY_VERSION="${CUBE_PROXY_VERSION:-}"
CUBE_PROXY_HEARTBEAT_INTERVAL_MS="${CUBE_PROXY_HEARTBEAT_INTERVAL_MS:-5000}"
CUBE_PROXY_REGISTRY_REDIS_HOST="${CUBE_PROXY_REGISTRY_REDIS_HOST:-${CUBE_PROXY_REDIS_IP}}"
CUBE_PROXY_REGISTRY_REDIS_PORT="${CUBE_PROXY_REGISTRY_REDIS_PORT:-${CUBE_PROXY_REDIS_PORT}}"
CUBE_PROXY_REGISTRY_REDIS_PASSWORD="${CUBE_PROXY_REGISTRY_REDIS_PASSWORD:-${CUBE_PROXY_REDIS_PASSWORD}}"
# Prefer CUBE_EXTERNAL_REDIS_DB; keep legacy per-component knobs as fallback
# for hand-written / Terraform envs that still set them alone.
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
  -e "s/__CUBE_PROXY_HOST_IP__/$(escape_sed "${CUBE_SANDBOX_NODE_IP}" '/')/g" \
  -e "s#__CUBE_SIDECAR_NGX_ADDR__#$(escape_sed "${CUBE_SIDECAR_NGX_ADDR}" '#')#g" \
  -e "s#__CUBE_ADMIN_TOKEN__#$(escape_sed "${CUBE_ADMIN_TOKEN}" '#')#g"

NGINX_TEMPLATE="${PROXY_DIR}/nginx.conf.template"
NGINX_CONF="${PROXY_DIR}/nginx.conf"
ensure_file "${NGINX_TEMPLATE}"
render_template_atomic \
  "${NGINX_TEMPLATE}" \
  "${NGINX_CONF}" \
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
  -e "s#__CUBE_PROXY_RESUME_URL__#$(escape_sed "${CUBE_PROXY_RESUME_URL}" '#')#g" \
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

# Host networking: HTTP/HTTPS/gRPC/admin must be free. Name the specific
# override variable so a collision on 80 does not tell the operator to change
# CUBE_PROXY_ADMIN_PORT.
for entry in "${CUBE_PROXY_HTTP_PORT}:CUBE_PROXY_HTTP_PORT" \
             "${CUBE_PROXY_HTTPS_PORT}:CUBE_PROXY_HTTPS_PORT" \
             "${CUBE_PROXY_GRPC_PORT}:CUBE_PROXY_GRPC_PORT" \
             "${CUBE_PROXY_ADMIN_PORT}:CUBE_PROXY_ADMIN_PORT"; do
  port="${entry%%:*}"
  override_var="${entry##*:}"
  if command_output_contains_fixed_string "LISTEN" ss -lnt "( sport = :${port} )"; then
    die "port ${port} is already in use; cube-proxy uses host networking and requires it to be free. Set ${override_var} to a free port (or stop the occupying process) and retry."
  fi
done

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
