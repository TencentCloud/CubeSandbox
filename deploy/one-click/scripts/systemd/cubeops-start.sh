#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./common.sh
source "${SCRIPT_DIR}/common.sh"

require_root
ensure_systemd_runtime_dirs

CUBE_OPS_BIN="${TOOLBOX_ROOT}/CubeOps/bin/cubeops"
CUBE_OPS_LOG_DIR="${CUBE_OPS_LOG_DIR:-/data/log/CubeOps}"

ensure_executable "${CUBE_OPS_BIN}"
mkdir -p "${CUBE_OPS_LOG_DIR}"

# Bind address — must be 0.0.0.0 in All-in-One mode so the WebUI nginx
# container can reach CubeOps via host.docker.internal:3010.
export CUBE_OPS_BIND="${CUBE_OPS_BIND:-0.0.0.0:3010}"
export CUBE_OPS_LOG_LEVEL="${CUBE_OPS_LOG_LEVEL:-info}"

# CubeMaster address (same host in All-in-One mode).
export CUBE_MASTER_ADDR="${CUBE_MASTER_ADDR:-http://127.0.0.1:8089}"

# JWT configuration. JWT_SECRET left unset → CubeOps auto-generates and
# persists it to t_system_setting on first boot (single-instance default).
export JWT_ACCESS_TTL="${JWT_ACCESS_TTL:-15m}"
export JWT_REFRESH_TTL="${JWT_REFRESH_TTL:-168h}"

# Warehouse unpack scratch. Distro /tmp is often tmpfs — keep it on disk.
CUBE_OPS_WAREHOUSE_WORK_DIR="${CUBE_OPS_WAREHOUSE_WORK_DIR:-/data/cubeops/tmp}"
mkdir -p "${CUBE_OPS_WAREHOUSE_WORK_DIR}"
export CUBE_OPS_WAREHOUSE_WORK_DIR
export TMPDIR="${TMPDIR:-${CUBE_OPS_WAREHOUSE_WORK_DIR}}"

# Derive CubeOps S3 connection from CUBE_S3_* when unset. Bucket stays
# cube-ops — never copy CUBE_S3_BUCKET (that is cube-volumes).
if [[ -z "${CUBE_OPS_S3_ENDPOINT:-}" && -n "${CUBE_S3_ENDPOINT:-}" ]]; then
  export CUBE_OPS_S3_ENDPOINT="${CUBE_S3_ENDPOINT}"
fi
if [[ -z "${CUBE_OPS_S3_NODE_ENDPOINT:-}" && -n "${CUBE_OPS_S3_ENDPOINT:-}" ]]; then
  export CUBE_OPS_S3_NODE_ENDPOINT="${CUBE_OPS_S3_ENDPOINT}"
fi
if [[ -z "${CUBE_OPS_S3_ACCESS_KEY_ID:-}" && -n "${CUBE_S3_ACCESS_KEY_ID:-}" ]]; then
  export CUBE_OPS_S3_ACCESS_KEY_ID="${CUBE_S3_ACCESS_KEY_ID}"
fi
if [[ -z "${CUBE_OPS_S3_SECRET_ACCESS_KEY:-}" && -n "${CUBE_S3_SECRET_ACCESS_KEY:-}" ]]; then
  export CUBE_OPS_S3_SECRET_ACCESS_KEY="${CUBE_S3_SECRET_ACCESS_KEY}"
fi
export CUBE_OPS_S3_BUCKET="${CUBE_OPS_S3_BUCKET:-cube-ops}"
if [[ -z "${CUBE_OPS_S3_REGION:-}" && -n "${CUBE_S3_REGION:-}" ]]; then
  export CUBE_OPS_S3_REGION="${CUBE_S3_REGION}"
fi
if [[ -z "$(normalize_s3_addressing_style "${CUBE_OPS_S3_ADDRESSING_STYLE:-}")" && -n "${CUBE_S3_ADDRESSING_STYLE:-}" ]]; then
  export CUBE_OPS_S3_ADDRESSING_STYLE="${CUBE_S3_ADDRESSING_STYLE}"
fi
if [[ -z "${CUBE_OPS_S3_PATH_STYLE:-}" && -n "${CUBE_S3_S3FS_EXTRA_OPTS:-}" ]]; then
  if [[ "${CUBE_S3_S3FS_EXTRA_OPTS}" == *use_path_request_style* ]]; then
    export CUBE_OPS_S3_PATH_STYLE=true
  fi
