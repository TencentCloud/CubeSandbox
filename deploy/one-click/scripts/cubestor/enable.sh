#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
# Enable Cubestor on this node. Run the control node first.

set -euo pipefail
PREFIX="${CUBE_INSTALL_PREFIX:-/usr/local/services/cubetoolbox}"
ENV_FILE="${PREFIX}/.one-click.env"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

log() { printf '[cubestor-enable] %s\n' "$*"; }
die() { printf '[cubestor-enable] ERROR: %s\n' "$*" >&2; exit 1; }
warn() { printf '[cubestor-enable] WARNING: %s\n' "$*" >&2; }

[[ "$(id -u)" -eq 0 ]] || die "run as root"
[[ -f "${ENV_FILE}" ]] || die "missing ${ENV_FILE}"
set -a
# shellcheck disable=SC1090
source "${ENV_FILE}"
set +a

role="${ONE_CLICK_DEPLOY_ROLE:-control}"
frontend="${CUBE_CUBESTOR_FRONTEND:-nvme}"

local_dir="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
probe="${local_dir}"
while [[ ! -e "${probe}" ]]; do
  parent="$(dirname "${probe}")"
  [[ "${parent}" != "${probe}" ]] || break
  probe="${parent}"
done
fstype="$(findmnt -rn -T "${probe}" -o FSTYPE 2>/dev/null | head -1 || true)"
[[ "${fstype}" == "xfs" ]] || die "${probe} is '${fstype:-unknown}', not xfs. Cubestor's local layer must live on XFS."

# shellcheck source=../common/cubestor_quota.sh
source "${SCRIPT_DIR}/../common/cubestor_quota.sh"
# shellcheck source=../common/cubestor_env.sh
source "${SCRIPT_DIR}/../common/cubestor_env.sh"

cubestor_check_kernel_and_ports "${frontend}"

cubestor_derive_meta_defaults "${role}"
cubestor_derive_bucket_default "${role}"
[[ -n "${CUBE_CUBESTOR_META_URL:-}" ]] || die "CUBE_CUBESTOR_META_URL is empty and no control-plane address is available to derive it"
if cubestor_url_has_password "${CUBE_CUBESTOR_META_URL}" && [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
  die "do not set both CUBE_CUBESTOR_META_PASSWORD and a password in CUBE_CUBESTOR_META_URL"
fi
ONE_CLICK_ENABLE_CUBESTOR=1 cubestor_require_compute_meta_password "${role}"
if [[ "${role}" != "compute" && -z "${CUBE_CUBESTOR_BUCKET:-}" ]]; then
  die "CUBE_CUBESTOR_BUCKET is empty. Set it (and the access key) for external object storage, turn bundled MinIO on, or leave Cubestor disabled."
fi
quota_spec="${CUBE_CUBESTOR_LOCAL_QUOTA:-1024G}"
if quota_mib="$(cubestor_quota_parse_mib "${quota_spec}")"; then
  mountpoint="$(cubestor_quota_mountpoint "${probe}" 2>/dev/null || true)"
  if [[ -n "${mountpoint}" && "$(cubestor_quota_state "${mountpoint}")" != "on" ]]; then
    warn "local quota ${quota_spec} (${quota_mib}MiB) will not be enforced: ${mountpoint} is not mounted with prjquota. Cubestor still starts."
  fi
fi

upsert_env() {
  local key="$1" value="$2" tmp replaced=0 rendered
  local old_umask
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  value="${value//\$/\\$}"
  value="${value//\`/\\\`}"
  rendered="\"${value}\""
  old_umask="$(umask)"
  umask 077
  tmp="$(mktemp "${ENV_FILE}.XXXXXX")"
  umask "${old_umask}"
  chmod 600 "${tmp}"
  while IFS= read -r line || [[ -n "${line}" ]]; do
    if [[ "${line}" =~ ^[[:space:]]*(export[[:space:]]+)?${key}= ]]; then
      printf '%s=%s\n' "${key}" "${rendered}" >> "${tmp}"
      replaced=1
    else
      printf '%s\n' "${line}" >> "${tmp}"
    fi
  done < "${ENV_FILE}"
  if [[ "${replaced}" -eq 0 ]]; then
    printf '%s=%s\n' "${key}" "${rendered}" >> "${tmp}"
  fi
  mv -f "${tmp}" "${ENV_FILE}"
  chmod 600 "${ENV_FILE}"
}

upsert_env ONE_CLICK_ENABLE_CUBESTOR 1
upsert_env CUBE_CUBESTOR_META_URL "${CUBE_CUBESTOR_META_URL}"
if [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
  upsert_env CUBE_CUBESTOR_META_PASSWORD "${CUBE_CUBESTOR_META_PASSWORD}"
fi
# Fill install defaults the old env never stored.
apply_default() {
  local key="$1" value="$2"
  if [[ -z "${!key:-}" ]]; then
    printf -v "${key}" '%s' "${value}"
    upsert_env "${key}" "${value}"
    log "defaulted ${key}=${value}"
  fi
}
apply_default CUBE_CUBESTOR_LOCAL_QUOTA 1024G
apply_default CUBE_CUBESTOR_RECLAIM 2
apply_default CUBE_CUBESTOR_RECLAIM_LOW 10G
apply_default CUBE_CUBESTOR_RECLAIM_HIGH 100G
apply_default CUBE_CUBESTOR_RECLAIM_INTERVAL 60
if [[ -n "${CUBE_CUBESTOR_BUCKET:-}" ]]; then
  upsert_env CUBE_CUBESTOR_BUCKET "${CUBE_CUBESTOR_BUCKET}"
fi
log "saved ONE_CLICK_ENABLE_CUBESTOR=1 to ${ENV_FILE}"

if [[ "${role}" != "compute" ]]; then
  if [[ "${CUBE_SANDBOX_MINIO_ENABLED:-0}" == "1" ]]; then
    log "starting bundled MinIO"
    systemctl start cube-sandbox-minio.service
    ONE_CLICK_ENABLE_CUBESTOR=1 \
      ONE_CLICK_RUNTIME_ENV_FILE="${ENV_FILE}" \
      bash "${PREFIX}/scripts/systemd/minio-postcheck.sh"
  fi
  log "initializing the shared Cubestor volume"
  bash "${SCRIPT_DIR}/init.sh"
fi
log "mounting Cubestor and restarting Cubelet"
bash "${SCRIPT_DIR}/mount.sh"
log "Cubestor is enabled on this ${role} node"
if [[ "${CUBESTOR_META_PASSWORD_GENERATED:-0}" == "1" && "${role}" != "compute" ]]; then
  log "Generated a random Cubestor Redis password in ${ENV_FILE}. Copy it to each compute node before running enable.sh there:"
  log "  grep '^CUBE_CUBESTOR_META_PASSWORD=' ${ENV_FILE}"
fi
