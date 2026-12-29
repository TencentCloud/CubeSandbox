#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Launch the cube-egress container in foreground (Type=simple unit).
#
# Network model is host (mandatory): nginx.conf binds explicitly to
# the cube-dev gateway IP with IP_TRANSPARENT, which only works in the
# host network namespace where the cube-dev iface lives.
#
# CA + audit dir come from cube-egress-prepare.sh (run as a oneshot
# ExecStartPre or independently by the operator).
# iptables and policy routing come from cube-sandbox-cube-egress-net.service.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./common.sh
source "${SCRIPT_DIR}/common.sh"

require_root
require_cmd docker

# Image resolution priority:
#   1. CUBE_SANDBOX_CUBE_EGRESS_IMAGE (explicit operator override)
#   2. MIRROR=cn  → cn.tencentcloudcr.com (China-region pull-through)
#   3. default    → int.tencentcloudcr.com (overseas/international)
#
# Production-pushed by CubeEgress/Makefile's `make push` to BOTH repos
# under the :v0.9.1 tag, so either default resolves to the same digest
# the operator most recently published.
CUBE_EGRESS_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-egress:v0.9.1"
CUBE_EGRESS_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cube-egress:v0.9.1"
if [[ -n "${CUBE_SANDBOX_CUBE_EGRESS_IMAGE:-}" ]]; then
  CUBE_EGRESS_IMAGE="${CUBE_SANDBOX_CUBE_EGRESS_IMAGE}"
elif [[ "${MIRROR:-}" == "cn" ]]; then
  CUBE_EGRESS_IMAGE="${CUBE_EGRESS_IMAGE_CN_DEFAULT}"
else
  CUBE_EGRESS_IMAGE="${CUBE_EGRESS_IMAGE_INT_DEFAULT}"
fi
CUBE_EGRESS_CONTAINER="${CUBE_SANDBOX_CUBE_EGRESS_CONTAINER:-cube-egress}"
CA_DIR="${CUBE_EGRESS_CA_DIR:-/etc/cube/ca}"
AUDIT_DIR="${CUBE_EGRESS_AUDIT_DIR:-/data/log/cube-egress}"

# Bootstrap URL: where lua/bootstrap.lua reaches for an initial policy
# dump on worker startup. Cubelet serves the embedded network runtime dump
# endpoint on its HTTP listener; --network=host means this URL is reachable
# from inside the container without any port forwarding.
BOOTSTRAP_URL="${CUBE_EGRESS_BOOTSTRAP_URL:-http://127.0.0.1:9998/v1/policies/dump}"
SANDBOX_NETWORK_CIDR="${CUBE_SANDBOX_NETWORK_CIDR:-192.168.0.0/18}"
# Loopback admin API (policy push from Cubelet). Must stay in sync with
# Cubelet config.toml cube_egress_admin_url (patched at install time).
ADMIN_PORT="${CUBE_EGRESS_ADMIN_PORT:-9091}"
case "${ADMIN_PORT}" in
  *[!0-9]*|"")
    die "invalid CUBE_EGRESS_ADMIN_PORT: ${ADMIN_PORT}"
    ;;
esac

ensure_dir "${CA_DIR}"
ensure_dir "${AUDIT_DIR}"
ensure_file "${CA_DIR}/cube-root-ca.crt"
ensure_file "${CA_DIR}/cube-root-ca.key"
ensure_file "${CA_DIR}/placeholder.crt"
ensure_file "${CA_DIR}/placeholder.key"

