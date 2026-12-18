#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./lib/common.sh
source "${SCRIPT_DIR}/lib/common.sh"

ENV_FILE="${ONE_CLICK_ENV_FILE:-${SCRIPT_DIR}/.env}"
if [[ -f "${ENV_FILE}" ]]; then
  load_env_file "${ENV_FILE}"
fi

require_root

INSTALL_PREFIX="${CUBE_SANDBOX_INSTALL_ROOT}"
ensure_dir "${INSTALL_PREFIX}"

ROLE_FILE="${INSTALL_PREFIX}/.one-click.env"
if [[ -f "${ROLE_FILE}" ]]; then
  load_env_file "${ROLE_FILE}"
fi
ROLE="$(one_click_deploy_role)"

require_cmd systemctl
log "stopping systemd deployment (role=${ROLE})"
if [[ "${ROLE}" == "compute" ]]; then
  systemctl stop cube-sandbox-compute.target
else
  systemctl stop cube-sandbox-control.target
fi

# Stop optional observability systemd units if present on this node.
for _obs_unit in \
  cube-sandbox-otelcol.service \
  cube-sandbox-grafana.service \
  cube-sandbox-loki.service \
  cube-sandbox-elasticsearch.service \
  cube-sandbox-prometheus.service \
  cube-sandbox-alertmanager.service; do
  if systemctl is-active --quiet "${_obs_unit}" 2>/dev/null ||
     systemctl is-enabled "${_obs_unit}" >/dev/null 2>&1; then
    systemctl stop "${_obs_unit}" 2>/dev/null || true
  fi
done

# down.sh intentionally leaves /data/cubelet/s3.cfg, /data/cubelet/storage/s3 and
# /data/cubelet/rcow/wal_bdev.img in place: they are operator data, not service state.
