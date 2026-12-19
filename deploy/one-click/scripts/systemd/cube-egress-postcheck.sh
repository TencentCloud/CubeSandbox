#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Wait for HTTP and stream policy bootstrap, not just a live nginx process.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./common.sh
source "${SCRIPT_DIR}/common.sh"

CUBE_EGRESS_CONTAINER="${CUBE_SANDBOX_CUBE_EGRESS_CONTAINER:-cube-egress}"
wait_for_container_health "${CUBE_EGRESS_CONTAINER}" 40 2 \
  || die "cube-egress container not running"

# Admin API on loopback (always reachable in --network=host mode).
ADMIN_PORT="${CUBE_EGRESS_ADMIN_PORT:-9091}"
wait_for_tcp_port "${ADMIN_PORT}" 30 2 \
  || die "cube-egress admin listener (:${ADMIN_PORT}) not bound"

# Retain the existing URL override for operators with custom checks.
ADMIN_READY_URL="${CUBE_EGRESS_ADMIN_HEALTH_URL:-http://127.0.0.1:${ADMIN_PORT}/admin/v1/ready}"
wait_for_http "${ADMIN_READY_URL}" 30 2 "--max-time 5" \
  || die "cube-egress not ready (${ADMIN_READY_URL})"

log "cube-egress ready: admin=${ADMIN_READY_URL}"