# Cubelet pins ingress_sessions after CubeVS attach, and also publishes
# the same map under /sys/fs/bpf/cube-egress. Wait for that export pin
# so the container is not started into a guaranteed open() failure.
# Timeout matches CubeEgress start.sh; a missing pin after 60s is fatal.
wait_for_ingress_sessions() {
  local pin="${CUBE_EGRESS_INGRESS_PIN:-/sys/fs/bpf/cube-egress/ingress_sessions}"
  local timeout_s="${CUBE_EGRESS_INGRESS_WAIT_SECONDS:-60}"
  local waited_ms=0
  local timeout_ms

  case "${timeout_s}" in
    *[!0-9]*|"")
      die "invalid CUBE_EGRESS_INGRESS_WAIT_SECONDS: ${timeout_s}"
      ;;
  esac
  timeout_ms=$((10#${timeout_s} * 1000))

  while [[ ! -e "${pin}" ]]; do
    if (( waited_ms >= timeout_ms )); then
      die "ingress_sessions pin missing after ${timeout_s}s: ${pin}"
    fi
    if (( waited_ms == 0 )); then
      log "waiting for ingress_sessions pin: ${pin}"
    fi
    sleep 0.2
    waited_ms=$((waited_ms + 200))
  done
  log "ingress_sessions pin ready: ${pin}"
}
wait_for_ingress_sessions

# Prefer an exact local image reference. This supports preloaded/offline images
# and avoids unnecessary registry access for CUBE_SANDBOX_CUBE_EGRESS_IMAGE.
if docker_image_exists "${CUBE_EGRESS_IMAGE}"; then
  log "using local image ${CUBE_EGRESS_IMAGE}"
else
  log "local image not found; pulling ${CUBE_EGRESS_IMAGE}"
  docker pull "${CUBE_EGRESS_IMAGE}" >/dev/null || \
    die "pull failed for ${CUBE_EGRESS_IMAGE} and no local copy is cached; check registry reachability and credentials (or set MIRROR=cn for the China-region registry)"
fi

docker_rm_if_exists "${CUBE_EGRESS_CONTAINER}"

# tmpfs for /var/run/openresty: nginx master mkdir's its temp dirs
# there at startup with CAP_CHOWN; image-time ownership is irrelevant.
# Capability set is a tight subset:
#   SYS_ADMIN          bpf() lookup of ingress_sessions; workers stay root
#   NET_ADMIN          IP_TRANSPARENT setsockopt
#   NET_RAW            raw sockets (TPROXY listener path)
#   NET_BIND_SERVICE   bind <1024 not actually needed but harmless;
#                      kept to match the operator-pasted command
#   CHOWN/SETUID/SETGID  startup chown and nginx master setup
#   DAC_READ_SEARCH    read CA key under root:8049 mode 0640 from
#                      uid 0 (DAC_OVERRIDE would be simpler but
#                      DAC_READ_SEARCH is the principled minimum)
# RuntimeDefault allows bpf() when the container has CAP_SYS_ADMIN.
# Pins stay 0600; workers stay root so lookup still works on kernels
# that disable unprivileged bpf. Master installs a seccomp filter that
# allows only lookup+obj_get; workers tighten that to lookup only.
# The container mounts only /sys/fs/bpf/cube-egress, which holds the
# second pin of ingress_sessions.
docker create \
  --name "${CUBE_EGRESS_CONTAINER}" \
  --network=host \
  --tmpfs /var/run/openresty:rw,nosuid,nodev,size=64m \
  -v "${CA_DIR}:/etc/cube/ca:ro" \
  -v "${AUDIT_DIR}:/data/log/cube-egress" \
  -v /sys/fs/bpf/cube-egress:/sys/fs/bpf:ro \
  --security-opt no-new-privileges:true \
  --cap-drop=ALL \
  --cap-add=SYS_ADMIN \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --cap-add=NET_BIND_SERVICE \
  --cap-add=CHOWN \
  --cap-add=SETUID \
  --cap-add=SETGID \
  --cap-add=DAC_READ_SEARCH \
  -e "CUBE_EGRESS_BOOTSTRAP_URL=${BOOTSTRAP_URL}" \
  -e "CUBE_SANDBOX_NETWORK_CIDR=${SANDBOX_NETWORK_CIDR}" \
  -e "CUBE_EGRESS_ADMIN_PORT=${ADMIN_PORT}" \
  "${CUBE_EGRESS_IMAGE}" >/dev/null

# `docker start -a` keeps the foreground attached to the container
# stdout/stderr; systemd captures it as the unit's journal.
exec docker start -a "${CUBE_EGRESS_CONTAINER}"