fi
s3_backend="$(normalize_s3_addressing_style "${CUBE_OPS_STORE_BACKEND:-}")"
if [[ "${s3_backend:-s3}" == "s3" ]]; then
  s3_style="$(normalize_s3_addressing_style "${CUBE_OPS_S3_ADDRESSING_STYLE:-}")"
  case "$(normalize_s3_addressing_style "${CUBE_OPS_S3_PATH_STYLE:-}"):${s3_style}" in
    true:auto|true:virtual|1:auto|1:virtual|yes:auto|yes:virtual|on:auto|on:virtual)
      log "WARNING: CUBE_OPS_S3_ADDRESSING_STYLE=${s3_style} overrides CUBE_OPS_S3_PATH_STYLE"
      ;;
  esac
fi
# Optional warehouse knobs from .one-click.env (defaults live in CubeOps):
#   CUBE_OPS_WAREHOUSE_UPLOAD_TIMEOUT
#   CUBE_OPS_WAREHOUSE_FETCH_TIMEOUT
#   CUBE_OPS_WAREHOUSE_GITHUB_REPOS / CUBE_OPS_WAREHOUSE_CNB_REPOS
#   CUBE_OPS_WAREHOUSE_GITHUB_TOKEN / CUBE_OPS_WAREHOUSE_CNB_TOKEN

if [[ -n "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO:-}" ]]; then
  export CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO
fi
for _gep_var in \
  CUBE_OPS_GLOBAL_EGRESS_ENABLED \
  CUBE_OPS_GLOBAL_EGRESS_DENY_OUT \
  CUBE_OPS_GLOBAL_EGRESS_ALLOW_OUT \
  CUBE_OPS_GLOBAL_EGRESS_AUTO_ALLOW_DEFAULT_DNS \
  CUBE_OPS_GLOBAL_EGRESS_AUTO_DENY_NODE_LOCAL; do
  if [[ -n "${!_gep_var:-}" ]]; then
    export "${_gep_var}"
  fi
done

# Shared MySQL (same instance as CubeMaster, database cube_mvp).
if [[ -n "${DATABASE_URL:-}" ]]; then
  export DATABASE_URL
else
  # No URL: hand CubeOps the split fields. It maps them straight onto its
  # DB config with no URL round-trip, so URL-reserved characters in the
  # password survive intact. Defaults match the bundled one-click MySQL.
  export CUBE_SANDBOX_MYSQL_HOST="${CUBE_SANDBOX_MYSQL_HOST:-127.0.0.1}"
  export CUBE_SANDBOX_MYSQL_PORT="${CUBE_SANDBOX_MYSQL_PORT:-3306}"
  export CUBE_SANDBOX_MYSQL_USER="${CUBE_SANDBOX_MYSQL_USER:-cube}"
  export CUBE_SANDBOX_MYSQL_PASSWORD="${CUBE_SANDBOX_MYSQL_PASSWORD:-cube_pass}"
  export CUBE_SANDBOX_MYSQL_DB="${CUBE_SANDBOX_MYSQL_DB:-cube_mvp}"
fi

# Skip migration fingerprint check (dev environment compat).
if [[ -n "${CUBEMASTER_MIGRATION_SKIP_FINGERPRINT_CHECK:-}" ]]; then
  export CUBEMASTER_MIGRATION_SKIP_FINGERPRINT_CHECK
fi

# Redis (optional). CubeProxy uses the same derivation (CUBE_EXTERNAL → CUBE_SANDBOX).
# CubeOps splits host/port/password (no REDIS_URL) and assembles the connection internally.
# A preserved REDIS_URL has higher priority inside CubeOps and would bypass
# REDIS_DB, so managed one-click starts must remove it.
if [[ -n "${REDIS_URL:-}" ]]; then
  log "ignoring REDIS_URL; CubeOps now derives its Redis endpoint from CUBE_EXTERNAL_REDIS_*"
fi
unset REDIS_URL
export REDIS_HOST="${CUBE_EXTERNAL_REDIS_HOST:-${CUBE_SANDBOX_REDIS_HOST:-127.0.0.1}}"
export REDIS_PORT="${CUBE_EXTERNAL_REDIS_PORT:-${CUBE_SANDBOX_REDIS_PORT:-6379}}"
export REDIS_PASSWORD="${CUBE_EXTERNAL_REDIS_PASSWORD:-${CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123}}"
export REDIS_CLUSTER_NODES="${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}"
export REDIS_MASTER_NAME="${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}"
export REDIS_SENTINEL_NODES="${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}"
export REDIS_SENTINEL_PASSWORD="${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD:-}"
# Prefer CUBE_EXTERNAL_REDIS_DB; keep legacy REDIS_DB as fallback. Must match
# CubeMaster conf.yaml db_no (patched from the same env at install).
export REDIS_DB
REDIS_DB="$(normalize_redis_db "${CUBE_EXTERNAL_REDIS_DB:-${REDIS_DB:-0}}" "CUBE_EXTERNAL_REDIS_DB/REDIS_DB")"

exec "${CUBE_OPS_BIN}"
