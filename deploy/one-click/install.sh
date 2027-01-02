#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./lib/common.sh
source "${SCRIPT_DIR}/lib/common.sh"
# shellcheck source=./scripts/common/cubestor_quota.sh
source "${SCRIPT_DIR}/scripts/common/cubestor_quota.sh"
# shellcheck source=./scripts/common/cubestor_env.sh
source "${SCRIPT_DIR}/scripts/common/cubestor_env.sh"

# Install mode and upgrade-related flags (M3-1/M3-2/M3-3).
#   --mode=install   full reinstall (reset config)
#   --mode=upgrade   config-preserving upgrade (requires an existing install)
#   --mode=auto      upgrade when an existing install is detected, else install
# When --mode is omitted and an existing install is detected, the installer
# defaults to a config-preserving upgrade (TTY prompt [Y/n]; non-interactive
# proceeds with upgrade). Use --mode=install to reinstall.
ONE_CLICK_MODE="${ONE_CLICK_MODE:-}"
ONE_CLICK_ASSUME_YES="${ONE_CLICK_ASSUME_YES:-0}"
ONE_CLICK_ALLOW_DOWNGRADE="${ONE_CLICK_ALLOW_DOWNGRADE:-0}"
ONE_CLICK_ALLOW_ROLE_CHANGE="${ONE_CLICK_ALLOW_ROLE_CHANGE:-0}"

# Parse CLI flags into CLI_* globals (supports both `--flag=value` and
# `--flag value`). The values are applied to the canonical variables here AND
# re-applied after the .env file is sourced below, establishing the precedence:
#   CLI flags > .env file > process environment > built-in defaults.
one_click_parse_args "$@"

apply_cli_overrides() {
  [[ -n "${CLI_MODE}" ]] && ONE_CLICK_MODE="${CLI_MODE}"
  [[ -n "${CLI_ASSUME_YES}" ]] && ONE_CLICK_ASSUME_YES="${CLI_ASSUME_YES}"
  [[ -n "${CLI_ALLOW_DOWNGRADE}" ]] && ONE_CLICK_ALLOW_DOWNGRADE="${CLI_ALLOW_DOWNGRADE}"
  [[ -n "${CLI_ALLOW_ROLE_CHANGE}" ]] && ONE_CLICK_ALLOW_ROLE_CHANGE="${CLI_ALLOW_ROLE_CHANGE}"
  [[ -n "${CLI_NODE_IP}" ]] && export CUBE_SANDBOX_NODE_IP="${CLI_NODE_IP}"
  return 0
}
apply_cli_overrides

case "${ONE_CLICK_MODE}" in
  ""|install|upgrade|auto) ;;
  *) die "unsupported --mode: ${ONE_CLICK_MODE} (expected install|upgrade|auto)" ;;
esac

# --- CubeS3lvol removal gate (v1.0.0) ---------------------------------------
# The backend was removed. A live service, target process, or leftover NVMe
# initiator must be stopped by the operator: this installer never stops or
# signals a data plane. On-disk state and database rows are residue the
# operator confirms before the dead program tree is removed.

# Live-state snapshot shared by the gate, the pre-removal guard and the
# instruction printer, so all three see the same sample.
CUBES3LVOL_UNIT_STATE=""
CUBES3LVOL_PIDS=()
CUBES3LVOL_NQNS=()

# cubes3lvol_cold_files_matter reports whether the retained cold files
# (s3.cfg, WAL image, storage/s3) should block this upgrade. They only mark the
# upgrade that crosses the removal boundary; once the installed release is
# already v1.0.0 or newer there is nothing left to remove. Releases ship
# VERSION.txt values like v1.0.0-amd64, which the semver helpers normalize.
# Unknown/unparseable versions stay conservative and block.
cubes3lvol_cold_files_matter() {
  local installed_version="$1"
  [[ -n "${installed_version}" ]] || return 0
  _version_split_semver "${installed_version}" >/dev/null 2>&1 || return 0
  version_lt "${installed_version}" "1.0.0"
}

cubes3lvol_db_residue_counts() {
  # Only the control plane owns the CubeS3lvol rows. The bundled MySQL
  # container is the common case; an external database cannot be queried
  # without its client tooling, so say so instead of silently passing.
  if [[ "${CUBE_DATABASE_DRIVER:-mysql}" == "postgres" ]] || [[ -n "${CUBE_EXTERNAL_MYSQL_HOST:-}" ]] || [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST:-}" ]]; then
    log "WARNING: cannot preflight CubeS3lvol rows in the external database; CubeMaster runs the same check at startup and requires CUBE_CONFIRM_S3LVOL_REMOVAL=1 if backend='s3' rows still exist"
    return 0
  fi
  local container="${CUBE_SANDBOX_MYSQL_CONTAINER:-cube-sandbox-mysql}"
  command -v docker >/dev/null 2>&1 || return 0
  docker inspect "${container}" >/dev/null 2>&1 || return 0
  local db="${CUBE_SANDBOX_MYSQL_DB:-cube_mvp}"
  local user="${CUBE_SANDBOX_MYSQL_USER:-cube}"
  local pass="${CUBE_SANDBOX_MYSQL_PASSWORD:-cube_pass}"
  local q="SELECT \
(SELECT COUNT(*) FROM t_cube_template_definition WHERE storage_backend IN ('s3','S3') AND deleted_at IS NULL AND status NOT IN ('DELETED','DELETING')), \
(SELECT COUNT(*) FROM t_cube_snapshot WHERE backend IN ('s3','S3') AND deleted_at IS NULL AND status NOT IN ('DELETED','DELETING')), \
(SELECT COUNT(*) FROM t_cube_pause_snapshot WHERE backend IN ('s3','S3')), \
(SELECT COUNT(*) FROM t_cube_sandbox_spec WHERE backend IN ('s3','S3') AND deleted_at IS NULL);"
  # A missing container is a fresh install (no rows to check). A container that
  # exists but cannot be queried must fail the preflight instead of passing: the
  # caller turns a non-zero return into a warning, and CubeMaster repeats the
  # check at startup. MYSQL_PWD goes through a file so it never appears in argv.
  docker exec --env-file <(printf 'MYSQL_PWD=%s\n' "${pass}") "${container}" \
    mysql -u"${user}" -N -B "${db}" -e "${q}" 2>/dev/null
}

# cubes3lvol_unit_active_state prints the unit state: "absent" when systemd
# does not know the unit, "unknown" when the query fails, otherwise the
# ActiveState. is-active alone misses activating/auto-restart units.
cubes3lvol_unit_active_state() {
  local load_state active_state
  load_state="$(systemctl show -p LoadState --value cube-sandbox-s3lvol.service 2>/dev/null)" || {
    printf 'unknown\n'
    return 0
  }
  [[ -n "${load_state}" ]] || {
    printf 'unknown\n'
    return 0
  }
  if [[ "${load_state}" == "not-found" ]]; then
    printf 'absent\n'
    return 0
  fi
  active_state="$(systemctl show -p ActiveState --value cube-sandbox-s3lvol.service 2>/dev/null)" || {
    printf 'unknown\n'
    return 0
  }
  [[ -n "${active_state}" ]] || {
    printf 'unknown\n'
    return 0
  }
  printf '%s\n' "${active_state}"
  return 0
}

# cubes3lvol_target_pids prints the pids of s3lvol_tgt processes that belong
# to this install. It is detection only: the installer never signals them.
# A process belongs here when its executable is under the install prefix or
# its command line names this host's RPC socket.
cubes3lvol_target_pids() {
  local proc_root="${1:-/proc}"
  local sock="${RCOW_RPC_SOCK:-/var/run/s3lvol.sock}"
  local install_root prefix d pid raw exe state uid
  install_root="$(readlink -f "${INSTALL_PREFIX}" 2>/dev/null || printf '%s' "${INSTALL_PREFIX}")"
  prefix="${install_root}/CubeS3lvol"
  for d in "${proc_root}"/[0-9]*; do
    [[ -d "${d}" ]] || continue
    pid="${d##*/}"
    raw="$(readlink "${d}/exe" 2>/dev/null)" || continue
    raw="${raw% (deleted)}"
    [[ "${raw##*/}" == "s3lvol_tgt" ]] || continue
    # Zombies hold no resources and would pin the Fail-Closed guard forever.
    state="$(awk -F'[\t ]+' '/^State:/ { print $2; exit }' "${d}/status" 2>/dev/null || true)"
    [[ "${state}" == "Z" || "${state}" == "X" ]] && continue
    # The managed target runs as root; an unprivileged same-name process is
    # not ours and must not block every upgrade on the host.
    uid="$(awk -F'[\t ]+' '/^Uid:/ { print $2; exit }' "${d}/status" 2>/dev/null || true)"
    [[ "${uid}" == "0" ]] || continue
    exe="$(readlink -f "${raw}" 2>/dev/null || printf '%s' "${raw}")"
    if [[ "${exe}" == "${prefix}/"* || "${exe}" == "${prefix}-"*/* ]] ||
       grep -qxF -- "${sock}" < <(tr '\0' '\n' <"${d}/cmdline" 2>/dev/null); then
      printf '%s\n' "${pid}"
    fi
  done
  return 0
}

# cubes3lvol_rcow_nvme_nqns prints leftover rcow NVMe initiator NQNs. It is
# detection only: the installer does not disconnect anything either.
cubes3lvol_rcow_nvme_nqns() {
  local sysfs_root="${1:-/sys/class/nvme}"
  local nqn_prefix="${RCOW_NQN_PREFIX:-nqn.2026-08.io.spdk:rcow-}"
  local f nqn
  for f in "${sysfs_root}"/nvme*/subsysnqn; do
    [[ -r "${f}" ]] || continue
    nqn="$(tr -d '\r\n' <"${f}" 2>/dev/null || true)"
    if [[ "${nqn}" == "${nqn_prefix}"* ]]; then
      printf '%s\n' "${nqn}"
    fi
  done | sort -u || true
  return 0
}

# cubes3lvol_collect_live samples the live state once. Callers that print
# instructions must use this snapshot, not rescan.
cubes3lvol_collect_live() {
  local proc_root="${1:-/proc}"
  local sysfs_root="${2:-/sys/class/nvme}"
  CUBES3LVOL_UNIT_STATE="$(cubes3lvol_unit_active_state)"
  CUBES3LVOL_PIDS=()
  mapfile -t CUBES3LVOL_PIDS < <(cubes3lvol_target_pids "${proc_root}")
  CUBES3LVOL_NQNS=()
  mapfile -t CUBES3LVOL_NQNS < <(cubes3lvol_rcow_nvme_nqns "${sysfs_root}")
  return 0
}

# cubes3lvol_live_blockers prints one line per live condition from the
# snapshot. It must be called after cubes3lvol_collect_live.
cubes3lvol_live_blockers() {
  case "${CUBES3LVOL_UNIT_STATE}" in
    ""|unknown)
      printf 'service: cannot determine cube-sandbox-s3lvol.service state\n'
      ;;
    absent|inactive|failed) ;;
    *)
      printf 'service: cube-sandbox-s3lvol.service is %s\n' "${CUBES3LVOL_UNIT_STATE}"
      ;;
  esac
  if [[ "${#CUBES3LVOL_PIDS[@]}" -gt 0 ]]; then
    printf 'process: s3lvol_tgt is running (pid: %s)\n' "${CUBES3LVOL_PIDS[*]}"
  fi
  if [[ "${#CUBES3LVOL_NQNS[@]}" -gt 0 ]]; then
    printf 'nvme: leftover rcow controllers (%s)\n' "${CUBES3LVOL_NQNS[*]}"
  fi
  return 0
}

# cubes3lvol_die_if_live is the single refusal path for the gate and the
# pre-removal guard.
cubes3lvol_die_if_live() {
  local context="$1"
  local -a blockers=()
  local entry
  mapfile -t blockers < <(cubes3lvol_live_blockers)
  [[ "${#blockers[@]}" -gt 0 ]] || return 0
  log "${context}:"
  for entry in "${blockers[@]}"; do
    log "  - ${entry}"
  done
  cubes3lvol_stop_instructions
  die "stop the old CubeS3lvol data plane and re-run this installer"
}

# cubes3lvol_stop_instructions prints the operator's checklist from the
# collected snapshot. The installer deliberately does not run any of it.
cubes3lvol_stop_instructions() {
  local -a pids=("${CUBES3LVOL_PIDS[@]}")
  local -a nqns=("${CUBES3LVOL_NQNS[@]}")
  local nqn port pattern
  port="${RCOW_LISTEN_PORT:-4420}"
  pattern='(^|/)s3lvol_tgt([[:space:]]|$)'
  {
    printf 'The installer does not stop, kill, or disconnect the old CubeS3lvol data plane.\n'
    printf 'Stop it yourself, then re-run this installer.\n\n'
    if [[ "${CUBES3LVOL_UNIT_STATE}" != "absent" ]]; then
      printf '  sudo systemctl stop cube-sandbox-s3lvol.service\n'
    fi
    printf '  # Stop the unit first: under an active supervisor systemd restarts\n'
    printf '  # the target after 3s. If the old tree remains:\n'
    if [[ -x "${INSTALL_PREFIX}/CubeS3lvol/scripts/rcow_stop.sh" ]]; then
      printf '  sudo %q\n' "${INSTALL_PREFIX}/CubeS3lvol/scripts/rcow_stop.sh"
    fi
    if [[ "${#nqns[@]}" -gt 0 ]]; then
      printf '  # leftover rcow NVMe controllers:\n'
      for nqn in "${nqns[@]}"; do
        printf '  sudo nvme disconnect -n %q\n' "${nqn}"
      done
    fi
    if [[ "${#pids[@]}" -gt 0 ]]; then
      printf '  # target pid(s) detected at check time: %s\n' "${pids[*]}"
      printf '  sudo kill -TERM %s; sleep 5; sudo kill -KILL %s\n' "${pids[*]}" "${pids[*]}"
    fi
    printf '\n'
    printf '  pgrep -af %q          # must print nothing; -f is required because\n' "${pattern}"
    printf '                        # SPDK renames the target main thread\n'
    printf '  nvme list-subsys | grep rcow- || true\n'
    printf '  ss -tlnp | grep %q                  # no listener on the old port\n' "${port}"
  } >&2
  return 0
}

remove_obsolete_cubes3lvol_artifacts() {
  # Never unlink a running target's program tree: it would keep the deleted
  # inode, lose its unit and stop scripts, and keep its listen port.
  local proc_root="${1:-/proc}"
  local sysfs_root="${2:-/sys/class/nvme}"
  cubes3lvol_collect_live "${proc_root}" "${sysfs_root}"
  cubes3lvol_die_if_live "refusing to remove CubeS3lvol artifacts while the old data plane is present"
  # The gate owns the refusal; an inactive unit is only disabled before removal.
  systemctl disable cube-sandbox-s3lvol.service >/dev/null 2>&1 || true
  # The component is gone; stale program trees, an inactive unit and its
  # logrotate policy are not user data.
  rm -rf "${INSTALL_PREFIX}/CubeS3lvol" "${INSTALL_PREFIX}"/CubeS3lvol-*
  # Interrupted installs leave staged trees and switch symlinks behind.
  rm -rf "${INSTALL_PREFIX}"/.CubeS3lvol.stage.*
  rm -f "${INSTALL_PREFIX}"/.CubeS3lvol.new.* "${INSTALL_PREFIX}"/.CubeS3lvol.rollback.*
  rm -f "${INSTALL_PREFIX}/.s3lvol-lifecycle.lock"
  rm -f /etc/systemd/system/cube-sandbox-s3lvol.service
  rm -f /etc/systemd/system/*.target.wants/cube-sandbox-s3lvol.service
  rm -f /etc/cube-sandbox/logrotate.d/s3lvol
  systemctl daemon-reload >/dev/null 2>&1 || true
  systemctl reset-failed cube-sandbox-s3lvol.service >/dev/null 2>&1 || true
  log "removed the retired cube-sandbox-s3lvol.service and its logrotate policy"
  log "kept local WAL, /data/cubelet/s3.cfg and /data/cubelet/storage/s3 for manual cleanup"
}

check_cubes3lvol_removal_gate() {
  local -a residue=()
  cubes3lvol_collect_live "${1:-/proc}" "${2:-/sys/class/nvme}"
  cubes3lvol_die_if_live "CubeS3lvol (backend=s3) was removed in v1.0.0; the old data plane must be stopped before upgrading"

  # Enabled alone starts nothing; removal disables and deletes the unit.
  if [[ "${CUBES3LVOL_UNIT_STATE}" == "inactive" || "${CUBES3LVOL_UNIT_STATE}" == "failed" ]] &&
     systemctl is-enabled --quiet cube-sandbox-s3lvol.service 2>/dev/null; then
    log "CubeS3lvol: cube-sandbox-s3lvol.service is enabled but not running; it will be disabled and removed"
  fi

  # An explicit ONE_CLICK_ENABLE_S3LVOL=1 from this run was rejected before the
  # gate; reaching this point with 1 means the upgrade merge restored it from
  # .one-click.env, so it is residue to confirm and scrub.
  if [[ "${ONE_CLICK_ENABLE_S3LVOL:-0}" == "1" ]]; then
    residue+=("env: ONE_CLICK_ENABLE_S3LVOL=1 persisted in .one-click.env")
  fi
  # Cold files are kept after a confirmed upgrade; see
  # cubes3lvol_cold_files_matter for why they only gate the boundary upgrade.
  if cubes3lvol_cold_files_matter "$(read_version_field "${INSTALL_PREFIX}/VERSION.txt" release_version)"; then
    [[ -f /data/cubelet/s3.cfg ]] && residue+=("file: /data/cubelet/s3.cfg")
    [[ -f /data/cubelet/rcow/wal_bdev.img ]] && residue+=("disk: /data/cubelet/rcow/wal_bdev.img")
    [[ -d /data/cubelet/storage/s3 ]] && residue+=("dir: /data/cubelet/storage/s3")
  fi
  if [[ -f "${INSTALL_PREFIX}/Cubelet/config/config.toml" ]] &&
     awk '
       /^[[:space:]]*\[.*cow\.s3.*\][[:space:]]*$/ { in_s3 = 1; next }
       in_s3 && /^[[:space:]]*\[/ { in_s3 = 0 }
       in_s3 && /^[[:space:]]*enable[[:space:]]*=[[:space:]]*true/ { found = 1 }
       END { exit !found }
     ' "${INSTALL_PREFIX}/Cubelet/config/config.toml"; then
    residue+=("config: [cow.s3] enable = true in Cubelet config.toml")
  fi
  local counts=""
  if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
    if ! counts="$(cubes3lvol_db_residue_counts)"; then
      log "WARNING: cannot query the database for backend='s3' rows; CubeMaster runs the same check at startup and requires CUBE_CONFIRM_S3LVOL_REMOVAL=1 if such rows exist"
      counts=""
    fi
  fi
  if [[ -n "${counts}" ]]; then
    local tmpl snap pause spec
    IFS=$'\t' read -r tmpl snap pause spec <<<"${counts}"
    [[ "${tmpl:-0}" != "0" ]] && residue+=("db: t_cube_template_definition storage_backend='s3': ${tmpl}")
    [[ "${snap:-0}" != "0" ]] && residue+=("db: t_cube_snapshot backend='s3': ${snap}")
    [[ "${pause:-0}" != "0" ]] && residue+=("db: t_cube_pause_snapshot backend='s3': ${pause}")
    [[ "${spec:-0}" != "0" ]] && residue+=("db: t_cube_sandbox_spec backend='s3': ${spec}")
  fi
  [[ "${#residue[@]}" -gt 0 ]] || return 0

  log "CubeS3lvol (backend=s3) was removed in v1.0.0; found residual data:"
  local item
  for item in "${residue[@]}"; do
    log "  - ${item}"
  done
  log "Upgrading removes the old CubeS3lvol program tree and unit, so these resources can no longer be restored."

  local confirmed=0
  if [[ "${ONE_CLICK_CONFIRM_S3LVOL_REMOVAL:-0}" == "1" ]]; then
    confirmed=1
  elif [[ -t 0 ]]; then
    local answer=""
    printf 'Type "yes" to continue the upgrade without CubeS3lvol: ' >&2
    read -r answer || answer=""
    if [[ "${answer}" == "yes" ]]; then
      confirmed=1
    fi
  fi
  if [[ "${confirmed}" != "1" ]]; then
    die "refusing to upgrade: resolve or remove the CubeS3lvol residue above, or set ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1 (interactive mode accepts 'yes')"
  fi
  S3LVOL_REMOVAL_CONFIRMED=1
}


require_root

# A cutover acknowledgement must be supplied to this invocation, never
# inherited from a persisted configuration during a future upgrade.
readonly cutover_drain_ack="${ONE_CLICK_CONFIRM_LIFECYCLE_DRAINED:-0}"
ENV_FILE="${ONE_CLICK_ENV_FILE:-${SCRIPT_DIR}/.env}"
reject_shared_idle_settings "${ENV_FILE}"
# Snapshot this-run toggle intent (ONE_CLICK_TOGGLE_KEYS) before any file is
# sourced: the upgrade merge later loads the old .one-click.env, which would
# otherwise clobber both `VAR=x ./install.sh` and toggle keys carried in .env.
snapshot_one_click_toggles "${ENV_FILE}"
snapshot_one_click_database_intent "${ENV_FILE}"
snapshot_one_click_observability_intent "${ENV_FILE}"
snapshot_one_click_ops_ratio_intent "${ENV_FILE}"
if [[ -f "${ENV_FILE}" ]]; then
  load_env_file "${ENV_FILE}"
  # CLI flags must win over .env values: load_env_file uses `set -a; source`,
  # which would otherwise clobber the CLI-provided values set above.
  apply_cli_overrides
  # Shell-interpret .env DB values (quotes stripped) into the dotenv snapshot.
  capture_one_click_database_dotenv_values
  # Preserve shell-interpreted observability values, including empty values
  # used to clear settings inherited from a previous runtime.
  capture_one_click_observability_dotenv_values
  capture_one_click_toggle_dotenv_values
  # Only non-default storage log values; template defaults are not intent.
  capture_one_click_ops_ratio_dotenv_value
  case "${ONE_CLICK_MODE}" in
    ""|install|upgrade|auto) ;;
    *) die "unsupported --mode: ${ONE_CLICK_MODE} (expected install|upgrade|auto)" ;;
  esac
fi

DEPLOY_ROLE="$(one_click_deploy_role)"
# Capture the removed switch before the upgrade env merge can overwrite it with
# the persisted runtime value; it is operator intent for this run.
ONE_CLICK_S3LVOL_REMOVAL_INTENT="${ONE_CLICK_ENABLE_S3LVOL:-0}"
S3LVOL_REMOVAL_CONFIRMED=0

# ---- External MySQL / Redis support ----
# Set CUBE_EXTERNAL_MYSQL_HOST / CUBE_EXTERNAL_POSTGRES_HOST /
# CUBE_EXTERNAL_REDIS_HOST to use external services instead of the bundled
# local Docker containers. Defaults are filled after the optional upgrade env
# merge so they are based on the final runtime configuration.
# CUBE_DATABASE_DRIVER mirrors Helm database.driver (mysql|postgres); postgres
# is always external (one-click never ships a local PostgreSQL).
init_external_dep_defaults() {
  CUBE_DATABASE_DRIVER="${CUBE_DATABASE_DRIVER:-mysql}"

  CUBE_EXTERNAL_MYSQL_HOST="${CUBE_EXTERNAL_MYSQL_HOST:-}"
  CUBE_EXTERNAL_MYSQL_PORT="${CUBE_EXTERNAL_MYSQL_PORT:-3306}"
  CUBE_EXTERNAL_MYSQL_USER="${CUBE_EXTERNAL_MYSQL_USER:-cube}"
  CUBE_EXTERNAL_MYSQL_PASSWORD="${CUBE_EXTERNAL_MYSQL_PASSWORD:-cube_pass}"
  # Default the external DB name from CUBE_SANDBOX_MYSQL_DB so it resolves to the
  # same value up-with-deps.sh derives independently. Otherwise a custom
  # CUBE_SANDBOX_MYSQL_DB (without an explicit CUBE_EXTERNAL_MYSQL_DB) would make
  # the persisted .one-click.env and the seed step disagree on the database name.
  CUBE_EXTERNAL_MYSQL_DB="${CUBE_EXTERNAL_MYSQL_DB:-${CUBE_SANDBOX_MYSQL_DB:-cube_mvp}}"

  # External PostgreSQL (CUBE_DATABASE_DRIVER=postgres). Separate keys from
  # MySQL so nothing is shared or inferred across engines (same as Helm).
  CUBE_EXTERNAL_POSTGRES_HOST="${CUBE_EXTERNAL_POSTGRES_HOST:-}"
  CUBE_EXTERNAL_POSTGRES_PORT="${CUBE_EXTERNAL_POSTGRES_PORT:-5432}"
  CUBE_EXTERNAL_POSTGRES_USER="${CUBE_EXTERNAL_POSTGRES_USER:-cube}"
  CUBE_EXTERNAL_POSTGRES_PASSWORD="${CUBE_EXTERNAL_POSTGRES_PASSWORD:-cube_pass}"
  CUBE_EXTERNAL_POSTGRES_DB="${CUBE_EXTERNAL_POSTGRES_DB:-cube_mvp}"

  # Mirrors the MySQL behaviour above (patch conf.yaml, persist env, mask local
  # redis unit).
  CUBE_EXTERNAL_REDIS_HOST="${CUBE_EXTERNAL_REDIS_HOST:-}"
  CUBE_EXTERNAL_REDIS_PORT="${CUBE_EXTERNAL_REDIS_PORT:-6379}"
  CUBE_EXTERNAL_REDIS_PASSWORD="${CUBE_EXTERNAL_REDIS_PASSWORD:-ceuhvu123}"
  CUBE_EXTERNAL_REDIS_CLUSTER_NODES="${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}"
  if [[ -n "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES}" ]]; then
    [[ "${CUBE_EXTERNAL_REDIS_DB:-0}" == "0" ]] || die "Redis Cluster requires DB 0"
    [[ -z "${CUBE_EXTERNAL_REDIS_HOST:-}" && -z "${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}" && -z "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}" ]] || die "Redis Cluster cannot use a standalone host or Sentinel"
  fi
  CUBE_EXTERNAL_REDIS_MASTER_NAME="${CUBE_EXTERNAL_REDIS_MASTER_NAME:-}"
  CUBE_EXTERNAL_REDIS_SENTINEL_NODES="${CUBE_EXTERNAL_REDIS_SENTINEL_NODES:-}"
  CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD="${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD:-}"

  # CUBE_SANDBOX_MINIO_* only deploys the MinIO container. The S3 volume plugin
  # always reads CUBE_S3_*. When MinIO is enabled, install.sh fills CUBE_S3_*
  # from the local MinIO after generating credentials.
  CUBE_SANDBOX_MINIO_ENABLED="${CUBE_SANDBOX_MINIO_ENABLED:-1}"
  CUBE_SANDBOX_MINIO_ROOT_USER="${CUBE_SANDBOX_MINIO_ROOT_USER:-cubeminio}"
  CUBE_SANDBOX_MINIO_ROOT_PASSWORD="${CUBE_SANDBOX_MINIO_ROOT_PASSWORD:-}"
  CUBE_SANDBOX_MINIO_BUCKET="${CUBE_SANDBOX_MINIO_BUCKET:-cube-volumes}"
  CUBE_SANDBOX_MINIO_API_PORT="${CUBE_SANDBOX_MINIO_API_PORT:-9000}"
  CUBE_S3_ENDPOINT="${CUBE_S3_ENDPOINT:-}"
  CUBE_S3_ACCESS_KEY_ID="${CUBE_S3_ACCESS_KEY_ID:-}"
  CUBE_S3_SECRET_ACCESS_KEY="${CUBE_S3_SECRET_ACCESS_KEY:-}"
  CUBE_S3_BUCKET="${CUBE_S3_BUCKET:-cube-volumes}"
  CUBE_S3_REGION="${CUBE_S3_REGION:-us-east-1}"
  CUBE_S3_S3FS_EXTRA_OPTS="${CUBE_S3_S3FS_EXTRA_OPTS:-}"
  CUBE_OPS_S3_BUCKET="${CUBE_OPS_S3_BUCKET:-cube-ops}"
  CUBE_ARTIFACT_STORE_BACKEND="${CUBE_ARTIFACT_STORE_BACKEND:-s3}"
  CUBE_OPS_STORE_BACKEND="${CUBE_OPS_STORE_BACKEND:-s3}"
  CUBE_OPS_STORE_FS_ROOT="${CUBE_OPS_STORE_FS_ROOT:-/var/lib/cubeops/blobs}"
  CUBE_OPS_STORE_FS_PUBLIC_URL="${CUBE_OPS_STORE_FS_PUBLIC_URL:-}"
  CUBE_OPS_STORE_FS_SIGNING_KEY="${CUBE_OPS_STORE_FS_SIGNING_KEY:-}"
}

# Guard against shipping the example/default credentials to a real external
# server. The defaults (cube_pass / ceuhvu123) are published in env.example and
# are trivially guessable, so warn loudly when an external endpoint is wired up
# without overriding them.
warn_default_external_credentials() {
  if [[ -n "${CUBE_EXTERNAL_MYSQL_HOST}" && "${CUBE_EXTERNAL_MYSQL_PASSWORD}" == "cube_pass" ]]; then
    log "WARNING: external MySQL (${CUBE_EXTERNAL_MYSQL_HOST}) configured with the default password 'cube_pass'."
    log "WARNING: set CUBE_EXTERNAL_MYSQL_PASSWORD to a strong value in your .env before exposing this deployment."
  fi
  if [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST}" && "${CUBE_EXTERNAL_POSTGRES_PASSWORD}" == "cube_pass" ]]; then
    log "WARNING: external PostgreSQL (${CUBE_EXTERNAL_POSTGRES_HOST}) configured with the default password 'cube_pass'."
    log "WARNING: set CUBE_EXTERNAL_POSTGRES_PASSWORD to a strong value in your .env before exposing this deployment."
  fi
  if [[ -n "${CUBE_EXTERNAL_REDIS_HOST}" && "${CUBE_EXTERNAL_REDIS_PASSWORD}" == "ceuhvu123" ]]; then
    log "WARNING: external Redis (${CUBE_EXTERNAL_REDIS_HOST}) configured with the default password 'ceuhvu123'."
    log "WARNING: set CUBE_EXTERNAL_REDIS_PASSWORD to a strong value in your .env before exposing this deployment."
  fi
  if [[ -n "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" && "${CUBE_EXTERNAL_REDIS_PASSWORD}" == "ceuhvu123" ]]; then
    log "WARNING: external Redis Cluster configured with the default password; set CUBE_EXTERNAL_REDIS_PASSWORD before deployment."
  fi

  if [[ -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" && "${CUBE_EXTERNAL_REDIS_PASSWORD}" == "ceuhvu123" ]]; then
    log "WARNING: external Redis Sentinel (${CUBE_EXTERNAL_REDIS_MASTER_NAME}) configured with the default password 'ceuhvu123'."
    log "WARNING: set CUBE_EXTERNAL_REDIS_PASSWORD to a strong value in your .env before exposing this deployment."
  fi
  # Same password for Sentinel and master is a valid shared-secret setup.
  # Only remind when Sentinel has no requirepass and the env can be left empty.
  if [[ -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" && -n "${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD}" \
      && "${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD}" == "${CUBE_EXTERNAL_REDIS_PASSWORD}" ]]; then
    log "INFO: CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD equals master password (valid if intentional)."
    log "INFO: if Sentinel has no requirepass, leave CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD empty."
  fi
  if [[ -n "${CUBE_S3_ENDPOINT}" && -z "${CUBE_S3_ACCESS_KEY_ID}" ]]; then
    die "CUBE_S3_ENDPOINT is set but CUBE_S3_ACCESS_KEY_ID is empty"
  fi
  if [[ -n "${CUBE_S3_ENDPOINT}" && -z "${CUBE_S3_SECRET_ACCESS_KEY}" ]]; then
    die "CUBE_S3_ENDPOINT is set but CUBE_S3_SECRET_ACCESS_KEY is empty"
  fi
}

ensure_minio_init_credentials() {
  validate_bool_01 "${CUBE_SANDBOX_MINIO_ENABLED}" "CUBE_SANDBOX_MINIO_ENABLED"
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "1" ]] || return 0
  if [[ -z "${CUBE_SANDBOX_MINIO_ROOT_USER}" ]]; then
    CUBE_SANDBOX_MINIO_ROOT_USER="cubeminio"
  fi
  if [[ -z "${CUBE_SANDBOX_MINIO_ROOT_PASSWORD}" ]]; then
    CUBE_SANDBOX_MINIO_ROOT_PASSWORD="$(generate_alnum_secret 24)"
    log "generated CUBE_SANDBOX_MINIO_ROOT_PASSWORD (24 chars); it will be saved to .one-click.env"
  fi
  if [[ ${#CUBE_SANDBOX_MINIO_ROOT_PASSWORD} -lt 8 ]]; then
    die "CUBE_SANDBOX_MINIO_ROOT_PASSWORD must be at least 8 characters (MinIO requirement)"
  fi
}

# Volume plugin always reads CUBE_S3_*. After local MinIO credentials exist,
# publish them as the S3 client config (endpoint / keys / bucket).
fill_s3_from_local_minio() {
  [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "1" ]] || return 0
  CUBE_SANDBOX_MINIO_API_BIND="${CUBE_SANDBOX_MINIO_API_BIND:-${CUBE_SANDBOX_NODE_IP:-127.0.0.1}}"
  CUBE_S3_ENDPOINT="$(local_minio_s3_endpoint)"
  CUBE_S3_ACCESS_KEY_ID="${CUBE_SANDBOX_MINIO_ROOT_USER}"
  CUBE_S3_SECRET_ACCESS_KEY="${CUBE_SANDBOX_MINIO_ROOT_PASSWORD}"
  CUBE_S3_BUCKET="${CUBE_SANDBOX_MINIO_BUCKET:-cube-volumes}"
  CUBE_S3_REGION="${CUBE_S3_REGION:-us-east-1}"
  CUBE_S3_S3FS_EXTRA_OPTS="${CUBE_S3_S3FS_EXTRA_OPTS:--ouse_path_request_style}"
  log "filled CUBE_S3_* from local MinIO (${CUBE_S3_ENDPOINT} bucket=${CUBE_S3_BUCKET})"
}

# Write /etc/cubeegress/l7-marks.conf so the L7 skb->mark values used by the
# dataplane (Cubelet embedded network runtime's eBPF globals) and the iptables
# TPROXY rules stay in lock-step. Override via CUBE_L7_MARK_{HTTP,HTTPS,MASK}
# in your env/.env; defaults match the shipped values.
write_l7_marks_conf() {
  local http="${CUBE_L7_MARK_HTTP:-0xCE010000}"
  local https="${CUBE_L7_MARK_HTTPS:-0xCE020000}"
  local mask="${CUBE_L7_MARK_MASK:-0xFFFF0000}"

  # Validate before persisting: http must differ from https, and both may only
  # set bits inside the mask. Compare arithmetically (not as strings) so the
  # same value in different notations — 0xCE010000 vs 0xce010000 vs decimal —
  # is still rejected, matching cubevs.resolveL7Marks.
  if (( http == https )); then
    die "CUBE_L7_MARK_HTTP (${http}) must differ from CUBE_L7_MARK_HTTPS"
  fi
  if (( (http & ~mask) != 0 || (https & ~mask) != 0 )); then
    die "CUBE_L7_MARK_* values must set bits only within CUBE_L7_MARK_MASK (${mask})"
  fi

  mkdir -p /etc/cubeegress
  cat > /etc/cubeegress/l7-marks.conf <<EOF
# Generated by deploy/one-click/install.sh. Cubelet's embedded network runtime
# and cube-egress-iptables-init.sh both read this for the L7 skb->mark values.
CUBE_L7_MARK_HTTP=${http}
CUBE_L7_MARK_HTTPS=${https}
CUBE_L7_MARK_MASK=${mask}
EOF
  log "wrote /etc/cubeegress/l7-marks.conf (http=${http} https=${https} mask=${mask})"
}

INSTALL_PREFIX="${CUBE_SANDBOX_INSTALL_ROOT}"
require_executor_drain_ack "${INSTALL_PREFIX}" "${cutover_drain_ack}"

# Resolve install vs upgrade mode and, for upgrades, run preflight + backup and
# build the config-preserving merged env BEFORE any destructive change. The
# merged env is sourced so the rest of the installer operates with the user's
# existing values (ports, CIDR, node IP, role, ...).
PACKAGE_TAR="${ONE_CLICK_PACKAGE_TAR:-${SCRIPT_DIR}/assets/package/sandbox-package.tar.gz}"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT

INSTALL_MODE="$(resolve_install_mode "${ONE_CLICK_MODE}" "${INSTALL_PREFIX}" "${ONE_CLICK_ASSUME_YES}")"
log "install mode: ${INSTALL_MODE}"

MERGED_ENV=""
ENV_DIFF_FILE=""
UPGRADE_BACKUP_DIR=""
CUBESTOR_OLD_KEY_PRESENT=0
CUBESTOR_LEGACY_KEPT_OFF=0
CUBESTOR_START_RC=0
if [[ "${INSTALL_MODE}" == "upgrade" ]]; then
  RUNTIME_ENV_OLD="${INSTALL_PREFIX}/.one-click.env"
  ensure_file "${RUNTIME_ENV_OLD}"
  if grep -Eq '^[[:blank:]]*(export[[:blank:]]+)?ONE_CLICK_ENABLE_CUBESTOR=' "${RUNTIME_ENV_OLD}"; then
    CUBESTOR_OLD_KEY_PRESENT=1
  fi
  reject_shared_idle_settings "${RUNTIME_ENV_OLD}"

  preflight_upgrade \
    "${INSTALL_PREFIX}" \
    "${SCRIPT_DIR}" \
    "${PACKAGE_TAR}" \
    "${DEPLOY_ROLE}" \
    "${ONE_CLICK_ALLOW_ROLE_CHANGE}" \
    "${ONE_CLICK_ALLOW_DOWNGRADE}"

  # Build the merged env into WORK_DIR (the on-disk config backup is taken later,
  # only after all fail-fast preflights pass, to avoid leaving stray backups).
  MERGED_ENV="${WORK_DIR}/merged.env"
  ENV_DIFF_FILE="${WORK_DIR}/env-diff.txt"

  MERGE_NEW_DOTENV=""
  [[ -f "${ENV_FILE}" ]] && MERGE_NEW_DOTENV="${ENV_FILE}"
  MERGE_OLD_BASELINE=""
  [[ -f "${INSTALL_PREFIX}/env.example" ]] && MERGE_OLD_BASELINE="${INSTALL_PREFIX}/env.example"

  # The three-way merger reads plain KEY=VALUE lines.
  normalize_s3_addressing_env "${RUNTIME_ENV_OLD}" > "${WORK_DIR}/runtime.env"
  merge_env_three_way \
    "${SCRIPT_DIR}/env.example" \
    "${WORK_DIR}/runtime.env" \
    "${MERGE_OLD_BASELINE}" \
    "${MERGE_NEW_DOTENV}" \
    "${MERGED_ENV}" \
    "${ENV_DIFF_FILE}"
  if [[ -z "${MERGE_OLD_BASELINE}" ]]; then
    log "note: no env.example baseline from the previous install; used two-way merge. Future upgrades will use a full three-way merge."
  fi
  if grep -Fq '  ^ CUBE_CUBESTOR_THREADS:' "${ENV_DIFF_FILE}"; then
    unset CUBE_CUBESTOR_THREADS
    log "NOTE: CUBE_CUBESTOR_THREADS=16 was commented out on upgrade; cubestord now auto-derives worker threads from online CPUs (4x, clamped to 16..=256). Uncomment it in ${INSTALL_PREFIX}/.one-click.env to set a custom value."
  fi
  if grep -Fq '  ^ CUBE_CUBESTOR_RECLAIM_LOW:' "${ENV_DIFF_FILE}" || grep -Fq '  ^ CUBE_CUBESTOR_RECLAIM_HIGH:' "${ENV_DIFF_FILE}"; then
    unset CUBE_CUBESTOR_RECLAIM_LOW CUBE_CUBESTOR_RECLAIM_HIGH
    log "NOTE: legacy default CUBE_CUBESTOR_RECLAIM_LOW=10G / CUBE_CUBESTOR_RECLAIM_HIGH=100G were commented out on upgrade; cubestord now auto-derives watermarks from local filesystem capacity. Set explicit values in ${INSTALL_PREFIX}/.one-click.env to override."
  fi

  # Override bundle/default values with the merged (old-priority) env so the
  # rest of the installer keeps the user's existing configuration.
  load_env_file "${MERGED_ENV}"
  apply_cli_overrides
  DEPLOY_ROLE="$(one_click_deploy_role)"
fi
# Re-apply this-run toggle intent (harmless on fresh install): the merged env
# above preserves the old runtime values for keys whose .env value equals the
# env.example default, which would otherwise ignore an explicit flip back.
apply_one_click_toggles
# An upgrade that never stored the switch stays off. An explicit 0 in this run
# is the operator's choice, not the v0.8 migration hint.
if [[ "${INSTALL_MODE}" == "upgrade" && "${CUBESTOR_OLD_KEY_PRESENT}" == "0" \
      && "${ONE_CLICK_ENABLE_CUBESTOR:-0}" != "1" \
      && "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" != "0" \
      && "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" != "0" ]]; then
  CUBESTOR_LEGACY_KEPT_OFF=1
fi
apply_one_click_observability_intent
# A copied env.example (or the merge output) must not undo
apply_one_click_ops_ratio_intent
# Re-apply this-run DB engine intent so upgrade merge cannot keep a stale
# opposite-engine CUBE_EXTERNAL_* marker from .one-click.env.
apply_one_click_database_intent

# CubeS3lvol (backend=s3) was removed in v1.0.0. Reject the old switch and
# require confirmation for host/DB residue before any package or service work.
if [[ "${ONE_CLICK_S3LVOL_REMOVAL_INTENT}" == "1" ]]; then
  die "ONE_CLICK_ENABLE_S3LVOL=1 is no longer supported: CubeS3lvol (backend=s3) was removed in v1.0.0; use ONE_CLICK_ENABLE_CUBESTOR=1 (backend=cubestor) or ONE_CLICK_ENABLE_JFS=1 (backend=jfs)"
fi
check_cubes3lvol_removal_gate

# This env is loaded by every service and its upgrade baseline may be backed up.
# Lifecycle credentials belong only in the root-provisioned, per-role files.
for idle_key in "${!CUBE_IDLE_@}" CUBE_PROXY_ADMIN_TOKEN; do
  [[ ! ${!idle_key+x} ]] || die "put ${idle_key} in the appropriate /etc/cubesandbox/lifecycle role file, not the shared installer environment"
done

# Check the effective values before stopping services or replacing files.
validate_s3_addressing_styles

# Old packages had no unified knob. Preserve a previous non-zero Master /
# per-component DB instead of silently resetting all consumers to DB 0.
if [[ "${INSTALL_MODE}" == "upgrade" ]]; then
  derive_one_click_redis_db_from_legacy \
    "${RUNTIME_ENV_OLD}" \
    "${INSTALL_PREFIX}/CubeMaster/conf.yaml"
fi
# Compute nodes never deploy CubeMaster, so without an explicit .env value
# they stay on DB 0 while the control node may use a non-zero DB. Warn on
# any non-zero value (fresh install or upgrade), not only after derivation.
if [[ "${CUBE_EXTERNAL_REDIS_DB:-0}" != "0" ]]; then
  log "WARNING: using non-zero Redis DB ${CUBE_EXTERNAL_REDIS_DB}; set the same"
  log "CUBE_EXTERNAL_REDIS_DB in .env on every node that runs the control-plane"
  log "stack (Master/Ops/Proxy), or those nodes stay on DB 0."
fi

# Validate Redis DB before any destructive install phase (stop/rm). A typo
# like CUBE_EXTERNAL_REDIS_DB=16 must fail here, not after toolbox is wiped.
one_click_redis_db >/dev/null

init_external_dep_defaults
# Compute nodes never open the control-plane DB; skip driver/host validation
# so a mirrored CUBE_DATABASE_DRIVER=postgres without local reachability works.
if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
  validate_one_click_database_config
fi
if [[ "${DEPLOY_ROLE}" == "compute" ]]; then
  if [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "1" ]]; then
    log "compute role does not deploy MinIO; ignoring CUBE_SANDBOX_MINIO_ENABLED (volume plugin uses CUBE_S3_*)"
  fi
  CUBE_SANDBOX_MINIO_ENABLED=0
fi
check_minio_not_combined_with_user_s3
ensure_minio_init_credentials

# Shared secret authenticating CubeTemplateCenter's build-status callbacks to
# CubeMaster (POST /internal/template/jobs/:job_id/status, whose BUILT payload
# is trusted wholesale by the resume pipeline). Generated once and persisted in
# .one-click.env, which both units load via EnvironmentFile. Control-plane only;
# an upgrade merge carries the existing value forward, so generation happens
# only when the key is still empty.
ensure_template_callback_token() {
  [[ "${DEPLOY_ROLE}" != "compute" ]] || return 0
  CUBE_TEMPLATE_CALLBACK_TOKEN="${CUBE_TEMPLATE_CALLBACK_TOKEN:-}"
  if [[ -z "${CUBE_TEMPLATE_CALLBACK_TOKEN}" ]]; then
    CUBE_TEMPLATE_CALLBACK_TOKEN="$(generate_alnum_secret 32)"
    log "generated CUBE_TEMPLATE_CALLBACK_TOKEN (32 chars); it will be saved to .one-click.env"
  fi
}
ensure_template_callback_token

CUBE_PVM_ENABLE="${CUBE_PVM_ENABLE:-0}"
case "${CUBE_PVM_ENABLE}" in
  0|1) ;;
  *) die "unsupported CUBE_PVM_ENABLE: ${CUBE_PVM_ENABLE} (expected 0 or 1)" ;;
esac

print_path_hint() {
  {
    echo
    echo "[one-click] Installed public commands in /usr/local/bin:"
    echo "[one-click]   cube-runtime"
    echo "[one-click]   containerd-shim-cube-rs"
    echo "[one-click]   cubecli"
    echo "[one-click]   cubevsmapdump"
    if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
      echo "[one-click]   cubemastercli"
      echo "[one-click]   cubeopscli"
    fi
    echo
  } >&2
}

detect_installed_role() {
  if [[ ! -f "${INSTALL_PREFIX}/.one-click.env" ]]; then
    return 0
  fi

  sed -n '/^ONE_CLICK_DEPLOY_ROLE=/{s/^ONE_CLICK_DEPLOY_ROLE=//;p;q;}' "${INSTALL_PREFIX}/.one-click.env" 2>/dev/null || true
}

needs_docker_for_install() {
  # docker is required for EVERY role. cube-egress (the transparent egress
  # MITM proxy) runs as a docker container and is wired into both
  # cube-sandbox-control.target and cube-sandbox-compute.target, so compute
  # nodes need docker just as much as control nodes — even though the sandboxes
  # themselves run on the cube runtime (cubelet + containerd-shim-cube-rs +
  # PVM/KVM), not docker. Skipping docker on compute leaves cube-egress unable
  # to start, silently disabling per-sandbox egress policy enforcement on that
  # node.
  return 0
}

require_any_cmd() {
  local cmd
  for cmd in "$@"; do
    if command -v "${cmd}" >/dev/null 2>&1; then
      return 0
    fi
  done
  die "requires one of commands: $*"
}

install_required_dependencies() {
  log "checking and installing dependencies..."

  if needs_docker_for_install; then
    install_docker
    install_docker_compose
  fi
}

check_dns_preflight() {
  # up-dns/down-dns parse resolv.conf via awk.
  require_cmd awk

  if command -v resolvectl >/dev/null 2>&1; then
    return 0
  fi

  # Without resolvectl the DNS scripts fall back to dnsmasq. CUBE_PROXY_DNSMASQ_MODE
  # picks who owns it (see dns-host-route-up.sh); mirror that check here so the
  # installer does not reject a host the runtime would actually support.
  local dnsmasq_mode="${CUBE_PROXY_DNSMASQ_MODE:-networkmanager}"
  case "${dnsmasq_mode}" in
    networkmanager)
      require_cmd systemctl
      local nm_load_state
      nm_load_state="$(systemctl show -p LoadState --value NetworkManager 2>/dev/null || true)"
      [[ "${nm_load_state}" == "loaded" ]] || \
        die "DNS setup requires resolvectl or NetworkManager (or set CUBE_PROXY_DNSMASQ_MODE=standalone)"
      ;;
    standalone)
      # standalone mode manages dnsmasq itself and only uses NetworkManager
      # opportunistically, so it does not require one to be loaded.
      ;;
    *)
      die "unsupported CUBE_PROXY_DNSMASQ_MODE: ${dnsmasq_mode} (expected networkmanager or standalone)"
      ;;
  esac

  if ! command -v dnsmasq >/dev/null 2>&1; then
    require_any_cmd dnf yum apt-get
  fi
}

check_proxy_cert_preflight() {
  # mkcert is bundled inside the release package (support/bin/mkcert).
  # up-cube-proxy will copy it to /usr/local/bin/mkcert when not already present.
  :
}

restore_selinux_contexts() {
  command -v restorecon >/dev/null 2>&1 || return 0
  if command -v selinuxenabled >/dev/null 2>&1; then
    selinuxenabled || return 0
  elif [[ ! -d /sys/fs/selinux ]]; then
    return 0
  fi

  # cubeletmnt/mnt is a bind mount of /proc/<pid>/ns/mnt created by cubelet
  # (Cubelet/cmd/cubelet/main.go, newCubeMnt). procfs does not support xattrs,
  # so restorecon fails with "Operation not permitted" on upgrades where
  # cubelet is already running.  The path is hardcoded in the Go constant
  # CubeMntNsDirPath as ${INSTALL_PREFIX}/cubeletmnt.
  local -a exclude_args=()
  if mountpoint -q "${INSTALL_PREFIX}/cubeletmnt" 2>/dev/null; then
    exclude_args+=(-e "${INSTALL_PREFIX}/cubeletmnt")
  fi

  log "restoring SELinux contexts under ${INSTALL_PREFIX}"
  restorecon -R "${exclude_args[@]}" "${INSTALL_PREFIX}"
}

one_click_runtime_file_paths() {
  [[ "${DEPLOY_ROLE}" != "compute" ]] || return 0

  printf '%s\n' \
    "${INSTALL_PREFIX}/cubeproxy/global.conf" \
    "${INSTALL_PREFIX}/cubeproxy/nginx.conf" \
    "${INSTALL_PREFIX}/webui/nginx.generated.conf" \
    "${INSTALL_PREFIX}/coredns/Corefile" \
    "${INSTALL_PREFIX}/coredns/resolv.conf.upstream"
}

check_runtime_file_paths_not_directories() {
  local path
  while IFS= read -r path; do
    [[ -n "${path}" ]] || continue
    if [[ ! -d "${path}" ]]; then
      continue
    fi
    if rmdir "${path}" 2>/dev/null; then
      log "removed empty directory at runtime file path: ${path}"
      continue
    fi
    die "runtime file path is a non-empty directory: ${path}; move it away and retry"
  done < <(one_click_runtime_file_paths)
}

# Resolve the placeholders in CubeTemplateCenter's conf.yaml. Runs alongside
# generate_cubemaster_config_ports and uses the same CUBE_SANDBOX_* inputs, so
# TC and CubeMaster always point at the same MySQL/Redis -- they share the
# CubeDB and the progress-snapshot keyspace, so mismatched credentials would be
# a silent split-brain.
generate_templatecenter_config() {
  [[ "${DEPLOY_ROLE}" != "compute" ]] || return 0

  local cfg="${PKG_ROOT}/CubeTemplateCenter/conf.yaml"
  [[ -f "${cfg}" ]] || return 0

  local mysql_port="${CUBE_SANDBOX_MYSQL_PORT:-3306}"
  local mysql_user="${CUBE_SANDBOX_MYSQL_USER:-cube}"
  local mysql_password="${CUBE_SANDBOX_MYSQL_PASSWORD:-cube_pass}"
  local mysql_db="${CUBE_SANDBOX_MYSQL_DB:-cube_mvp}"
  local redis_port="${CUBE_SANDBOX_REDIS_PORT:-6379}"
  local redis_password="${CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123}"
  # TC is co-located with CubeMaster and only the local master calls it, so
  # loopback is the safe default. CUBETEMPLATECENTER_HTTP_BIND overrides for a
  # split deployment; the build endpoint is unauthenticated, so exposing it is
  # the operator's explicit choice.
  local http_bind="${CUBETEMPLATECENTER_HTTP_BIND:-127.0.0.1}"
  # CubeMaster's HTTP base URL for TC to report build results. Defaults to the
  # local CubeMaster (co-located in one-click); override for split deployments.
  # Can also be set via CUBE_MASTER_ADDR env (env wins over this yaml value).
  local master_addr="${CUBETEMPLATECENTER_MASTER_ADDR:-http://127.0.0.1:8089}"

  sed -i \
    -e "s|__CUBE_SANDBOX_MYSQL_PORT__|${mysql_port}|g" \
    -e "s|__CUBE_SANDBOX_MYSQL_USER__|$(escape_sed "${mysql_user}")|g" \
    -e "s|__CUBE_SANDBOX_MYSQL_PASSWORD__|$(escape_sed "${mysql_password}")|g" \
    -e "s|__CUBE_SANDBOX_MYSQL_DB__|$(escape_sed "${mysql_db}")|g" \
    -e "s|__CUBE_SANDBOX_REDIS_PORT__|${redis_port}|g" \
    -e "s|__CUBE_SANDBOX_REDIS_PASSWORD__|$(escape_sed "${redis_password}")|g" \
    -e "s|__CUBETEMPLATECENTER_HTTP_BIND__|$(escape_sed "${http_bind}")|g" \
    -e "s|__CUBETEMPLATECENTER_MASTER_ADDR__|$(escape_sed "${master_addr}")|g" \
    "${cfg}"

  # Same knob as Master: TC shares the progress-snapshot Redis keyspace.
  # A mismatch (Master on N, TC on 0) breaks progress queries — see Helm #1638.
  local redis_db
  redis_db="$(one_click_patch_conf_redis_db "${cfg}")"
  log "CubeTemplateCenter redis db_no=${redis_db} (CUBE_EXTERNAL_REDIS_DB)"
}

generate_cubemaster_config_ports() {
  [[ "${DEPLOY_ROLE}" != "compute" ]] || return 0

  local cfg="${PKG_ROOT}/CubeMaster/conf.yaml"
  local mysql_port="${CUBE_SANDBOX_MYSQL_PORT:-3306}"
  local mysql_user="${CUBE_SANDBOX_MYSQL_USER:-cube}"
  local mysql_password="${CUBE_SANDBOX_MYSQL_PASSWORD:-cube_pass}"
  local mysql_db="${CUBE_SANDBOX_MYSQL_DB:-cube_mvp}"
  local redis_port="${CUBE_SANDBOX_REDIS_PORT:-6379}"
  local redis_password="${CUBE_SANDBOX_REDIS_PASSWORD:-ceuhvu123}"
  # Decoupled from the TKE path: one-click decides CubeMaster's listen address
  # here. Defaults to 0.0.0.0 to stay reachable from compute nodes / host-net
  # cube-proxy; set CUBEMASTER_HTTP_BIND=127.0.0.1 to harden a lone node.
  local http_bind="${CUBEMASTER_HTTP_BIND:-0.0.0.0}"
  # CubeOps base URL for node management (list/isolate/unisolate).
  # Defaults to localhost:3010; CubeOps runs on the same control node.
  local cube_ops_addr="${CUBEMASTER_CUBE_OPS_ADDR:-http://127.0.0.1:3010}"

  ensure_file "${cfg}"
  sed -i \
    -e "s|__CUBE_SANDBOX_MYSQL_PORT__|${mysql_port}|g" \
    -e "s|__CUBE_SANDBOX_MYSQL_USER__|$(escape_sed "${mysql_user}")|g" \
    -e "s|__CUBE_SANDBOX_MYSQL_PASSWORD__|$(escape_sed "${mysql_password}")|g" \
    -e "s|__CUBE_SANDBOX_MYSQL_DB__|$(escape_sed "${mysql_db}")|g" \
    -e "s|__CUBE_SANDBOX_REDIS_PORT__|${redis_port}|g" \
    -e "s|__CUBE_SANDBOX_REDIS_PASSWORD__|$(escape_sed "${redis_password}")|g" \
    -e "s|__CUBEMASTER_HTTP_BIND__|$(escape_sed "${http_bind}")|g" \
    -e "s|__CUBEMASTER_CUBE_OPS_ADDR__|$(escape_sed "${cube_ops_addr}")|g" \
    "${cfg}"

  # Single operator knob CUBE_EXTERNAL_REDIS_DB → Master conf db_no (same value
  # TC/Ops/Proxy derive). Default 0 matches the conf template. Validated
  # early via one_click_redis_db before the destructive install phase.
  local redis_db
  redis_db="$(one_click_patch_conf_redis_db "${cfg}")"
  log "CubeMaster redis db_no=${redis_db} (CUBE_EXTERNAL_REDIS_DB)"
}

# When external MySQL/PostgreSQL/Redis is configured, patch CubeMaster and
# CubeTemplateCenter conf.yaml with the external endpoints. Must run after
# generate_cubemaster_config_ports / generate_templatecenter_config so the port
# placeholders are resolved.
patch_cubemaster_external_deps() {
  [[ "${DEPLOY_ROLE}" != "compute" ]] || return 0

  local cfg="${PKG_ROOT}/CubeMaster/conf.yaml"

  # Leaving Sentinel mode must scrub master_name / sentinel_* even when the
  # operator returns to bundled Redis (no CUBE_EXTERNAL_* set). Otherwise
  # resolveRedisAddr keeps preferring MasterName over Nodes.
  local scrub_stale_sentinel=0
  local restore_bundled_redis=0
  if [[ -z "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" && -z "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" && -z "${CUBE_EXTERNAL_REDIS_HOST}" && -f "${cfg}" ]]; then
    if grep -qE '^[[:space:]]*(master_name|cluster_nodes):' "${cfg}"; then
      scrub_stale_sentinel=1
      restore_bundled_redis=1
    else
      # External standalone → bundled: conf.yaml may still point at the old host.
      local bundled_port="${CUBE_SANDBOX_REDIS_PORT:-6379}"
      if grep -qE '^[[:space:]]*nodes: "' "${cfg}" \
          && ! grep -qE "^[[:space:]]*nodes: \"127\\.0\\.0\\.1:${bundled_port}\"" "${cfg}"; then
        restore_bundled_redis=1
      fi
    fi
  fi

  # Bundled MySQL restore from a previously externalized conf.yaml is not needed:
  # PKG_ROOT is a fresh unpack every run, so the template already has driver=mysql
  # and addr=127.0.0.1:<port>. (Upgrade does not restore an old conf.yaml into PKG_ROOT.)

  # Nothing to patch: no external endpoint, no stale Sentinel keys.
  if [[ -z "${CUBE_EXTERNAL_MYSQL_HOST}" && -z "${CUBE_EXTERNAL_POSTGRES_HOST}" \
      && -z "${CUBE_EXTERNAL_REDIS_HOST}" \
      && -z "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" \
      && -z "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" \
      && "${scrub_stale_sentinel}" -eq 0 && "${restore_bundled_redis}" -eq 0 ]]; then
    return 0
  fi

  ensure_file "${cfg}"

  if [[ "${scrub_stale_sentinel}" -eq 1 ]]; then
    log "removing stale Redis Sentinel keys from conf.yaml (not in Sentinel mode)"
    sed -i '/^  master_name:/d; /^  sentinel_nodes:/d; /^  sentinel_password:/d' "${cfg}"
  fi

  # No-op when no external SQL host is set (Redis-only).
  patch_conf_external_instance_db "${cfg}"

  one_click_patch_conf_redis_endpoint "${cfg}" "CubeMaster" "${restore_bundled_redis}"

  # TemplateCenter shares the SQL database and the Redis keyspace and has no
  # env override for either endpoint.
  local tc_cfg="${PKG_ROOT}/CubeTemplateCenter/conf.yaml"
  if [[ -f "${tc_cfg}" ]]; then
    patch_conf_external_instance_db "${tc_cfg}"
    one_click_patch_conf_redis_endpoint "${tc_cfg}" "CubeTemplateCenter" "${restore_bundled_redis}"
  fi
}

# Fail fast when an external MySQL/Redis endpoint is unreachable or rejects the
# configured credentials. Without this, a misconfigured host/port/password only
# surfaces much later during up-with-deps.sh seeding. The check is best-effort:
# if the corresponding client binary is missing we skip rather than block, since
# the seed step (which requires the client) runs later anyway.
check_external_redis_cluster_connectivity() {
  if ! command -v redis-cli >/dev/null 2>&1; then
    log "redis-cli not found; skipping external Redis Cluster connectivity preflight"
    return
  fi
  local connect_timeout="${ONE_CLICK_EXTERNAL_DEP_TIMEOUT:-5}"
  local help_output endpoint host port reply info
  local timeout_args=() endpoints=() use_timeout_wrapper=0
  help_output="$(redis_cli_help_output)"
  if redis_cli_help_supports_flag "${help_output}" "--connect-timeout"; then
    timeout_args+=(--connect-timeout "${connect_timeout}")
  fi
  if redis_cli_help_supports_flag "${help_output}" "--timeout"; then
    timeout_args+=(--timeout "${connect_timeout}")
  fi
  if command -v timeout >/dev/null 2>&1; then
    use_timeout_wrapper=1
  elif [[ ${#timeout_args[@]} -ne 4 ]]; then
    die "Redis Cluster preflight requires timeout or redis-cli with connection and command timeouts"
  fi
  IFS=',' read -ra endpoints <<< "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES}"
  for endpoint in "${endpoints[@]}"; do
    endpoint="${endpoint//[[:space:]]/}"
    [[ -n "${endpoint}" ]] || continue
    host="${endpoint%:*}"
    port="${endpoint##*:}"
    host="${host#[}"; host="${host%]}"
    local base_cmd=(redis-cli -h "${host}" -p "${port}" "${timeout_args[@]}")
    if [[ -n "${CUBE_EXTERNAL_REDIS_PASSWORD}" ]]; then
      reply="$(printf '%s' "${CUBE_EXTERNAL_REDIS_PASSWORD}" | run_redis_preflight_cmd \
        "${use_timeout_wrapper}" "${connect_timeout}" "${base_cmd[@]}" \
        --no-auth-warning -x AUTH 2>/dev/null || true)"
      [[ "${reply}" == "OK" ]] || die "Redis Cluster seed ${endpoint} is unreachable or rejected authentication"
    fi
    info="$(REDISCLI_AUTH="${CUBE_EXTERNAL_REDIS_PASSWORD}" run_redis_preflight_cmd \
      "${use_timeout_wrapper}" "${connect_timeout}" "${base_cmd[@]}" \
      --no-auth-warning CLUSTER INFO 2>/dev/null || true)"
    printf '%s\n' "${info}" | tr -d '\r' | grep -qx 'cluster_state:ok' \
      || die "Redis Cluster seed ${endpoint} did not report cluster_state:ok"
  done
  log "external Redis Cluster seed connectivity and authentication OK"
}

check_external_deps_preflight() {
  local connect_timeout="${ONE_CLICK_EXTERNAL_DEP_TIMEOUT:-5}"

  if [[ "${DEPLOY_ROLE:-}" != "compute" && -n "${CUBE_EXTERNAL_POSTGRES_HOST}" ]]; then
    # Prefer psql: it authenticates (user/password/db). pg_isready only checks
    # that the server accepts TCP and would otherwise mask bad credentials.
    if command -v psql >/dev/null 2>&1; then
      log "checking connectivity to external PostgreSQL ${CUBE_EXTERNAL_POSTGRES_HOST}:${CUBE_EXTERNAL_POSTGRES_PORT} (psql)"
      if ! PGPASSWORD="${CUBE_EXTERNAL_POSTGRES_PASSWORD}" \
          PGCONNECT_TIMEOUT="${connect_timeout}" psql \
          -h "${CUBE_EXTERNAL_POSTGRES_HOST}" \
          -p "${CUBE_EXTERNAL_POSTGRES_PORT}" \
          -U "${CUBE_EXTERNAL_POSTGRES_USER}" \
          -d "${CUBE_EXTERNAL_POSTGRES_DB}" \
          -c 'SELECT 1' >/dev/null 2>&1; then
        die "cannot reach external PostgreSQL at ${CUBE_EXTERNAL_POSTGRES_HOST}:${CUBE_EXTERNAL_POSTGRES_PORT} as user '${CUBE_EXTERNAL_POSTGRES_USER}'.
  Verify CUBE_EXTERNAL_POSTGRES_HOST / _PORT / _USER / _PASSWORD / _DB and that the server is reachable from this host."
      fi
      log "external PostgreSQL connectivity OK"
    elif command -v pg_isready >/dev/null 2>&1; then
      log "checking reachability of external PostgreSQL ${CUBE_EXTERNAL_POSTGRES_HOST}:${CUBE_EXTERNAL_POSTGRES_PORT} (pg_isready; does not verify credentials)"
      if ! PGPASSWORD="${CUBE_EXTERNAL_POSTGRES_PASSWORD}" pg_isready \
          -h "${CUBE_EXTERNAL_POSTGRES_HOST}" \
          -p "${CUBE_EXTERNAL_POSTGRES_PORT}" \
          -U "${CUBE_EXTERNAL_POSTGRES_USER}" \
          -d "${CUBE_EXTERNAL_POSTGRES_DB}" \
          -t "${connect_timeout}" >/dev/null 2>&1; then
        die "cannot reach external PostgreSQL at ${CUBE_EXTERNAL_POSTGRES_HOST}:${CUBE_EXTERNAL_POSTGRES_PORT} as user '${CUBE_EXTERNAL_POSTGRES_USER}'.
  Verify CUBE_EXTERNAL_POSTGRES_HOST / _PORT / _USER / _PASSWORD / _DB and that the server is reachable from this host."
      fi
      log "external PostgreSQL server reachable (credentials not verified; install psql for a full check)"
    else
      log "WARNING: psql/pg_isready not found; skipping external PostgreSQL connectivity preflight (credentials unchecked until CubeMaster/CubeAPI start)"
    fi
  fi

  if [[ "${DEPLOY_ROLE:-}" != "compute" && -n "${CUBE_EXTERNAL_MYSQL_HOST}" ]]; then
    if command -v mysqladmin >/dev/null 2>&1; then
      log "checking connectivity to external MySQL ${CUBE_EXTERNAL_MYSQL_HOST}:${CUBE_EXTERNAL_MYSQL_PORT}"
      local mysql_cnf
      # SECURITY: tighten umask before mktemp so the credential file is created
      # 0600 from the start -- this closes the brief race window between mktemp's
      # default (umask-derived) permissions and the chmod 600 below.
      local old_umask
      old_umask="$(umask)"
      umask 077
      mysql_cnf="$(mktemp)"
      umask "${old_umask}"
      # SECURITY: trap on EXIT so the plaintext password is removed even if the
      # script is killed abruptly between here and the explicit rm-f below.
      # Mirrors the trap pattern in up-with-deps.sh.
      trap 'rm -f "${mysql_cnf}"' EXIT
      chmod 600 "${mysql_cnf}"
      cat > "${mysql_cnf}" <<EOF
[client]
password="${CUBE_EXTERNAL_MYSQL_PASSWORD}"
EOF
      if ! mysqladmin --defaults-extra-file="${mysql_cnf}" \
          -h "${CUBE_EXTERNAL_MYSQL_HOST}" \
          -P "${CUBE_EXTERNAL_MYSQL_PORT}" \
          -u "${CUBE_EXTERNAL_MYSQL_USER}" \
          --connect-timeout="${connect_timeout}" ping >/dev/null 2>&1; then
        rm -f "${mysql_cnf}"
        trap - EXIT
        die "cannot reach external MySQL at ${CUBE_EXTERNAL_MYSQL_HOST}:${CUBE_EXTERNAL_MYSQL_PORT} as user '${CUBE_EXTERNAL_MYSQL_USER}'.
  Verify CUBE_EXTERNAL_MYSQL_HOST / _PORT / _USER / _PASSWORD and that the server is reachable from this host."
      fi
      rm -f "${mysql_cnf}"
      trap - EXIT
      log "external MySQL connectivity OK"
    else
      log "mysqladmin not found; skipping external MySQL connectivity preflight"
    fi
  fi

  if [[ -n "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" ]]; then
    check_external_redis_cluster_connectivity
  elif [[ -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" ]]; then
    [[ -n "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES}" ]] \
      || die "CUBE_EXTERNAL_REDIS_SENTINEL_NODES is required when CUBE_EXTERNAL_REDIS_MASTER_NAME is set"
    if command -v redis-cli >/dev/null 2>&1; then
      log "checking connectivity to external Redis Sentinel master=${CUBE_EXTERNAL_REDIS_MASTER_NAME} sentinels=${CUBE_EXTERNAL_REDIS_SENTINEL_NODES}"
      local redis_help_output
      local redis_timeout_args=()
      local use_timeout_wrapper=0
      redis_help_output="$(redis_cli_help_output)"
      if redis_cli_help_supports_flag "${redis_help_output}" "--connect-timeout"; then
        redis_timeout_args+=(--connect-timeout "${connect_timeout}")
      fi
      if redis_cli_help_supports_flag "${redis_help_output}" "--timeout"; then
        redis_timeout_args+=(--timeout "${connect_timeout}")
      fi
      if command -v timeout >/dev/null 2>&1; then
        use_timeout_wrapper=1
      fi

      # Do not fall back to the Redis master password: many deployments only
      # set requirepass on the master, while Sentinel has no AUTH.
      local sentinel_pd="${CUBE_EXTERNAL_REDIS_SENTINEL_PASSWORD}"

      local master_host="" master_port=""
      local sentinel_addr sentinel_host sentinel_port
      IFS=',' read -ra _sentinel_list <<< "${CUBE_EXTERNAL_REDIS_SENTINEL_NODES}"
      for sentinel_addr in "${_sentinel_list[@]}"; do
        sentinel_addr="${sentinel_addr//[[:space:]]/}"
        [[ -n "${sentinel_addr}" ]] || continue
        # Bracketed IPv6: [2001:db8::1]:26379 or [2001:db8::1]
        if [[ "${sentinel_addr}" =~ ^\[([^\]]+)\]:([0-9]+)$ ]]; then
          sentinel_host="${BASH_REMATCH[1]}"
          sentinel_port="${BASH_REMATCH[2]}"
        elif [[ "${sentinel_addr}" =~ ^\[([^\]]+)\]$ ]]; then
          sentinel_host="${BASH_REMATCH[1]}"
          sentinel_port=26379
        else
          sentinel_host="${sentinel_addr%:*}"
          sentinel_port="${sentinel_addr##*:}"
          if [[ "${sentinel_port}" == "${sentinel_addr}" ]]; then
            sentinel_port=26379
          fi
        fi
        local sentinel_base_cmd=(
          redis-cli
          -h "${sentinel_host}"
          -p "${sentinel_port}"
          "${redis_timeout_args[@]}"
        )
        if [[ -n "${sentinel_pd}" ]]; then
          local auth_reply
          auth_reply="$(printf '%s' "${sentinel_pd}" | run_redis_preflight_cmd \
            "${use_timeout_wrapper}" \
            "${connect_timeout}" \
            "${sentinel_base_cmd[@]}" \
            --no-auth-warning \
            -x AUTH 2>&1 || true)"
          if [[ "${auth_reply}" != "OK" ]]; then
            continue
          fi
        fi
        # AUTH above uses a throwaway connection; the SENTINEL lookup is a new
        # redis-cli process and must carry credentials when Sentinel has
        # requirepass (same as Go/Lua paths that AUTH on the same conn).
        # Prefer REDISCLI_AUTH over -a so the password is not visible in argv.
        local lookup_reply
        if [[ -n "${sentinel_pd}" ]]; then
          lookup_reply="$(REDISCLI_AUTH="${sentinel_pd}" run_redis_preflight_cmd \
            "${use_timeout_wrapper}" \
            "${connect_timeout}" \
            "${sentinel_base_cmd[@]}" \
            --no-auth-warning \
            SENTINEL get-master-addr-by-name "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" 2>/dev/null || true)"
        else
          lookup_reply="$(run_redis_preflight_cmd \
            "${use_timeout_wrapper}" \
            "${connect_timeout}" \
            "${sentinel_base_cmd[@]}" \
            SENTINEL get-master-addr-by-name "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" 2>/dev/null || true)"
        fi
        master_host="$(printf '%s\n' "${lookup_reply}" | sed -n '1p')"
        master_port="$(printf '%s\n' "${lookup_reply}" | sed -n '2p')"
        if [[ -n "${master_host}" && -n "${master_port}" ]]; then
          break
        fi
      done
      if [[ -z "${master_host}" || -z "${master_port}" ]]; then
        die "cannot resolve Redis master ${CUBE_EXTERNAL_REDIS_MASTER_NAME} via Sentinel nodes ${CUBE_EXTERNAL_REDIS_SENTINEL_NODES}.
  Verify CUBE_EXTERNAL_REDIS_MASTER_NAME / _SENTINEL_NODES / _SENTINEL_PASSWORD and that at least one sentinel is reachable."
      fi

      local master_base_cmd=(
        redis-cli
        -h "${master_host}"
        -p "${master_port}"
        "${redis_timeout_args[@]}"
      )
      if [[ -n "${CUBE_EXTERNAL_REDIS_PASSWORD}" ]]; then
        local redis_reply
        redis_reply="$(printf '%s' "${CUBE_EXTERNAL_REDIS_PASSWORD}" | run_redis_preflight_cmd \
          "${use_timeout_wrapper}" \
          "${connect_timeout}" \
          "${master_base_cmd[@]}" \
          --no-auth-warning \
          -x AUTH 2>&1 || true)"
        if [[ "${redis_reply}" != "OK" ]]; then
          die "external Redis master ${master_host}:${master_port} (via Sentinel) rejected the configured password (AUTH replied: ${redis_reply:-<no response>}).
  Verify CUBE_EXTERNAL_REDIS_PASSWORD and that the master is reachable from this host."
        fi
      else
        local redis_pong
        redis_pong="$(run_redis_preflight_cmd "${use_timeout_wrapper}" "${connect_timeout}" "${master_base_cmd[@]}" ping 2>/dev/null || true)"
        if [[ "${redis_pong}" != "PONG" ]]; then
          die "cannot reach external Redis master ${master_host}:${master_port} (via Sentinel) (PING did not return PONG).
  Verify Sentinel configuration and that the master is reachable from this host."
        fi
      fi
      log "external Redis Sentinel connectivity OK (master=${master_host}:${master_port})"
    else
      log "redis-cli not found; skipping external Redis Sentinel connectivity preflight"
    fi
  elif [[ -n "${CUBE_EXTERNAL_REDIS_HOST}" ]]; then
    if command -v redis-cli >/dev/null 2>&1; then
      log "checking connectivity to external Redis ${CUBE_EXTERNAL_REDIS_HOST}:${CUBE_EXTERNAL_REDIS_PORT}"
      local redis_help_output
      local redis_reply
      local redis_base_cmd=()
      local redis_timeout_args=()
      local use_timeout_wrapper=0
      local supports_redis_connect_timeout=0
      local supports_redis_timeout=0
      redis_help_output="$(redis_cli_help_output)"
      if redis_cli_help_supports_flag "${redis_help_output}" "--connect-timeout"; then
        redis_timeout_args+=(--connect-timeout "${connect_timeout}")
        supports_redis_connect_timeout=1
      fi
      if redis_cli_help_supports_flag "${redis_help_output}" "--timeout"; then
        redis_timeout_args+=(--timeout "${connect_timeout}")
        supports_redis_timeout=1
      fi
      if [[ "${supports_redis_connect_timeout}" != "1" ]]; then
        log "redis-cli does not support --connect-timeout; continuing without that client-side timeout bound"
      fi
      if [[ "${supports_redis_timeout}" != "1" ]]; then
        log "redis-cli does not support --timeout; continuing without that client-side timeout bound"
      fi
      if [[ "${supports_redis_connect_timeout}" != "1" || "${supports_redis_timeout}" != "1" ]]; then
        if command -v timeout >/dev/null 2>&1; then
          # Some redis-cli builds lack one or both timeout flags. Bound the
          # whole client process so connectivity preflight still fails fast.
          use_timeout_wrapper=1
        else
          log "timeout command not found; Redis preflight may block longer when redis-cli lacks timeout flags"
        fi
      fi
      redis_base_cmd=(
        redis-cli
        -h "${CUBE_EXTERNAL_REDIS_HOST}"
        -p "${CUBE_EXTERNAL_REDIS_PORT}"
        "${redis_timeout_args[@]}"
      )
      if [[ -n "${CUBE_EXTERNAL_REDIS_PASSWORD}" ]]; then
        # SECURITY: PING is NOT an authenticated command. A reachable server that
        # has no 'requirepass' set answers PONG even when a (wrong/extraneous)
        # password is configured, so a misconfigured credential would slip
        # through this preflight and only surface much later when CubeMaster /
        # cube-proxy actually try to use Redis. Validate the credential directly
        # by issuing AUTH and requiring an "OK" reply.
        #
        # The password is fed via stdin (`-x AUTH`) rather than as a command-line
        # argument so it is not exposed in /proc/<pid>/cmdline to other local
        # users; --no-auth-warning keeps redis-cli from echoing it on stderr.
        # When the local redis-cli supports them, timeout flags bound the TCP
        # handshake and Redis protocol I/O so a middlebox that accepts the
        # socket but stalls the response cannot hang this preflight indefinitely.
        redis_reply="$(printf '%s' "${CUBE_EXTERNAL_REDIS_PASSWORD}" | run_redis_preflight_cmd \
          "${use_timeout_wrapper}" \
          "${connect_timeout}" \
          "${redis_base_cmd[@]}" \
          --no-auth-warning \
          -x AUTH 2>&1 || true)"
        if [[ "${redis_reply}" != "OK" ]]; then
          die "external Redis at ${CUBE_EXTERNAL_REDIS_HOST}:${CUBE_EXTERNAL_REDIS_PORT} is unreachable or rejected the configured password (AUTH replied: ${redis_reply:-<no response>}).
  Verify CUBE_EXTERNAL_REDIS_HOST / _PORT / _PASSWORD and that the server is reachable from this host."
        fi
      else
        local redis_pong
        redis_pong="$(run_redis_preflight_cmd "${use_timeout_wrapper}" "${connect_timeout}" "${redis_base_cmd[@]}" ping 2>/dev/null || true)"
        if [[ "${redis_pong}" != "PONG" ]]; then
          die "cannot reach external Redis at ${CUBE_EXTERNAL_REDIS_HOST}:${CUBE_EXTERNAL_REDIS_PORT} (PING did not return PONG).
  Verify CUBE_EXTERNAL_REDIS_HOST / _PORT and that the server is reachable from this host."
        fi
      fi
      log "external Redis connectivity OK"
    else
      log "redis-cli not found; skipping external Redis connectivity preflight"
    fi
  fi
}

check_hardware_preflight() {
  if [[ ! -e /dev/kvm ]]; then
    log "KVM is not supported or not enabled (/dev/kvm not found)."
    log ""
    log "If this host cannot expose hardware KVM (for example, it is itself a"
    log "virtual machine without nested virtualization), you can try the"
    log "open-source PVM stack shipped under deploy/pvm/ to turn the current"
    log "guest into a PVM host that provides /dev/kvm to CubeSandbox:"
    log ""
    log "    sudo bash deploy/pvm/pvm_setup.sh"
    log ""
    log "That script will build and install a PVM-enabled host kernel, build a"
    log "matching PVM guest vmlinux, and guide you through the reboot needed to"
    log "switch into the new kernel. After reboot, re-run this installer."
    log ""
    log "WARNING: the open-source kvm-pvm integration is intended for"
    log "development, evaluation and self-built experiments only. It is NOT"
    log "suitable for production workloads -- expect reduced performance,"
    log "limited hardware coverage and no long-term support guarantees."
    die "KVM is not supported or not enabled (/dev/kvm not found)."
  fi

  local mem_total_kb
  mem_total_kb="$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo 2>/dev/null || true)"
  [[ "${mem_total_kb}" =~ ^[0-9]+$ ]] || mem_total_kb=0

  local min_mem_kb=7500000
  if [[ -n "${CUBE_MIN_MEMORY_KB:-}" ]]; then
    if [[ "${CUBE_MIN_MEMORY_KB}" =~ ^[0-9]+$ ]] && [[ "${CUBE_MIN_MEMORY_KB}" -gt 0 ]]; then
      # Enforce that the threshold cannot be lower than the default 8GB (7500000 KB) in the authoritative installer
      if [[ "${CUBE_MIN_MEMORY_KB}" -ge 7500000 ]]; then
        min_mem_kb="${CUBE_MIN_MEMORY_KB}"
      fi
    else
      die "Invalid CUBE_MIN_MEMORY_KB '${CUBE_MIN_MEMORY_KB}' (must be a positive integer greater than 0)."
    fi
  fi

  if [[ "${mem_total_kb}" -lt "${min_mem_kb}" ]]; then
    die "System memory must be at least $((min_mem_kb / 1024 / 1024))GB (found $((mem_total_kb / 1024 / 1024)) GB)."
  fi
}

# Check PVM host consistency: if the kvm_pvm kernel module is loaded,
# CUBE_PVM_ENABLE must be set to 1. Otherwise the installer will use the
# ordinary guest kernel (vmlinux) instead of the PVM-optimized one
# (vmlinux-pvm), which causes VM template creation to fail later with
# minimal error messages.
#
# This check runs after check_hardware_preflight (which validates /dev/kvm)
# and before any filesystem or cgroup checks, so the user gets a clear
# fail-fast message before the installer touches the system.
check_pvm_consistency_preflight() {
  local has_kvm_pvm=0
  if lsmod 2>/dev/null | grep -qE '^kvm_pvm[[:space:]]'; then
    has_kvm_pvm=1
  fi

  # Not a PVM host — nothing to check.
  if [[ "${has_kvm_pvm}" -eq 0 ]]; then
    return 0
  fi

  # PVM host detected, CUBE_PVM_ENABLE is already set correctly.
  if [[ "${CUBE_PVM_ENABLE}" == "1" ]]; then
    log "PVM host detected (kvm_pvm loaded) and CUBE_PVM_ENABLE=1 — proceeding with PVM guest kernel."
    return 0
  fi

  # PVM host detected but CUBE_PVM_ENABLE is NOT set to 1.
  # This is the dangerous case: the installer will use the ordinary guest
  # kernel, and VM template creation will fail later.

  cat >&2 <<'EOF'

╔══════════════════════════════════════════════════════════════════╗
║  [!!] PVM HOST DETECTED -- CUBE_PVM_ENABLE NOT SET             ║
╠══════════════════════════════════════════════════════════════════╣
║                                                                  ║
║  The kvm_pvm kernel module is loaded on this host -- this        ║
║  machine is running as a PVM host.                               ║
║                                                                  ║
║  However, CUBE_PVM_ENABLE is not set to 1. The installer will    ║
║  use the ordinary guest kernel (vmlinux) instead of the PVM-     ║
║  optimized guest kernel (vmlinux-pvm).                           ║
║                                                                  ║
║  [!!] VM template creation will fail with minimal error          ║
║       messages if the wrong guest kernel is used.                ║
║                                                                  ║
║  Solution: re-run with CUBE_PVM_ENABLE=1:                        ║
║                                                                  ║
║    CUBE_PVM_ENABLE=1 ./install.sh                                ║
║                                                                  ║
║  To bypass this check (not recommended):                         ║
║                                                                  ║
║    ONE_CLICK_SKIP_PVM_CHECK=1 ./install.sh                       ║
║                                                                  ║
║  Docs: https://cubesandbox.com/guide/pvm-deploy.html             ║
║                                                                  ║
╚══════════════════════════════════════════════════════════════════╝

EOF

  # Check if the user has explicitly opted to skip this check.
  if [[ "${ONE_CLICK_SKIP_PVM_CHECK:-0}" == "1" ]]; then
    log "ONE_CLICK_SKIP_PVM_CHECK=1 — bypassing PVM consistency check (not recommended)."
    return 0
  fi

  # Non-interactive environment: fail fast with a clear error.
  if [[ ! -t 0 ]]; then
    die "PVM host detected but CUBE_PVM_ENABLE is not 1, and stdin is not a terminal.
Re-run with CUBE_PVM_ENABLE=1 to use the PVM guest kernel, or set
ONE_CLICK_SKIP_PVM_CHECK=1 to bypass this check (not recommended).
See: https://cubesandbox.com/guide/pvm-deploy.html"
  fi

  # Interactive: ask the user to confirm.
  printf '\n%s' "Proceed WITHOUT PVM guest kernel support? This may cause VM template failures. [y/N]: "
  read -r reply
  case "${reply}" in
    [Yy]|[Yy][Ee][Ss])
      log "User acknowledged the risk — proceeding with ordinary guest kernel on PVM host."
      ;;
    *)
      die "Installation aborted. Re-run with CUBE_PVM_ENABLE=1 to use the PVM guest kernel.
See: https://cubesandbox.com/guide/pvm-deploy.html"
      ;;
  esac
}

check_selinux_preflight() {
  local skip="${ONE_CLICK_SKIP_SELINUX_CHECK:-0}"
  validate_bool_01 "${skip}" "ONE_CLICK_SKIP_SELINUX_CHECK"
  if [[ "${skip}" == "1" ]]; then
    log "ONE_CLICK_SKIP_SELINUX_CHECK=1 — skipping host SELinux preflight check."
    return 0
  fi

  local selinux_path="${ONE_CLICK_SELINUX_ENFORCE_PATH:-/sys/fs/selinux/enforce}"
  local enforcing=0 enforce=""

  if [[ -r "${selinux_path}" ]]; then
    read -r enforce < "${selinux_path}" 2>/dev/null || true
    [[ "${enforce}" == "1" ]] && enforcing=1
  elif [[ -z "${ONE_CLICK_SELINUX_ENFORCE_PATH:-}" ]] && command -v getenforce >/dev/null 2>&1; then
    [[ "$(getenforce 2>/dev/null || true)" == "Enforcing" ]] && enforcing=1
  fi

  if [[ "${enforcing}" == "1" ]]; then
    warn "SELinux is in enforcing mode and may block CubeSandbox container bind-mounts or services.
Disabling or relaxing host-wide SELinux reduces system protection; if you have configured compatible SELinux policies, you can keep SELinux enforcing and skip this check."
    die "Host SELinux preflight check failed (SELinux is enforcing).
  Switch SELinux to permissive mode before deploying:
    sudo setenforce 0
    sudo sed -i 's/^SELINUX=enforcing/SELINUX=permissive/' /etc/selinux/config
  Or set ONE_CLICK_SKIP_SELINUX_CHECK=1 (in .env or the environment) to skip this check."
  fi
}

check_cubelet_fs_preflight() {
  local cubelet_dir="/data/cubelet"

  # Walk up to find the nearest existing ancestor so we can query its filesystem.
  # This covers the case where /data/cubelet (or even /data) does not yet exist.
  local check_path="${cubelet_dir}"
  while [[ ! -e "${check_path}" ]]; do
    local parent
    parent="$(dirname "${check_path}")"
    [[ "${parent}" != "${check_path}" ]] || break
    check_path="${parent}"
  done

  local fs_type
  fs_type="$(df -T "${check_path}" 2>/dev/null | awk 'NR==2 {print $2}')"

  if [[ "${fs_type}" == "xfs" ]]; then
    return 0
  fi

  if [[ -d "${cubelet_dir}" ]] && mountpoint -q "${cubelet_dir}" 2>/dev/null; then
    die "/data/cubelet is a mount point but its filesystem type is '${fs_type}' (requires xfs).
  Please format the underlying partition as XFS and remount it at /data/cubelet:
    mkfs.xfs /dev/<your-partition>
    mount /dev/<your-partition> /data/cubelet
  Troubleshooting: https://github.com/TencentCloud/CubeSandbox/issues/311"
  else
    die "The filesystem that will host /data/cubelet is on '${check_path}' (type: ${fs_type:-unknown}), which is not XFS.
  Cube Sandbox requires the /data/cubelet directory to reside on an XFS filesystem.
  Options:
    1. Mount a dedicated XFS-formatted partition at /data/cubelet:
         mkfs.xfs /dev/<your-partition>
         mount /dev/<your-partition> /data/cubelet
    2. Ensure the parent path (${check_path}) itself is on XFS.
  Troubleshooting: https://github.com/TencentCloud/CubeSandbox/issues/311"
  fi
}

# Cubestor caps its local layer with an XFS project quota, which only exists if
# the data disk was mounted with prjquota. This cannot be fixed by remounting,
# so warn during install instead of letting the quota silently go missing at
# first service start. Not fatal: Cubestor still works, just without the cap.
check_cubestor_quota_preflight() {
  local quota_spec="${CUBE_CUBESTOR_LOCAL_QUOTA:-1024G}"
  local local_dir="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
  local quota_mib mountpoint

  [[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] || return 0
  quota_mib="$(cubestor_quota_parse_mib "${quota_spec}")" || return 0

  mountpoint="$(cubestor_quota_mountpoint "${local_dir}")" || true
  [[ -n "${mountpoint}" ]] || return 0
  [[ "$(cubestor_quota_state "${mountpoint}")" == "on" ]] && return 0
  # A bind-mounted subdirectory reports its own TARGET; the mount options live on
  # the backing mount, so resolve that one before printing the hint.
  local backing
  backing="$(findmnt -rn -T "${mountpoint}" -o SOURCE 2>/dev/null | head -1)"
  warn "Cubestor local quota (${quota_spec} -> ${quota_mib}MiB) cannot be enforced: ${mountpoint} is not mounted with prjquota.

  Without it ${local_dir} shares the whole ${backing:-data} filesystem with Cubelet and the JuiceFS cache.
  To enable the cap: add 'prjquota' to the mount options of ${backing:-that filesystem} in /etc/fstab
  (e.g. '${backing:-/dev/<data-disk>} <mountpoint> xfs defaults,noatime,prjquota 0 2'), remount it,
  then restart cube-sandbox-cubestor.service. Set CUBE_CUBESTOR_LOCAL_QUOTA=0 to silence this warning."
}

check_cubestor_preflight() {
  [[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] || return 0
  cubestor_check_kernel_and_ports "${CUBE_CUBESTOR_FRONTEND:-nvme}"
}

check_cubestor_reclaim_preflight() {
  [[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] || return 0
  local raw_low="${CUBE_CUBESTOR_RECLAIM_LOW:-}"
  local raw_high="${CUBE_CUBESTOR_RECLAIM_HIGH:-}"
  local level="${CUBE_CUBESTOR_RECLAIM:-2}"
  local local_dir="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
  [[ -n "${raw_low}" || -n "${raw_high}" ]] || return 0

  local low_mib="" high_mib="" status=0 parsed=""
  if [[ -n "${raw_low}" ]]; then
    status=0
    parsed="$(cubestor_quota_parse_mib "${raw_low}")" || status=$?
    if [[ "${status}" -ne 0 ]]; then
      die "invalid CUBE_CUBESTOR_RECLAIM_LOW='${raw_low}': must be a positive size (e.g. 10G or 10240M; 0 is rejected by cubestord).
  To use cubestord's capacity-based auto defaults, set CUBE_CUBESTOR_RECLAIM_LOW= and CUBE_CUBESTOR_RECLAIM_HIGH= in your bundle .env, or remove them from ${INSTALL_PREFIX}/.one-click.env, and re-run."
    fi
    low_mib="${parsed}"
  fi
  if [[ -n "${raw_high}" ]]; then
    status=0
    parsed="$(cubestor_quota_parse_mib "${raw_high}")" || status=$?
    if [[ "${status}" -ne 0 ]]; then
      die "invalid CUBE_CUBESTOR_RECLAIM_HIGH='${raw_high}': must be a positive size (e.g. 40G or 40960M; 0 is rejected by cubestord).
  To use cubestord's capacity-based auto defaults, set CUBE_CUBESTOR_RECLAIM_LOW= and CUBE_CUBESTOR_RECLAIM_HIGH= in your bundle .env, or remove them from ${INSTALL_PREFIX}/.one-click.env, and re-run."
    fi
    high_mib="${parsed}"
  fi

  if [[ -n "${low_mib}" && -n "${high_mib}" ]] && (( high_mib <= low_mib )); then
    die "CUBE_CUBESTOR_RECLAIM_HIGH (${raw_high}) must be greater than CUBE_CUBESTOR_RECLAIM_LOW (${raw_low}).
  To use cubestord's capacity-based auto defaults, set CUBE_CUBESTOR_RECLAIM_LOW= and CUBE_CUBESTOR_RECLAIM_HIGH= in your bundle .env, or remove them from ${INSTALL_PREFIX}/.one-click.env, and re-run."
  fi

  [[ "${level}" == "2" ]] || return 0

  local low_bytes="" high_bytes="" gib=$((1024 * 1024 * 1024))
  if [[ -n "${low_mib}" ]]; then
    if (( low_mib > 8000000000000 )); then
      die "CUBE_CUBESTOR_RECLAIM_LOW='${raw_low}' overflows supported size range."
    fi
    low_bytes=$(( low_mib * 1024 * 1024 ))
  fi
  if [[ -n "${high_mib}" ]]; then
    if (( high_mib > 8000000000000 )); then
      die "CUBE_CUBESTOR_RECLAIM_HIGH='${raw_high}' overflows supported size range."
    fi
    high_bytes=$(( high_mib * 1024 * 1024 ))
  fi

  # Match cubestord's statvfs(local-dir) check by walking up to the nearest
  # existing path (quota applies on local_dir, not necessarily the mount root).
  local probe="${local_dir}" parent=""
  while [[ ! -e "${probe}" ]]; do
    parent="$(dirname "${probe}")"
    [[ "${parent}" != "${probe}" ]] || break
    probe="${parent}"
  done
  local blocks frsize cap_bytes
  read -r blocks frsize <<<"$(stat -f -c '%b %S' "${probe}" 2>/dev/null || true)"
  if [[ ! "${blocks:-}" =~ ^[0-9]+$ || ! "${frsize:-}" =~ ^[0-9]+$ ]] || (( blocks == 0 || frsize == 0 )); then
    die "could not determine local filesystem capacity for '${probe}' while validating CUBE_CUBESTOR_RECLAIM_LOW='${raw_low}' / CUBE_CUBESTOR_RECLAIM_HIGH='${raw_high}'.
  Check filesystem accessibility, or clear CUBE_CUBESTOR_RECLAIM_LOW= and CUBE_CUBESTOR_RECLAIM_HIGH= in your bundle .env (or remove them from ${INSTALL_PREFIX}/.one-click.env) to use auto defaults."
  fi
  cap_bytes=$(( blocks * frsize ))
  local max_low=$(( cap_bytes / 4 ))
  (( max_low < 1 )) && max_low=1
  # Mirror resolve_watermarks() in Cubestor/src/backend/overlay/reclaim.rs for single-sided overrides.
  if [[ -z "${low_bytes}" ]]; then
    low_bytes=$(( cap_bytes / 10 ))
    (( low_bytes < gib )) && low_bytes="${gib}"
    (( low_bytes > max_low )) && low_bytes="${max_low}"
    if (( low_bytes >= high_bytes )); then
      low_bytes=$(( high_bytes / 2 ))
    fi
  fi
  if [[ -z "${high_bytes}" ]]; then
    if (( low_bytes >= cap_bytes )); then
      die "Cubestor level-2 reclaim requires reclaim-low < reclaim-high < local filesystem capacity.
  Effective values: low=${raw_low} (${low_bytes}B), high=auto, capacity=${cap_bytes}B (path=${probe}).
  Fix: clear CUBE_CUBESTOR_RECLAIM_LOW/HIGH in your bundle .env (or remove them from ${INSTALL_PREFIX}/.one-click.env) to use auto defaults, or set values smaller than capacity."
    elif (( low_bytes >= cap_bytes - low_bytes )); then
      high_bytes=$(( low_bytes + (cap_bytes - low_bytes) / 2 ))
    else
      high_bytes=$(( low_bytes * 2 ))
    fi
  fi
  if (( low_bytes == 0 || high_bytes <= low_bytes )); then
    die "Cubestor reclaim watermarks are invalid (low=${low_bytes}B, high=${high_bytes}B, capacity=${cap_bytes}B on ${probe}).
  Fix CUBE_CUBESTOR_RECLAIM_LOW/HIGH (require 0 < low < high < capacity), or clear them in your bundle .env / ${INSTALL_PREFIX}/.one-click.env to use auto defaults."
  fi
  if (( high_bytes >= cap_bytes )); then
    die "Cubestor level-2 reclaim requires reclaim-low < reclaim-high < local filesystem capacity.
  Effective values: low=${raw_low:-auto} (${low_bytes}B), high=${raw_high:-auto} (${high_bytes}B), capacity=${cap_bytes}B (path=${probe}).
  Note: 100G = 100 GiB (107374182400B), which exceeds an 80G disk or a 100G decimal XFS volume.
  Fix: add these empty overrides to your bundle .env (or remove the lines from ${INSTALL_PREFIX}/.one-click.env) to use auto defaults, then re-run:
    CUBE_CUBESTOR_RECLAIM_LOW=
    CUBE_CUBESTOR_RECLAIM_HIGH=
  Or set explicit values smaller than capacity (e.g. LOW=10G HIGH=30G)."
  fi
}

check_cgroup_cpu_preflight() {
  local cgroot="/sys/fs/cgroup"
  local fstype
  fstype="$(stat -fc %T "${cgroot}" 2>/dev/null || echo unknown)"

  # cgroup v1 systems still work via the v1 handle in cubelet; only validate
  # cgroup v2 hosts here (which is what every recent distro defaults to).
  if [[ "${fstype}" != "cgroup2fs" ]]; then
    return 0
  fi

  local controllers=""
  if [[ -r "${cgroot}/cgroup.controllers" ]]; then
    controllers="$(cat "${cgroot}/cgroup.controllers" 2>/dev/null || true)"
  fi
  if ! grep -qw cpu <<<"${controllers}"; then
    die "Kernel cgroup v2 does not expose the 'cpu' controller (cgroup.controllers='${controllers:-<empty>}').
  cubelet cannot set CPU quotas without it.
  See: https://github.com/TencentCloud/CubeSandbox/issues/366"
  fi

  local subtree=""
  if [[ -r "${cgroot}/cgroup.subtree_control" ]]; then
    subtree="$(cat "${cgroot}/cgroup.subtree_control" 2>/dev/null || true)"
  fi
  if grep -qw cpu <<<"${subtree}"; then
    return 0
  fi

  log "cgroup v2 'cpu' controller not enabled on ${cgroot}/cgroup.subtree_control; trying to enable it"
  if printf '+cpu\n' >"${cgroot}/cgroup.subtree_control" 2>/dev/null; then
    log "enabled '+cpu' on ${cgroot}/cgroup.subtree_control"
    return 0
  fi

  die "Failed to enable the cgroup v2 'cpu' controller on ${cgroot}/cgroup.subtree_control.
  On Ubuntu / Debian this is usually caused by 'multipathd' (or another service) running real-time threads under the root cgroup, which blocks '+cpu' with 'Invalid argument'.
  Quick fix:
    systemctl disable --now multipathd.service multipathd.socket
    echo +cpu > ${cgroot}/cgroup.subtree_control
  Full repro and fix: https://github.com/TencentCloud/CubeSandbox/issues/366"
}

check_bpf_fs_preflight() {
  # Let the regular OS preflight report unsupported non-Linux hosts.
  [[ "$(uname)" == "Linux" ]] || return 0

  local bpf_dir="/sys/fs/bpf"

  if ! grep -qw bpf /proc/filesystems; then
    die "Your kernel does not support the 'bpf' filesystem (eBPF is missing or not enabled).
  Cubelet's embedded network runtime requires eBPF to function properly.
  Please upgrade your kernel or enable CONFIG_BPF_SYSCALL."
  fi

  local bpf_fs_type=""
  if [[ -d "${bpf_dir}" ]]; then
    bpf_fs_type="$(df -T "${bpf_dir}" 2>/dev/null | awk 'NR==2 {print $2}' || true)"
  fi

  if [[ "${bpf_fs_type}" == "bpf" ]]; then
    return 0
  fi

  die "/sys/fs/bpf is not mounted as a bpf filesystem (type: ${bpf_fs_type:-unknown}).
  Cubelet's embedded network runtime requires bpffs for its pinned eBPF maps.
  Troubleshooting: https://github.com/TencentCloud/CubeSandbox/blob/master/docs/guide/troubleshooting/deployment.md#bpffs-is-not-mounted"
}


check_install_preflight() {
  # install.sh itself.
  require_cmd tar
  require_cmd ss
  require_cmd systemctl
  require_cmd flock

  # runtime common helpers used by up/down scripts.
  require_cmd bash
  require_cmd curl
  require_cmd sed
  require_cmd grep
  require_cmd pgrep
  require_cmd date
  # openssl is a hard dependency of cube-egress-prepare.sh, which generates
  # the CubeEgress root CA (ECDSA P-256) at /etc/cube/ca/cube-root-ca.crt.
  # cube-egress runs on both control and compute roles; on minimal/cloud
  # images (e.g. OpenCloudOS 9 minimal) openssl may be absent, causing the
  # service to restart-loop in ExecStartPre and create-from-image to fail
  # when it bakes the CA. The /dev/urandom fallback used for the ops-store
  # signing key below does NOT cover CA generation.
  require_cmd openssl

  if needs_docker_for_install; then
    require_cmd docker
    reject_snap_docker
  fi

  # tencent mirror path may mutate /etc/docker/daemon.json via python3.
  if needs_docker_for_install && [[ "${ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR:-0}" == "1" && -f /etc/docker/daemon.json ]]; then
    require_cmd python3
  fi

  if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
    # control role executes up-with-deps -> up-cube-proxy/up-dns.
    require_cmd ip
    check_proxy_cert_preflight
    check_dns_preflight
  fi
}

select_installed_kernel_vmlinux() {
  local kernel_dir="${INSTALL_PREFIX}/cube-kernel-scf"
  local target="vmlinux-bm"

  if [[ "${CUBE_PVM_ENABLE}" == "1" ]]; then
    target="vmlinux-pvm"
  fi

  ensure_file "${kernel_dir}/${target}"
  ln -sfn "${target}" "${kernel_dir}/vmlinux"
  if [[ "${target}" == "vmlinux-pvm" ]]; then
    log "CUBE_PVM_ENABLE=1, selected PVM guest kernel: ${kernel_dir}/vmlinux -> ${target}"
  else
    log "selected ordinary guest kernel: ${kernel_dir}/vmlinux -> ${target}"
  fi
}

# component_versions root.
COMPONENT_VERSIONS_ROOT="${COMPONENT_VERSIONS_ROOT:-/data/cubelet/root/component_versions}"

# Inventory each present kernel variant by content short-hash.
# Layout: vmlinux-bm|pvm, vmlinux symlink, variant, version=sha256:<64>.
inventory_kernel_content_variants() {
  local src_dir="$1"
  local name="cube-kernel-scf"
  local file variant digest short_key dst tmp parent

  [[ -d "${src_dir}" ]] || return 0

  for variant in bm pvm; do
    file="${src_dir}/vmlinux-${variant}"
    [[ -f "${file}" ]] || continue
    digest="$(file_sha256_hex "${file}")" || die "cannot hash ${file}"
    short_key="sha256-${digest:0:12}"
    dst="${COMPONENT_VERSIONS_ROOT}/${name}/${short_key}"
    if [[ -d "${dst}" ]]; then
      log "inventory skip (exists): ${dst}"
      continue
    fi
    parent="$(dirname "${dst}")"
    mkdir -p "${parent}"
    tmp="${dst}.new.$$"
    rm -rf "${tmp}"
    mkdir -p "${tmp}"
    cp -a "${file}" "${tmp}/vmlinux-${variant}"
    ln -sfn "vmlinux-${variant}" "${tmp}/vmlinux"
    printf '%s\n' "${variant}" > "${tmp}/variant"
    printf 'sha256:%s\n' "${digest}" > "${tmp}/version"
    if [[ -e "${dst}" ]]; then
      rm -rf "${tmp}"
      log "inventory skip (race exists): ${dst}"
      continue
    fi
    mv "${tmp}" "${dst}"
    log "inventory kernel ${variant} -> ${dst}"
  done
}
# Extract "version" under a nested JSON object key (no jq).
_one_click_json_object_version() {
  local file="$1" key="$2"
  local collapsed
  [[ -f "${file}" ]] || return 0
  collapsed="$(tr '\n' ' ' < "${file}" 2>/dev/null || true)"
  [[ -n "${collapsed}" ]] || return 0
  printf '%s' "${collapsed}" | sed -n \
    "s/.*\"${key}\"[[:space:]]*:[[:space:]]*{[^}]*\"version\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" \
    | head -n1
}

_one_click_json_field() {
  local file="$1" parent="$2" field="$3"
  local collapsed
  [[ -f "${file}" ]] || return 0
  collapsed="$(tr '\n' ' ' < "${file}" 2>/dev/null || true)"
  [[ -n "${collapsed}" ]] || return 0
  printf '%s' "${collapsed}" | sed -n \
    "s/.*\"${parent}\"[[:space:]]*:[[:space:]]*{[^}]*\"${field}\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" \
    | head -n1
}

# Resolve inventory version for a package component directory.
_one_click_resolve_component_version() {
  local src="$1"
  local name="$2"
  local json="${src}/version.json"
  local manifest=""
  if [[ -f "${PKG_ROOT}/release-manifest.json" ]]; then
    manifest="${PKG_ROOT}/release-manifest.json"
  elif [[ -f "${SCRIPT_DIR}/release-manifest.json" ]]; then
    manifest="${SCRIPT_DIR}/release-manifest.json"
  fi
  local ver="" key

  if [[ -f "${json}" ]]; then
    case "${name}" in
      cube-shim)
        for key in containerd-shim-cube-rs cube-runtime; do
          ver="$(_one_click_json_object_version "${json}" "${key}")"
          [[ -n "${ver}" ]] && break
        done
        ;;
      cube-image)
        ver="$(_one_click_json_object_version "${json}" "guest-image")"
        ;;
      cube-agent)
        ver="$(_one_click_json_object_version "${json}" "cube-agent")"
        ;;
    esac
  fi

  if [[ -z "${ver}" && -f "${src}/version" ]]; then
    ver="$(tr -d '[:space:]' < "${src}/version" 2>/dev/null || true)"
  fi

  if [[ -z "${ver}" && -f "${manifest}" ]]; then
    case "${name}" in
      cube-shim)
        for key in containerd-shim-cube-rs cube-runtime; do
          ver="$(_one_click_json_object_version "${manifest}" "${key}")"
          [[ -n "${ver}" ]] && break
        done
        ;;
      cube-image)
        ver="$(_one_click_json_field "${manifest}" "guest_image" "version")"
        ;;
      cube-agent)
        ver="$(_one_click_json_object_version "${manifest}" "cube-agent")"
        if [[ -z "${ver}" || "${ver}" == "unknown" ]]; then
          ver="$(_one_click_json_field "${manifest}" "guest_image" "agent_version")"
        fi
        ;;
    esac
  fi

  ver="$(printf '%s' "${ver}" | tr -d '[:space:]')"
  case "${ver}" in
    ""|unknown|UNKNOWN) return 0 ;;
  esac
  if [[ "${ver}" == */* || "${ver}" == *..* ]]; then
    return 0
  fi
  printf '%s\n' "${ver}"
}

# Copy PKG component tree into COMPONENT_VERSIONS_ROOT/<name>/<ver>/ before
# destructive toolbox replace. Same version present → skip. Fail hard on
# unresolved version.
inventory_component_version() {
  local src_dir="$1"
  local name="$2"
  local ver dst tmp parent

  [[ -d "${src_dir}" ]] || return 0

  ver="$(_one_click_resolve_component_version "${src_dir}" "${name}")"
  [[ -n "${ver}" ]] || die "cannot resolve version for ${name} under ${src_dir} (need version.json, version, or release-manifest; unknown forbidden)"

  dst="${COMPONENT_VERSIONS_ROOT}/${name}/${ver}"
  if [[ -d "${dst}" ]]; then
    log "inventory skip (exists): ${dst}"
    return 0
  fi

  parent="$(dirname "${dst}")"
  mkdir -p "${parent}"
  tmp="${dst}.new.$$"
  rm -rf "${tmp}"
  cp -a "${src_dir}" "${tmp}"
  if [[ -e "${dst}" ]]; then
    rm -rf "${tmp}"
    log "inventory skip (race exists): ${dst}"
    return 0
  fi
  mv "${tmp}" "${dst}"
  log "inventory ${src_dir} -> ${dst}"
}

inventory_package_component_versions() {
  local name
  for name in cube-shim cube-image cube-agent; do
    if [[ -d "${PKG_ROOT}/${name}" ]]; then
      inventory_component_version "${PKG_ROOT}/${name}" "${name}"
    fi
  done
  if [[ -d "${PKG_ROOT}/cube-kernel-scf" ]]; then
    inventory_kernel_content_variants "${PKG_ROOT}/cube-kernel-scf"
  fi
}

configure_tencent_docker_mirror() {
  local enable_mirror="${ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR:-0}"
  local mirror_url="${ONE_CLICK_TENCENT_DOCKER_MIRROR_URL:-https://mirror.ccs.tencentyun.com}"
  local daemon_json="/etc/docker/daemon.json"

  if [[ "${enable_mirror}" != "1" ]]; then
    return 0
  fi

  mkdir -p /etc/docker
  if [[ ! -f "${daemon_json}" ]]; then
    cat >"${daemon_json}" <<EOF
{
  "registry-mirrors": [
    "${mirror_url}"
  ]
}
EOF
  else
    require_cmd python3
    python3 - "${daemon_json}" "${mirror_url}" <<'PY'
import json
import sys
from pathlib import Path

daemon_path = Path(sys.argv[1])
mirror = sys.argv[2]
raw = daemon_path.read_text(encoding="utf-8").strip()
data = json.loads(raw) if raw else {}
mirrors = data.get("registry-mirrors", [])
if isinstance(mirrors, str):
    mirrors = [mirrors]
elif not isinstance(mirrors, list):
    mirrors = []
if mirror not in mirrors:
    mirrors.append(mirror)
data["registry-mirrors"] = mirrors
daemon_path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
PY
  fi

  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload || true
    systemctl restart docker || die "failed to restart docker"
  else
    service docker restart || die "failed to restart docker"
  fi
}

systemd_target_for_role() {
  local role="$1"
  case "${role}" in
    control)
      printf '%s\n' "cube-sandbox-control.target"
      ;;
    compute)
      printf '%s\n' "cube-sandbox-compute.target"
      ;;
    *)
      die "unsupported role for systemd target: ${role}"
      ;;
  esac
}

stop_existing_systemd_deployment() {
  # PartOf= should cascade the stop, but units stuck in `failed`/`activating`
  # (e.g. egress-net waiting for cube-dev) are not always cleaned up.
  #
  # So we belt-and-suspenders explicitly stop every cube-sandbox-*
  # service afterwards, which both forces failed units back to inactive
  # and guarantees the next `enable --now <target>` actually re-runs
  # ExecStart instead of returning a "no-op, already active" exit 0.
  #
  CUBESTOR_WAS_ACTIVE=0
  CUBESTOR_WAS_ENABLED=0
  if systemctl is-active --quiet cube-sandbox-cubestor.service 2>/dev/null; then
    CUBESTOR_WAS_ACTIVE=1
  fi
  if systemctl is-enabled --quiet cube-sandbox-cubestor.service 2>/dev/null; then
    CUBESTOR_WAS_ENABLED=1
  fi
  if [[ "${CUBESTOR_WAS_ACTIVE}" == "1" && "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" && "${CUBE_CUBESTOR_FRONTEND:-nvme}" == "nbd" ]]; then
    log "WARNING: stopping cube-sandbox-cubestor.service in NBD mode drops active NBD connections; drain running sandboxes before upgrading"
  fi
  systemctl disable --now \
    cube-sandbox-control.target \
    cube-sandbox-compute.target >/dev/null 2>&1 || true
  systemctl reset-failed 'cube-sandbox-*.service' >/dev/null 2>&1 || true
  systemctl list-units --plain --no-legend --all 'cube-sandbox-*.service' 2>/dev/null |
    awk '{print $1}' |
    while read -r unit; do
      # The operator stops the removed CubeS3lvol unit; never stop it here.
      # The removal gate owns the refusal.
      [[ "${unit}" == "cube-sandbox-s3lvol.service" ]] && continue
      systemctl stop "${unit}" >/dev/null 2>&1 || true
    done
}

stop_existing_legacy_deployment() {
  # Legacy bridge for upgrading pre-systemd one-click installs.
  # New installs are systemd-only; this path only stops old nohup/pidfile deployments
  # before the install root is replaced.
  local installed_role="$1"
  local legacy_stop_script=""

  if [[ "${installed_role}" == "compute" && -x "${INSTALL_PREFIX}/scripts/one-click/down-compute.sh" ]]; then
    legacy_stop_script="${INSTALL_PREFIX}/scripts/one-click/down-compute.sh"
  elif [[ -x "${INSTALL_PREFIX}/scripts/one-click/down-with-deps.sh" ]]; then
    legacy_stop_script="${INSTALL_PREFIX}/scripts/one-click/down-with-deps.sh"
  fi

  if [[ -n "${legacy_stop_script}" ]]; then
    log "stopping legacy pre-systemd deployment under ${INSTALL_PREFIX}"
    "${legacy_stop_script}" || true
  fi
}

remove_obsolete_network_agent_unit() {
  local unit="cube-sandbox-network-agent.service"
  systemctl disable --now "${unit}" >/dev/null 2>&1 || true
  rm -f "/etc/systemd/system/${unit}"
  rm -f "/etc/systemd/system/cube-sandbox-control.target.wants/${unit}"
  rm -f "/etc/systemd/system/cube-sandbox-compute.target.wants/${unit}"
  systemctl daemon-reload >/dev/null 2>&1 || true
  systemctl reset-failed "${unit}" >/dev/null 2>&1 || true
}

# The TC unit was renamed to cube-sandbox-cube-templatecenter.service to match
# the cube-templatecenter naming used by the image and the Helm chart. Remove
# the pre-rename unit so an upgrade does not leave two units managing the same
# process.
remove_obsolete_templatecenter_unit() {
  local unit="cube-sandbox-cubetemplatecenter.service"
  systemctl disable --now "${unit}" >/dev/null 2>&1 || true
  rm -f "/etc/systemd/system/${unit}"
  rm -f "/etc/systemd/system/cube-sandbox-control.target.wants/${unit}"
  rm -f "/etc/systemd/system/cube-sandbox-compute.target.wants/${unit}"
  systemctl daemon-reload >/dev/null 2>&1 || true
  systemctl reset-failed "${unit}" >/dev/null 2>&1 || true
}

# Ship host logrotate policies. Keep this unconditional: the
# default one-click machine is a control+compute node, and
# cube-sandbox-control.target also starts cubelet, so control-role nodes can
# write these logs too. Soft-fail: never block the role target.
install_cubeshim_logrotate() {
  local install_script="${INSTALL_PREFIX}/scripts/logrotate/install-logrotate.sh"
  if [[ ! -f "${install_script}" ]]; then
    log "WARN: logrotate installer missing (${install_script}); skipping"
    return 0
  fi
  bash "${install_script}" \
    || log "WARN: host log rotation was not installed; continuing without it"
}

install_systemd_units() {
  local install_units_script="${INSTALL_PREFIX}/scripts/systemd/install-units.sh"
  ensure_file "${install_units_script}"
  remove_obsolete_network_agent_unit
  remove_obsolete_templatecenter_unit
  local unit=cube-sandbox-cube-lifecycle-manager.service
  if [[ -e "/etc/systemd/system/${unit}" || -L "/etc/systemd/system/${unit}" ]]; then
    systemctl disable "${unit}"
    rm -f "/etc/systemd/system/${unit}"
  fi
  rm -f "/etc/systemd/system/cube-sandbox-control.target.wants/${unit}"
  "${install_units_script}"
}

start_systemd_target() {
  local target
  target="$(systemd_target_for_role "${DEPLOY_ROLE}")"
  systemctl disable --now \
    cube-sandbox-control.target \
    cube-sandbox-compute.target >/dev/null 2>&1 || true

  check_retired_executor_absent

  # JuiceFS is enabled explicitly by scripts/cube-jfs/mount.sh, not merely by
  # setting ONE_CLICK_ENABLE_JFS=1 during installation. Its unit enablement
  # survives package upgrades, however, so an install with JFS disabled must
  # remove stale target Wants= links instead of starting an old client at boot.
  if [[ "${ONE_CLICK_ENABLE_JFS}" != "1" ]]; then
    systemctl disable --now cube-sandbox-jfs.service >/dev/null 2>&1 || true
    systemctl reset-failed cube-sandbox-jfs.service >/dev/null 2>&1 || true
  fi

  # Start Cubestor before the role target when it is enabled.
  if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" != "1" ]]; then
    systemctl disable --now cube-sandbox-cubestor.service >/dev/null 2>&1 || true
    systemctl reset-failed cube-sandbox-cubestor.service >/dev/null 2>&1 || true
  else
    cubestor_bringup_ok=1
    if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
      if [[ "${CUBE_SANDBOX_MINIO_ENABLED:-0}" == "1" ]]; then
        log "starting bundled MinIO before Cubestor initialization"
        systemctl start cube-sandbox-minio.service || cubestor_bringup_ok=0
        if [[ "${cubestor_bringup_ok}" == "1" ]]; then
          ONE_CLICK_RUNTIME_ENV_FILE="${RUNTIME_ENV_FILE}" \
            bash "${INSTALL_PREFIX}/scripts/systemd/minio-postcheck.sh" || cubestor_bringup_ok=0
        fi
      fi
      if [[ "${cubestor_bringup_ok}" == "1" ]]; then
        log "initializing Cubestor JuiceFS volume (control node)"
        bash "${INSTALL_PREFIX}/scripts/cubestor/init.sh" || cubestor_bringup_ok=0
      fi
    fi
    if [[ "${cubestor_bringup_ok}" == "1" ]]; then
      log "starting Cubestor data plane (cube-sandbox-cubestor.service, frontend=${CUBE_CUBESTOR_FRONTEND:-nvme})"
      systemctl enable cube-sandbox-cubestor.service >/dev/null 2>&1 || true
      systemctl restart cube-sandbox-cubestor.service || cubestor_bringup_ok=0
    fi
    if [[ "${cubestor_bringup_ok}" != "1" ]]; then
      CUBESTOR_START_RC=1
      log "WARNING: Cubestor did not start. The rest of this node is still starting."
      log "  journalctl -u cube-sandbox-cubestor.service -n 100 --no-pager"
      log "  sudo ${INSTALL_PREFIX}/scripts/cubestor/enable.sh"
    fi
  fi

  # CubeTemplateCenter is part of the default control-plane stack (CubeMaster
  # has no in-process build fallback). The control target's Wants= already
  # pulls it up; the explicit enable creates the .wants symlink so the unit
  # also reports is-enabled for quickcheck and boot audits.
  if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
    systemctl enable cube-sandbox-cube-templatecenter.service >/dev/null 2>&1 \
      || log "WARN: could not enable cube-sandbox-cube-templatecenter.service"
  fi

  systemctl enable --now "${target}"
}

# When external MySQL/Redis is configured, mask the local container systemd
# services so the control target never starts (or restarts) them. The target
# only `Wants` these units, so masking is non-fatal for the rest of the stack.
# Must run after install_systemd_units (units installed + daemon-reload) and
# before start_systemd_target.
#
# install-units.sh installs every unit as a *regular file* under
# /etc/systemd/system. A plain `systemctl mask` cannot overlay its /dev/null
# symlink on top of an existing regular file -- it fails with
# "File ... already exists". The previous implementation swallowed that error,
# so the unit only *appeared* masked and was actually left merely "disabled".
# A disabled-but-present unit is still pulled in by the target's Wants=, so the
# local mysql/redis units would start, their ExecStartPost would wait ~60-80s on
# a container that (correctly) was never started, fail, and Restart=on-failure
# loop -- stalling `systemctl enable --now <target>` for many minutes.
# We therefore remove the installed file first so mask can create a *persistent*
# /dev/null override; a later switch back to local re-installs the real file via
# install-units.sh, whose `install` call replaces the /dev/null mask symlink with
# the real unit (unlink + create, not an atomic rename).
mask_local_dep_service() {
  local unit="$1"
  local unit_dir="${ONE_CLICK_SYSTEMD_UNIT_INSTALL_DIR:-/etc/systemd/system}"
  systemctl stop "${unit}" >/dev/null 2>&1 || true
  # Removing the unit file is the primary safeguard; mask is belt-and-suspenders.
  # Keep this tolerant under `set -e` so a rare failure here (e.g. a stray
  # directory left at the path) warns rather than aborting the whole install.
  rm -f "${unit_dir}/${unit}" || true
  if ! systemctl mask "${unit}" >/dev/null 2>&1; then
    # The unit file is already gone, so the target's Wants= just resolves to a
    # missing unit and nothing starts now. The only residual risk is that the
    # mask did not persist, so a later install_systemd_units run could restore it.
    log "WARNING: removed ${unit} but failed to persist its mask; a later re-install may restore it"
  fi
}

mask_external_dep_services() {
  if one_click_skip_local_mysql; then
    if [[ -n "${CUBE_EXTERNAL_POSTGRES_HOST}" ]]; then
      log "masking local MySQL service (external PostgreSQL at ${CUBE_EXTERNAL_POSTGRES_HOST} in use)"
    else
      log "masking local MySQL service (external MySQL at ${CUBE_EXTERNAL_MYSQL_HOST} in use)"
    fi
    mask_local_dep_service cube-sandbox-mysql.service
  else
    # Re-enable in case a previous install masked it and the user switched back.
    systemctl unmask cube-sandbox-mysql.service >/dev/null 2>&1 || true
  fi

  if [[ -n "${CUBE_EXTERNAL_REDIS_CLUSTER_NODES:-}" || -n "${CUBE_EXTERNAL_REDIS_HOST}" || -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" ]]; then
    if [[ -n "${CUBE_EXTERNAL_REDIS_MASTER_NAME}" ]]; then
      log "masking local Redis service (external Redis Sentinel master=${CUBE_EXTERNAL_REDIS_MASTER_NAME} in use)"
    else
      log "masking local Redis service (external Redis at ${CUBE_EXTERNAL_REDIS_HOST} in use)"
    fi
    mask_local_dep_service cube-sandbox-redis.service
  else
    systemctl unmask cube-sandbox-redis.service >/dev/null 2>&1 || true
  fi

  if [[ "${CUBE_SANDBOX_MINIO_ENABLED}" != "1" || "${DEPLOY_ROLE}" == "compute" ]]; then
    if [[ "${DEPLOY_ROLE}" == "compute" ]]; then
      log "masking local MinIO service (compute role does not run MinIO)"
    else
      log "masking local MinIO service (CUBE_SANDBOX_MINIO_ENABLED=${CUBE_SANDBOX_MINIO_ENABLED})"
    fi
    mask_local_dep_service cube-sandbox-minio.service
  else
    systemctl unmask cube-sandbox-minio.service >/dev/null 2>&1 || true
  fi

  systemctl daemon-reload >/dev/null 2>&1 || true
}

# Run critical preflight checks that do not depend on dependency installation first
# to ensure we fail fast before installing or modifying any local system packages.
check_hardware_preflight
check_pvm_consistency_preflight
check_selinux_preflight
check_cubelet_fs_preflight
check_cgroup_cpu_preflight
check_bpf_fs_preflight
check_glibc_preflight
check_compute_control_plane_preflight
warn_compute_s3_missing

CUBE_SANDBOX_NODE_IP="$(detect_node_ip)"
export CUBE_SANDBOX_NODE_IP
log "using node IP: ${CUBE_SANDBOX_NODE_IP}"
ensure_local_idle_credentials "${DEPLOY_ROLE}"
validate_idle_host_credentials "${DEPLOY_ROLE}"

# fs blob backend: fill a node-reachable CubeOps URL and a durable signing key.
# Default backend remains s3; this only runs when the operator opts in.
CUBE_ARTIFACT_STORE_BACKEND="${CUBE_ARTIFACT_STORE_BACKEND:-s3}"
CUBE_OPS_STORE_BACKEND="${CUBE_OPS_STORE_BACKEND:-s3}"
if [[ "${CUBE_OPS_STORE_BACKEND}" == "fs" ]]; then
  if [[ -z "${CUBE_OPS_STORE_FS_PUBLIC_URL:-}" ]]; then
    CUBE_OPS_STORE_FS_PUBLIC_URL="http://${CUBE_SANDBOX_NODE_IP}:3010"
  fi
  if [[ -z "${CUBE_OPS_STORE_FS_SIGNING_KEY:-}" ]]; then
    if command -v openssl >/dev/null 2>&1; then
      CUBE_OPS_STORE_FS_SIGNING_KEY="$(openssl rand -hex 32)"
    else
      CUBE_OPS_STORE_FS_SIGNING_KEY="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    fi
  fi
  export CUBE_OPS_STORE_FS_PUBLIC_URL CUBE_OPS_STORE_FS_SIGNING_KEY
fi
export CUBE_ARTIFACT_STORE_BACKEND CUBE_OPS_STORE_BACKEND
fill_s3_from_local_minio
validate_s3_addressing_endpoints
CUBE_SANDBOX_ETH_NAME="${CUBE_SANDBOX_ETH_NAME:-$(detect_primary_interface || true)}"
if [[ -n "${CUBE_SANDBOX_ETH_NAME}" ]]; then
  export CUBE_SANDBOX_ETH_NAME
  log "using primary network interface: ${CUBE_SANDBOX_ETH_NAME}"
else
  log "primary network interface not detected; keeping packaged Cubelet eth_name"
fi

# Validate the effective cubevs CIDR before installing packages or replacing
# the existing deployment. If unset, use CubeSandbox's fixed packaged default.
CUBE_SANDBOX_NETWORK_CIDR="${CUBE_SANDBOX_NETWORK_CIDR:-}"
CUBE_SANDBOX_CUBE_ROUTER_ENABLE="${CUBE_SANDBOX_CUBE_ROUTER_ENABLE:-0}"
validate_bool_01 "${CUBE_SANDBOX_CUBE_ROUTER_ENABLE}" "CUBE_SANDBOX_CUBE_ROUTER_ENABLE"
CUBE_SANDBOX_CUBE_ROUTER_CIDR="${CUBE_SANDBOX_CUBE_ROUTER_CIDR:-}"
# On upgrade the CIDR is the cluster's own (preserved from the old install);
# its existing cubevs bridge/route would self-trigger the host-conflict scan,
# so skip conflict detection (format validation still runs) while still
# honoring an explicit user bypass flag.
cidr_skip_conflict=0
if [[ "${INSTALL_MODE}" == "upgrade" || "${CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK:-0}" == "1" ]]; then
  cidr_skip_conflict=1
fi
if [[ -n "${CUBE_SANDBOX_NETWORK_CIDR}" ]]; then
  check_cidr_preflight "${CUBE_SANDBOX_NETWORK_CIDR}" "${cidr_skip_conflict}" "CUBE_SANDBOX_NETWORK_CIDR" 24 16
  export CUBE_SANDBOX_NETWORK_CIDR
else
  check_cidr_preflight "192.168.0.0/18" "${cidr_skip_conflict}" "default CubeSandbox network CIDR" 24 16
fi
if [[ "${CUBE_SANDBOX_CUBE_ROUTER_ENABLE}" == "1" && -n "${CUBE_SANDBOX_CUBE_ROUTER_CIDR}" ]]; then
  check_cidr_preflight "${CUBE_SANDBOX_CUBE_ROUTER_CIDR}" "${cidr_skip_conflict}" "CUBE_SANDBOX_CUBE_ROUTER_CIDR" 30 16
  export CUBE_SANDBOX_CUBE_ROUTER_CIDR
fi
export CUBE_SANDBOX_CUBE_ROUTER_ENABLE

install_required_dependencies
check_install_preflight
check_retired_executor_absent
warn_default_external_credentials
check_external_deps_preflight
if needs_docker_for_install; then
  configure_tencent_docker_mirror
fi

ensure_file "${PACKAGE_TAR}"
validate_declared_release_manifest "${SCRIPT_DIR}"

log "extracting package ${PACKAGE_TAR}"
tar -xzf "${PACKAGE_TAR}" -C "${WORK_DIR}"
PKG_ROOT="${WORK_DIR}/sandbox-package"
if [[ ! -d "${PKG_ROOT}" ]]; then
	# PACKAGE_TAR pointed at the OUTER release bundle
	# (cube-sandbox-one-click-*.tar.gz), which nests the real package at
	# <bundle>/assets/package/sandbox-package.tar.gz. Descend into it
	# transparently instead of dying with a confusing
	# "required directory not found: .../sandbox-package".
	inner_tar="$(find "${WORK_DIR}" -maxdepth 4 -path '*/assets/package/sandbox-package.tar.gz' -print -quit 2>/dev/null || true)"
	if [[ -n "${inner_tar}" ]]; then
		log "outer release bundle detected; extracting nested package ${inner_tar}"
		tar -xzf "${inner_tar}" -C "${WORK_DIR}"
	fi
fi
ensure_dir "${PKG_ROOT}"
[[ ! -e "${PKG_ROOT}/systemd/cube-sandbox-cube-lifecycle-manager.service" ]] || die "release package contains a retired executor; install matching components together"
validate_cubelet_cow_startup_deps "${PKG_ROOT}/Cubelet/config/config.toml"
CUBE_EGRESS_ADMIN_PORT="${CUBE_EGRESS_ADMIN_PORT:-9091}"
case "${CUBE_EGRESS_ADMIN_PORT}" in
  *[!0-9]*|"")
    die "invalid CUBE_EGRESS_ADMIN_PORT: ${CUBE_EGRESS_ADMIN_PORT}"
    ;;
esac

# JuiceFS is configured after installation with the public init/mount scripts.
# Persisting the switch and client settings here makes the same .env usable for
# control and compute installations without enabling the mount prematurely.
ONE_CLICK_ENABLE_JFS="${ONE_CLICK_ENABLE_JFS:-0}"
case "${ONE_CLICK_ENABLE_JFS}" in
  0|1) ;;
  *) die "ONE_CLICK_ENABLE_JFS must be 0 or 1 (got: '${ONE_CLICK_ENABLE_JFS}')" ;;
esac
CUBE_JFS_META_URL="${CUBE_JFS_META_URL:-}"
CUBE_JFS_META_PASSWORD="${CUBE_JFS_META_PASSWORD:-}"
CUBE_JFS_VOLUME_NAME="${CUBE_JFS_VOLUME_NAME:-cube}"
CUBE_JFS_STORAGE="${CUBE_JFS_STORAGE:-s3}"
CUBE_JFS_BUCKET="${CUBE_JFS_BUCKET:-}"
CUBE_JFS_ACCESS_KEY="${CUBE_JFS_ACCESS_KEY:-}"
CUBE_JFS_SECRET_KEY="${CUBE_JFS_SECRET_KEY:-}"
# JuiceFS client image resolution:
#   1. CUBE_JFS_IMAGE (explicit operator override)
#   2. MIRROR=cn  -> cube-sandbox-cn.tencentcloudcr.com
#   3. default    -> cube-sandbox-int.tencentcloudcr.com
# MIRROR is validated further down; use the tolerant form here so a bad value
# still reaches that check instead of silently selecting int.
CUBE_JFS_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
CUBE_JFS_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
if [[ -n "${CUBE_JFS_IMAGE:-}" ]]; then
  :
elif [[ "${MIRROR:-}" == "cn" ]]; then
  CUBE_JFS_IMAGE="${CUBE_JFS_IMAGE_CN_DEFAULT}"
else
  CUBE_JFS_IMAGE="${CUBE_JFS_IMAGE_INT_DEFAULT}"
fi
CUBE_JFS_CONTAINER_NAME="${CUBE_JFS_CONTAINER_NAME:-cube-sandbox-jfs}"
CUBE_JFS_MOUNT_PATH="${CUBE_JFS_MOUNT_PATH:-/data/cubelet/storage/jfs}"
CUBE_JFS_ROOT="${CUBE_JFS_ROOT:-.}"
CUBE_JFS_CACHE_DIR="${CUBE_JFS_CACHE_DIR:-/data/cubelet/jfs-cache}"
CUBE_JFS_CACHE_SIZE_MB="${CUBE_JFS_CACHE_SIZE_MB:-102400}"
CUBE_JFS_MOUNT_OPTS="${CUBE_JFS_MOUNT_OPTS:---writeback}"
# Volume-level layout, fixed at format time: `juicefs mount` takes both from the
# volume metadata, so they cannot be set as mount options.
CUBE_JFS_BLOCK_SIZE="${CUBE_JFS_BLOCK_SIZE:-1M}"
CUBE_JFS_COMPRESS="${CUBE_JFS_COMPRESS:-lz4}"
if [[ "${ONE_CLICK_ENABLE_JFS}" == "1" && -z "${CUBE_JFS_META_URL}" ]]; then
  if [[ "${DEPLOY_ROLE}" == "compute" && -n "${ONE_CLICK_CONTROL_PLANE_IP:-}" ]]; then
    CUBE_JFS_META_URL="redis://${ONE_CLICK_CONTROL_PLANE_IP}:6380/0"
    log "derived CUBE_JFS_META_URL from ONE_CLICK_CONTROL_PLANE_IP"
  elif [[ "${DEPLOY_ROLE}" != "compute" && -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
    CUBE_JFS_META_URL="redis://${CUBE_SANDBOX_NODE_IP}:6380/0"
    log "derived CUBE_JFS_META_URL from CUBE_SANDBOX_NODE_IP"
  fi
fi
if [[ "${ONE_CLICK_ENABLE_JFS}" == "1" && -z "${CUBE_JFS_BUCKET}" && "${DEPLOY_ROLE}" != "compute" \
    && "${CUBE_SANDBOX_MINIO_ENABLED:-0}" == "1" && -n "${CUBE_S3_ENDPOINT:-}" ]]; then
  CUBE_JFS_BUCKET="${CUBE_S3_ENDPOINT%/}/cube-jfs"
  log "derived CUBE_JFS_BUCKET from bundled MinIO endpoint"
fi
if [[ "${ONE_CLICK_ENABLE_JFS}" == "1" && -z "${CUBE_JFS_META_URL}" ]]; then
  die "CUBE_JFS_META_URL is required when JuiceFS is enabled and no node/control-plane IP is available"
fi
if [[ "${ONE_CLICK_ENABLE_JFS}" == "1" && -n "${CUBE_JFS_META_PASSWORD}" \
    && "${CUBE_JFS_META_URL}" =~ ^[A-Za-z][A-Za-z0-9+.-]*://[^/@]*:[^/@]+@ ]]; then
  die "do not set both CUBE_JFS_META_PASSWORD and a password in CUBE_JFS_META_URL"
fi
if [[ "${ONE_CLICK_ENABLE_JFS}" == "1" && "${DEPLOY_ROLE}" != "compute" && -z "${CUBE_JFS_BUCKET}" ]]; then
  die "CUBE_JFS_BUCKET is required when JuiceFS is enabled"
fi
# Cubestor uses an independent JuiceFS volume only as its shared layer.
ONE_CLICK_ENABLE_CUBESTOR="${ONE_CLICK_ENABLE_CUBESTOR:-1}"
case "${ONE_CLICK_ENABLE_CUBESTOR}" in
  0|1) ;;
  *) die "ONE_CLICK_ENABLE_CUBESTOR must be 0 or 1 (got: '${ONE_CLICK_ENABLE_CUBESTOR}')" ;;
esac
CUBE_CUBESTOR_META_URL="${CUBE_CUBESTOR_META_URL:-}"
# Empty stays empty. The built-in Redis password is filled only when this
# installer derives redis://<this-node-or-control-plane>:6381/0.
CUBE_CUBESTOR_META_PASSWORD="${CUBE_CUBESTOR_META_PASSWORD:-}"
CUBE_CUBESTOR_VOLUME_NAME="${CUBE_CUBESTOR_VOLUME_NAME:-cubestor}"
CUBE_CUBESTOR_STORAGE="${CUBE_CUBESTOR_STORAGE:-s3}"
CUBE_CUBESTOR_BUCKET="${CUBE_CUBESTOR_BUCKET:-}"
CUBE_CUBESTOR_ACCESS_KEY="${CUBE_CUBESTOR_ACCESS_KEY:-}"
CUBE_CUBESTOR_SECRET_KEY="${CUBE_CUBESTOR_SECRET_KEY:-}"
CUBE_CUBESTOR_JFS_IMAGE="${CUBE_CUBESTOR_JFS_IMAGE:-${CUBE_JFS_IMAGE}}"
CUBE_CUBESTOR_JFS_CONTAINER_NAME="${CUBE_CUBESTOR_JFS_CONTAINER_NAME:-cube-sandbox-cubestor-jfs}"
CUBE_CUBESTOR_SHARE_DIR="${CUBE_CUBESTOR_SHARE_DIR:-/data/cubelet/storage/cubestor/share}"
CUBE_CUBESTOR_LOCAL_DIR="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
# Local-layer cap enforced with an XFS project quota (see scripts/common/
# cubestor_quota.sh). Kept as a size string because 20G/20480M/20GiB are all
# accepted and normalised at apply time.
CUBE_CUBESTOR_LOCAL_QUOTA="${CUBE_CUBESTOR_LOCAL_QUOTA:-1024G}"
CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID="${CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID:-4242}"
# Empty means "keep the unit's LimitNOFILE=524288:infinity default", so an unset
# value never tightens the limit an operator already relies on.
CUBE_CUBESTOR_MAX_OPEN_FILES="${CUBE_CUBESTOR_MAX_OPEN_FILES:-}"
CUBE_CUBESTOR_CACHE_DIR="${CUBE_CUBESTOR_CACHE_DIR:-/data/cubelet/cubestor-jfs-cache}"
CUBE_CUBESTOR_CACHE_SIZE_MB="${CUBE_CUBESTOR_CACHE_SIZE_MB:-102400}"
CUBE_CUBESTOR_MOUNT_OPTS="${CUBE_CUBESTOR_MOUNT_OPTS:---writeback=false}"
CUBE_CUBESTOR_FRONTEND="${CUBE_CUBESTOR_FRONTEND:-nvme}"
case "${CUBE_CUBESTOR_FRONTEND}" in
  nbd|nvme|ublk) ;;
  *) die "CUBE_CUBESTOR_FRONTEND must be nvme, nbd, or ublk (got: '${CUBE_CUBESTOR_FRONTEND}')" ;;
esac
CUBE_CUBESTOR_IO_QUEUES="${CUBE_CUBESTOR_IO_QUEUES:-${CUBE_CUBESTOR_NVME_IO_QUEUES:-4}}"
[[ "${CUBE_CUBESTOR_IO_QUEUES}" =~ ^[1-9][0-9]*$ ]] \
  && (( CUBE_CUBESTOR_IO_QUEUES <= 128 )) \
  || die "CUBE_CUBESTOR_IO_QUEUES must be an integer in 1..=128 (got: '${CUBE_CUBESTOR_IO_QUEUES}')"
CUBE_CUBESTOR_NVME_PORT="${CUBE_CUBESTOR_NVME_PORT:-4420}"
CUBE_CUBESTOR_NBD_PORT="${CUBE_CUBESTOR_NBD_PORT:-10809}"
CUBE_CUBESTOR_UBLK_PORT="${CUBE_CUBESTOR_UBLK_PORT:-10810}"
CUBE_CUBESTOR_THREADS="${CUBE_CUBESTOR_THREADS:-}"
if [[ -n "${CUBE_CUBESTOR_THREADS}" ]]; then
  [[ "${CUBE_CUBESTOR_THREADS}" =~ ^[1-9][0-9]*$ ]] \
    || die "CUBE_CUBESTOR_THREADS must be a positive integer (got: '${CUBE_CUBESTOR_THREADS}')"
fi
CUBE_CUBESTOR_LOG_LEVEL="${CUBE_CUBESTOR_LOG_LEVEL:-info}"
CUBE_CUBESTOR_CONTROL_SOCKET="${CUBE_CUBESTOR_CONTROL_SOCKET:-/run/cubestor/cubestord.ctl}"
CUBE_CUBESTOR_CUBESTORCLI_PATH="${CUBE_CUBESTOR_CUBESTORCLI_PATH:-/usr/local/bin/cubestorcli}"
# cubestord container image. Resolution priority mirrors CUBE_JFS_IMAGE /
# cube-proxy / cube-egress:
#   1. explicit custom CUBE_CUBESTOR_CUBESTORD_IMAGE
#   2. MIRROR=cn -> cube-sandbox-cn.tencentcloudcr.com
#   3. default   -> cube-sandbox-int.tencentcloudcr.com
CUBE_CUBESTOR_CUBESTORD_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord:v1.0.0-rc2"
CUBE_CUBESTOR_CUBESTORD_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cubestord:v1.0.0-rc2"
if [[ -z "${CUBE_CUBESTOR_CUBESTORD_IMAGE:-}" ]]; then
  if [[ "${MIRROR:-}" == "cn" ]]; then
    CUBE_CUBESTOR_CUBESTORD_IMAGE="${CUBE_CUBESTOR_CUBESTORD_IMAGE_CN_DEFAULT}"
  else
    CUBE_CUBESTOR_CUBESTORD_IMAGE="${CUBE_CUBESTOR_CUBESTORD_IMAGE_INT_DEFAULT}"
  fi
elif [[ "${MIRROR:-}" == "cn" && "${CUBE_CUBESTOR_CUBESTORD_IMAGE}" == "${CUBE_CUBESTOR_CUBESTORD_IMAGE_INT_DEFAULT}" ]]; then
  CUBE_CUBESTOR_CUBESTORD_IMAGE="${CUBE_CUBESTOR_CUBESTORD_IMAGE_CN_DEFAULT}"
fi
CUBE_CUBESTOR_CUBESTORD_CONTAINER_NAME="${CUBE_CUBESTOR_CUBESTORD_CONTAINER_NAME:-cube-sandbox-cubestord}"
CUBE_CUBESTOR_VERIFY_CRC="${CUBE_CUBESTOR_VERIFY_CRC:-false}"
case "${CUBE_CUBESTOR_VERIFY_CRC}" in
  true|false|1|0) ;;
  *) die "CUBE_CUBESTOR_VERIFY_CRC must be true, false, 1, or 0 (got: '${CUBE_CUBESTOR_VERIFY_CRC}')" ;;
esac
CUBE_CUBESTOR_VERIFY_POLICY="${CUBE_CUBESTOR_VERIFY_POLICY:-abort}"
case "${CUBE_CUBESTOR_VERIFY_POLICY}" in
  off|warn|error|abort|fence) ;;
  *) die "CUBE_CUBESTOR_VERIFY_POLICY must be off, warn, error, abort, or fence (got: '${CUBE_CUBESTOR_VERIFY_POLICY}')" ;;
esac
CUBE_CUBESTOR_NBDS_MAX="${CUBE_CUBESTOR_NBDS_MAX:-1000}"
[[ "${CUBE_CUBESTOR_NBDS_MAX}" =~ ^[1-9][0-9]*$ ]] || die "CUBE_CUBESTOR_NBDS_MAX must be a positive integer (got: '${CUBE_CUBESTOR_NBDS_MAX}')"
CUBE_CUBESTOR_NBD_MAX_PART="${CUBE_CUBESTOR_NBD_MAX_PART:-15}"
[[ "${CUBE_CUBESTOR_NBD_MAX_PART}" =~ ^[0-9]+$ ]] || die "CUBE_CUBESTOR_NBD_MAX_PART must be a non-negative integer (got: '${CUBE_CUBESTOR_NBD_MAX_PART}')"
CUBE_CUBESTOR_UBLKS_MAX="${CUBE_CUBESTOR_UBLKS_MAX:-10240}"
[[ "${CUBE_CUBESTOR_UBLKS_MAX}" =~ ^[1-9][0-9]*$ ]] || die "CUBE_CUBESTOR_UBLKS_MAX must be a positive integer (got: '${CUBE_CUBESTOR_UBLKS_MAX}')"
# Reclaim defaults to level 2 so a busy node evicts synced local copies once
# free space drops below RECLAIM_LOW instead of growing until the disk fills.
# Watermarks stay unset on fresh installs so cubestord uses its built-in
# capacity-based defaults (low = clamp(20%, 1 GiB, 25%), high = 2 * low, or
# midpoint when 2 * low would reach capacity). Legacy 10G/100G defaults are
# migrated to auto on upgrade; custom values are preserved and validated before
# stopping services. Explicit values use the same G/M form as
# CUBE_CUBESTOR_LOCAL_QUOTA; mount.sh converts them to bare MiB.
CUBE_CUBESTOR_RECLAIM="${CUBE_CUBESTOR_RECLAIM:-2}"
CUBE_CUBESTOR_RECLAIM_LOW="${CUBE_CUBESTOR_RECLAIM_LOW:-}"
CUBE_CUBESTOR_RECLAIM_HIGH="${CUBE_CUBESTOR_RECLAIM_HIGH:-}"
CUBE_CUBESTOR_RECLAIM_INTERVAL="${CUBE_CUBESTOR_RECLAIM_INTERVAL:-60}"
# Cubelet-side CLI bounds: metadata commands finish fast, `sync` merges into the
# shared image and needs minutes. Empty leaves Cubelet's own defaults.
CUBE_CUBESTOR_COMMAND_TIMEOUT_MS="${CUBE_CUBESTOR_COMMAND_TIMEOUT_MS:-30000}"
CUBE_CUBESTOR_SYNC_TIMEOUT_MS="${CUBE_CUBESTOR_SYNC_TIMEOUT_MS:-300000}"
CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL="${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL:-60}"
[[ "${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL}" =~ ^[0-9]+$ ]] \
  || die "CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL must be a non-negative integer (got: '${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL}')"
_cubestor_mem_ttl_norm="${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL#"${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL%%[!0]*}"}"
_cubestor_mem_ttl_norm="${_cubestor_mem_ttl_norm:-0}"
if (( ${#_cubestor_mem_ttl_norm} > 10 || 10#${_cubestor_mem_ttl_norm} > 4294967295 )); then
  die "CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL must be <= 4294967295 (got: '${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL}')"
fi
CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL="${_cubestor_mem_ttl_norm}"
unset _cubestor_mem_ttl_norm
CUBE_CUBESTOR_CONFIG_PATH="${CUBE_CUBESTOR_CONFIG_PATH:-${INSTALL_PREFIX}/Cubelet/config/cubestor.conf}"
CUBE_CUBESTOR_BLOCK_SIZE="${CUBE_CUBESTOR_BLOCK_SIZE:-1M}"
CUBE_CUBESTOR_COMPRESS="${CUBE_CUBESTOR_COMPRESS:-lz4}"
if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" ]]; then
  cubestor_derive_meta_defaults "${DEPLOY_ROLE}"
  cubestor_derive_bucket_default "${DEPLOY_ROLE}"
  if [[ "${CUBESTOR_META_PASSWORD_GENERATED:-0}" == "1" ]]; then
    log "generated CUBE_CUBESTOR_META_PASSWORD (24 chars); it will be saved to .one-click.env"
  fi
  cubestor_explicit_on=0
  if [[ "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" == "1" \
        || "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[ONE_CLICK_ENABLE_CUBESTOR]:-}" == "1" ]]; then
    cubestor_explicit_on=1
  fi
  if ! cubestor_compute_probe_default_redis "${DEPLOY_ROLE}" "${cubestor_explicit_on}"; then
    log "Cubestor control-plane metadata Redis (${CUBE_CUBESTOR_META_URL}) is not reachable; keeping Cubestor off on this compute node."
    log "To enable it later, run scripts/cubestor/enable.sh on the control node first, then on this compute node."
  fi
  cubestor_require_compute_meta_password "${DEPLOY_ROLE}"
fi
if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" && -z "${CUBE_CUBESTOR_META_URL}" ]]; then
  die "CUBE_CUBESTOR_META_URL is required when Cubestor is enabled"
fi
if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" ]] && cubestor_url_has_password "${CUBE_CUBESTOR_META_URL}" \
    && [[ -n "${CUBE_CUBESTOR_META_PASSWORD}" ]]; then
  die "do not set both CUBE_CUBESTOR_META_PASSWORD and a password in CUBE_CUBESTOR_META_URL"
fi
if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" && "${DEPLOY_ROLE}" != "compute" \
      && -z "${CUBE_CUBESTOR_BUCKET}" ]]; then
  die "CUBE_CUBESTOR_BUCKET is required when Cubestor is enabled. Set CUBE_CUBESTOR_BUCKET (and its access key) for external object storage, turn bundled MinIO back on (CUBE_SANDBOX_MINIO_ENABLED=1), or set ONE_CLICK_ENABLE_CUBESTOR=0."
fi
# Default cluster paused_resource_release_ratio seeded on fresh installs:
# empty (auto) enables full release (1) when shared storage (Cubestor or
# JuiceFS) is enabled, and keeps 0 for local XFS. Upgrades from older releases
# without this key are pinned to 0 by merge_env_three_way (UPGRADE_KEEP_OFF_UNLESS_SET).
CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO="${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO:-}"
if [[ -z "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}" ]]; then
  if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" || "${ONE_CLICK_ENABLE_JFS}" == "1" ]]; then
    CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO="1"
  else
    CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO="0"
  fi
fi
if [[ ! "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}" =~ ^(0(\.[0-9]+)?|\.[0-9]+|1(\.0+)?)$ ]]; then
  die "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO must be a number in [0, 1] (got: '${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}')"
fi
check_cubestor_quota_preflight
check_cubestor_reclaim_preflight
check_cubestor_preflight

patch_cubelet_config_template \
  "${PKG_ROOT}/Cubelet/config/config.toml" \
  "${CUBE_SANDBOX_ETH_NAME:-}" \
  "${CUBE_SANDBOX_NETWORK_CIDR:-}" \
  "${CUBE_SANDBOX_CUBE_ROUTER_ENABLE}" \
  "${CUBE_SANDBOX_CUBE_ROUTER_CIDR}" \
  "${CUBE_EGRESS_ADMIN_PORT}"

installed_role="${DEPLOY_ROLE}"
detected_installed_role="$(detect_installed_role)"
if [[ -n "${detected_installed_role}" ]]; then
  installed_role="${detected_installed_role}"
fi

# Last check before anything is touched, and in particular before the services
# are stopped: a prefix this refuses has to cost nothing, and a refusal after
# the swap would leave the node half-upgraded and everything else stopped.
assert_safe_install_prefix "${INSTALL_PREFIX}"

# Validate staged Cubelet config and, on upgrade, preserve node-local network
# and host settings before stopping services.
stage_cubelet_config "${INSTALL_MODE}" "${INSTALL_PREFIX}" "${PKG_ROOT}"

# Refuse to silently replace hand-edited component configs (CubeMaster,
# CubeTemplateCenter, Cubelet) unless the operator confirms or no baseline
# exists yet. Must run before services are stopped.
if [[ "${INSTALL_MODE}" == "upgrade" ]]; then
  check_config_replacement_gate "${INSTALL_PREFIX}"
fi

stop_existing_systemd_deployment
stop_existing_legacy_deployment "${installed_role}"

# Upgrade: snapshot existing config now that all fail-fast preflights have
# passed and right before any destructive change, then stash the env diff.
if [[ "${INSTALL_MODE}" == "upgrade" ]]; then
  UPGRADE_BACKUP_DIR="$(backup_before_upgrade "${INSTALL_PREFIX}")"
  if [[ -n "${ENV_DIFF_FILE}" && -f "${ENV_DIFF_FILE}" ]]; then
    cp -f "${ENV_DIFF_FILE}" "${UPGRADE_BACKUP_DIR}/env-diff.txt"
    log "env merge diff written to ${UPGRADE_BACKUP_DIR}/env-diff.txt"
  fi
  write_config_replacement_record "${INSTALL_PREFIX}" "${UPGRADE_BACKUP_DIR}"
  invalidate_config_baseline "${INSTALL_PREFIX}"
fi

# Remove the retired CubeS3lvol unit/tree only now that the backup exists and
# the node is about to be modified; a failed preflight must leave it untouched.
remove_obsolete_cubes3lvol_artifacts

# Inventory component_versions before replacing toolbox.
inventory_package_component_versions

# Replace packaged observability deployment files on upgrade. Runtime data
# lives outside these source trees and remains intact.
rm -rf \
  "${INSTALL_PREFIX}/network-agent" \
  "${INSTALL_PREFIX}/CubeAPI" \
  "${INSTALL_PREFIX}/CubeOps" \
  "${INSTALL_PREFIX}/CubeMaster" \
  "${INSTALL_PREFIX}/CubeTemplateCenter" \
  "${INSTALL_PREFIX}/Cubelet" \
  "${INSTALL_PREFIX}/ops-agent" \
  "${INSTALL_PREFIX}/cubeproxy" \
  "${INSTALL_PREFIX}/coredns" \
  "${INSTALL_PREFIX}/webui" \
  "${INSTALL_PREFIX}/support" \
  "${INSTALL_PREFIX}/systemd" \
  "${INSTALL_PREFIX}/cube-shim" \
  "${INSTALL_PREFIX}/cube-kernel-scf" \
  "${INSTALL_PREFIX}/cube-image" \
  "${INSTALL_PREFIX}/cube-agent" \
  "${INSTALL_PREFIX}/cube-egress" \
  "${INSTALL_PREFIX}/cube-lifecycle-manager" \
  "${INSTALL_PREFIX}/cubestor" \
  "${INSTALL_PREFIX}/scripts" \
  "${INSTALL_PREFIX}/CubeObservability" \
  "${INSTALL_PREFIX}/observability" \
  "${INSTALL_PREFIX}/metrics" \
  "${INSTALL_PREFIX}/sql" \
  "${INSTALL_PREFIX}/.one-click.env"

mkdir -p "${INSTALL_PREFIX}"
if [[ "${DEPLOY_ROLE}" == "compute" ]]; then
  copy_dir_contents "${PKG_ROOT}/Cubelet" "${INSTALL_PREFIX}/Cubelet"
  copy_dir_contents "${PKG_ROOT}/ops-agent" "${INSTALL_PREFIX}/ops-agent"
  copy_dir_contents "${PKG_ROOT}/cube-vs" "${INSTALL_PREFIX}/cube-vs"
  copy_dir_contents "${PKG_ROOT}/cube-shim" "${INSTALL_PREFIX}/cube-shim"
  copy_dir_contents "${PKG_ROOT}/cube-kernel-scf" "${INSTALL_PREFIX}/cube-kernel-scf"
  copy_dir_contents "${PKG_ROOT}/cube-image" "${INSTALL_PREFIX}/cube-image"
  if [[ -d "${PKG_ROOT}/cube-agent" ]]; then
    copy_dir_contents "${PKG_ROOT}/cube-agent" "${INSTALL_PREFIX}/cube-agent"
  fi
  copy_dir_contents "${PKG_ROOT}/cube-egress" "${INSTALL_PREFIX}/cube-egress"
  copy_dir_contents "${PKG_ROOT}/systemd" "${INSTALL_PREFIX}/systemd"
  copy_dir_contents "${PKG_ROOT}/scripts" "${INSTALL_PREFIX}/scripts"
  if [[ -d "${PKG_ROOT}/cubestor" ]]; then
    copy_dir_contents "${PKG_ROOT}/cubestor" "${INSTALL_PREFIX}/cubestor"
  fi
  if [[ -d "${PKG_ROOT}/observability" ]]; then
    copy_dir_contents "${PKG_ROOT}/observability" "${INSTALL_PREFIX}/observability"
  fi
  if [[ -d "${PKG_ROOT}/CubeObservability" ]]; then
    copy_dir_contents "${PKG_ROOT}/CubeObservability" "${INSTALL_PREFIX}/CubeObservability"
  fi
else
  generate_cubemaster_config_ports
  generate_templatecenter_config
  patch_cubemaster_external_deps
  cp -a "${PKG_ROOT}/." "${INSTALL_PREFIX}/"
fi

# Preserve previous host-mount switch on upgrade.
restore_host_mount_config_from_upgrade_backup \
  "${INSTALL_PREFIX}" "${INSTALL_MODE}" "${UPGRADE_BACKUP_DIR:-}"

cubestor_payload="${INSTALL_PREFIX}/cubestor"
# The bundler always ships the Cubestor CLI payload, and the documented
# post-install workflow flips ONE_CLICK_ENABLE_CUBESTOR=1 in .one-click.env and
# then runs scripts/cubestor/{init,mount}.sh, which expect cubestorcli on the
# host (cubestord itself runs as a Docker container image). So stage cubestorcli
# whenever the payload is present instead of keying that on the installer-time
# toggle -- otherwise flipping the switch after install fails with
# "cubestorcli is not executable: /usr/local/bin/cubestorcli".
# The toggle keeps its other meanings: enabling the unit at boot and patching
# Cubelet's [cow.cubestor] config (see scripts/systemd/cubestor-mount.sh).
if [[ -d "${cubestor_payload}" ]]; then
  ensure_dir "${cubestor_payload}"
  ensure_file "${cubestor_payload}/bin/cubestorcli"
  install -m 0755 "${cubestor_payload}/bin/cubestorcli" /usr/local/bin/cubestorcli
  # cubestord now runs in Docker (and replaced the old nbdkit plugin); drop any
  # stale host binaries/plugins from earlier schemes.
  rm -f \
    /usr/local/bin/cubestord \
    /usr/local/bin/cubestor \
    /usr/local/bin/nbdkit \
    /usr/local/lib/cube-sandbox/nbdkit-overlay-plugin.so \
    /usr/local/lib/cube-sandbox/nbdkit-cubestor-plugin.so
  rmdir /usr/local/lib/cube-sandbox 2>/dev/null || true
  [[ -e /usr/local/bin/cubestorcli ]] || die "missing Cubestor artifact: /usr/local/bin/cubestorcli"
  if ldd /usr/local/bin/cubestorcli 2>&1 | grep -q 'not found'; then
    ldd /usr/local/bin/cubestorcli >&2 || true
    die "Cubestor artifact has unresolved shared libraries: /usr/local/bin/cubestorcli"
  fi
elif [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" ]]; then
  die "ONE_CLICK_ENABLE_CUBESTOR=1 but the release bundle has no cubestor payload at ${cubestor_payload}"
fi

select_installed_kernel_vmlinux

prepare_volume_plugin_install \
  "${INSTALL_PREFIX}" \
  "${INSTALL_MODE}" \
  "${UPGRADE_BACKUP_DIR}" \
  "${DEPLOY_ROLE}" \
  "${PKG_ROOT}"

mkdir -p \
  "${INSTALL_PREFIX}/cube-vs/network" \
  "${INSTALL_PREFIX}/cube-snapshot" \
  /data/log/Cubelet \
  /data/log/CubeShim \
  /data/log/CubeVmm \
  /data/log/cubestor \
  /data/cube-shim/disks \
  /data/snapshot_pack/disks \
  /data/cube-shared \
  /data/cube-shared/volume \
  /data/shared
if [[ "${ONE_CLICK_ENABLE_CUBESTOR}" == "1" ]]; then
  mkdir -p "${CUBE_CUBESTOR_LOCAL_DIR}"
fi

if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
  mkdir -p \
    /data/log/CubeAPI \
    /data/log/CubeOps \
    /data/log/CubeMaster \
    /data/log/cube-proxy
fi

RUNTIME_ENV_FILE="${INSTALL_PREFIX}/.one-click.env"
if [[ "${INSTALL_MODE}" == "upgrade" && -n "${MERGED_ENV}" ]]; then
  # Upgrade: write the config-preserving merged env as the runtime env.
  cp -f "${MERGED_ENV}" "${RUNTIME_ENV_FILE}"
elif [[ -f "${ENV_FILE}" ]]; then
  normalize_s3_addressing_env "${ENV_FILE}" > "${WORK_DIR}/runtime.env"
  install -m 600 "${WORK_DIR}/runtime.env" "${RUNTIME_ENV_FILE}"
else
  : > "${RUNTIME_ENV_FILE}"
fi
# SECURITY: this file holds DATABASE_URL and CUBE_EXTERNAL_*_PASSWORD secrets.
# Restrict it to root before any secrets are written so they are never readable
# by other local users. Note that upsert_env_kv rewrites the file via an atomic
# mktemp+mv, which replaces the inode; it sets 0600 on its temp file so this
# mode is preserved across every later upsert rather than reverting to 0644.
chmod 600 "${RUNTIME_ENV_FILE}"
persist_s3_addressing_styles "${RUNTIME_ENV_FILE}" "${INSTALL_MODE}"
# Never persist the one-shot config reset confirmation into .one-click.env,
# otherwise future upgrades would silently bypass the replacement gate.
_remove_env_keys "${RUNTIME_ENV_FILE}" ONE_CLICK_CONFIRM_CONFIG_RESET
unset ONE_CLICK_CONFIRM_CONFIG_RESET
# Drop keys of the removed CubeS3lvol backend from the runtime env so an old
# install's merged environment does not keep advertising a backend that is gone.
_remove_env_keys "${RUNTIME_ENV_FILE}" \
  ONE_CLICK_ENABLE_S3LVOL CUBE_S3LVOL_BUCKET CUBE_S3LVOL_PATH_STYLE \
  RCOW_WAL_MB RCOW_JOURNAL_MB RCOW_CACHE_MB RCOW_CAPACITY_GB \
  RCOW_CACHE_HOT_BUFS RCOW_WRITEBACK_MB S3LVOL_WRITEBACK_TOTAL_MB \
  RCOW_LOG_DIR RCOW_LOG RCOW_LOG_ARCHIVE_DIR RCOW_LOG_RESERVE_BYTES \
  RCOW_LOG_RESTART_RETAIN RCOW_TGT_CPUMASK RCOW_TGT_MEM_MB \
  RCOW_LISTEN_ADDR RCOW_LISTEN_PORT RCOW_HOT_FLUSH_MS \
  RCOW_HOT_PREPARE_SUSPEND_MS RCOW_S3_CFG
if [[ "${S3LVOL_REMOVAL_CONFIRMED}" == "1" ]]; then
  # CubeMaster must start with confirmed historical s3 rows. The backend is
  # gone, so no new such row can be created; the switch stays for this install.
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CONFIRM_S3LVOL_REMOVAL" "1"
fi
# Install version files so the installed system can report its version.
if [[ -f "${SCRIPT_DIR}/VERSION.txt" ]]; then
  cp -f "${SCRIPT_DIR}/VERSION.txt" "${INSTALL_PREFIX}/VERSION.txt"
  log "installed VERSION.txt to ${INSTALL_PREFIX}/VERSION.txt"
fi
# Persist the env template as a baseline so the NEXT upgrade can perform a full
# three-way merge (distinguishing user-customized values from old defaults).
if [[ -f "${SCRIPT_DIR}/env.example" ]]; then
  cp -f "${SCRIPT_DIR}/env.example" "${INSTALL_PREFIX}/env.example"
  log "installed env.example baseline to ${INSTALL_PREFIX}/env.example"
fi
manifest_rel="$(declared_release_manifest_relpath "${SCRIPT_DIR}/VERSION.txt")"
if [[ -n "${manifest_rel}" ]]; then
  cp -f "${SCRIPT_DIR}/${manifest_rel}" "${INSTALL_PREFIX}/release-manifest.json"
  ensure_file "${INSTALL_PREFIX}/release-manifest.json"
  log "installed ${manifest_rel} to ${INSTALL_PREFIX}/release-manifest.json"
elif [[ -f "${SCRIPT_DIR}/release-manifest.json" ]]; then
  cp -f "${SCRIPT_DIR}/release-manifest.json" "${INSTALL_PREFIX}/release-manifest.json"
  log "installed release-manifest.json to ${INSTALL_PREFIX}/release-manifest.json"
fi
upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_DEPLOY_ROLE" "${DEPLOY_ROLE}"
if [[ -n "${CUBE_SANDBOX_NODE_ID:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_NODE_ID" "${CUBE_SANDBOX_NODE_ID}"
fi
if [[ "${DEPLOY_ROLE}" == control ]]; then
  if [[ -n "${CUBE_SANDBOX_CUBE_PROXY_IMAGE:-}" ]]; then
    upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_CUBE_PROXY_IMAGE" "${CUBE_SANDBOX_CUBE_PROXY_IMAGE}"
  else
    remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_CUBE_PROXY_IMAGE"
  fi
fi
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_PVM_ENABLE" "${CUBE_PVM_ENABLE}"
# An explicitly empty sampler is reported as unsupported by some OTel SDKs.
upsert_env_kv "${RUNTIME_ENV_FILE}" "OTEL_TRACES_SAMPLER" "${OTEL_TRACES_SAMPLER:-parentbased_always_on}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "OTEL_TRACES_SAMPLER_ARG" "${OTEL_TRACES_SAMPLER_ARG:-}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_API_ALLOW_GET_HOST_PORT" "${CUBE_API_ALLOW_GET_HOST_PORT:-false}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_PROXY_OTEL_SERVICE_NAME" "${CUBE_PROXY_OTEL_SERVICE_NAME:-cube-proxy}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS" "${CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS:-2000}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_PROXY_OTEL_TIMEOUT_MS" "${CUBE_PROXY_OTEL_TIMEOUT_MS:-2000}"
MIRROR="${MIRROR:-}"
case "${MIRROR}" in
  ""|cn) ;;
  *) die "unsupported MIRROR: ${MIRROR} (expected empty or cn)" ;;
esac
upsert_env_kv "${RUNTIME_ENV_FILE}" "MIRROR" "${MIRROR}"
if [[ -n "${CUBE_SANDBOX_NODE_IP:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_NODE_IP" "${CUBE_SANDBOX_NODE_IP}"
fi
if [[ -n "${CUBE_SANDBOX_ETH_NAME:-}" ]]; then
  validate_interface_name "${CUBE_SANDBOX_ETH_NAME}" "CUBE_SANDBOX_ETH_NAME"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_ETH_NAME" "${CUBE_SANDBOX_ETH_NAME}"
fi
if [[ -n "${ONE_CLICK_CONTROL_PLANE_IP:-}" ]]; then
  validate_ipv4_literal "${ONE_CLICK_CONTROL_PLANE_IP}" "ONE_CLICK_CONTROL_PLANE_IP"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_CONTROL_PLANE_IP" "${ONE_CLICK_CONTROL_PLANE_IP}"
fi
if [[ -n "${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR:-}" ]]; then
  validate_host_port "${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR}" "ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR" "${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR}"
fi
# ops-agent push port: fixed by the deployment layout; absent on older
# installs, where CubeOps falls back to pull-reconcile-only.
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_OPSAGENT_PORT" "8890"
# CubeOps address for compute-role node registration. Prefer the explicit
# ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR; otherwise derive from the control
# plane IP or CubeMaster addr host (CubeOps listens on port 3010).
if [[ -n "${ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR:-}" ]]; then
  validate_host_port "${ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR}" "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR" "${ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR}"
elif [[ -n "${ONE_CLICK_CONTROL_PLANE_IP:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR" "${ONE_CLICK_CONTROL_PLANE_IP}:3010"
elif [[ -n "${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR" "${ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR%%:*}:3010"
fi
if [[ -n "${CUBE_SANDBOX_NETWORK_CIDR:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_NETWORK_CIDR" "${CUBE_SANDBOX_NETWORK_CIDR}"
  if [[ -n "${CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK:-}" ]]; then
    case "${CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK}" in
      0|1) ;;
      *) die "CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK must be 0 or 1 (got: '${CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK}')" ;;
    esac
    upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK" "${CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK}"
  fi
fi
if [[ "${CUBE_SANDBOX_CUBE_ROUTER_ENABLE}" == "1" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_CUBE_ROUTER_ENABLE" "${CUBE_SANDBOX_CUBE_ROUTER_ENABLE}"
fi
if [[ -n "${CUBE_SANDBOX_CUBE_ROUTER_CIDR:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_CUBE_ROUTER_CIDR" "${CUBE_SANDBOX_CUBE_ROUTER_CIDR}"
fi
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_EGRESS_ADMIN_PORT" "${CUBE_EGRESS_ADMIN_PORT}"
# The unit reads only .one-click.env; persist these so process-env-only
# values also reach it.
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_EGRESS_NET_WAIT_TIMEOUT" "${CUBE_EGRESS_NET_WAIT_TIMEOUT:-300}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_EGRESS_NET_POLL_INTERVAL" "${CUBE_EGRESS_NET_POLL_INTERVAL:-1}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_EGRESS_NET_INIT_RETRIES" "${CUBE_EGRESS_NET_INIT_RETRIES:-3}"
if [[ -n "${CUBE_SANDBOX_CUBE_EGRESS_IMAGE:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_CUBE_EGRESS_IMAGE" "${CUBE_SANDBOX_CUBE_EGRESS_IMAGE}"
fi

# Persist database driver + engine endpoints. CubeMaster and CubeTemplateCenter
# read the patched conf.yaml; CubeAPI/CubeOps consume DATABASE_URL from
# .one-click.env. Opposite-engine CUBE_EXTERNAL_* keys are scrubbed so a driver
# switch cannot keep the previous endpoint alive via ":-" fallbacks.
persist_one_click_database_runtime_env "${RUNTIME_ENV_FILE}"

# Persist Redis for the current mode (Sentinel / standalone / local) and
# drop opposite-mode keys so stale values cannot keep the previous mode
# alive via ":-" fallbacks.
persist_one_click_redis_runtime_env "${RUNTIME_ENV_FILE}"

# Persist MinIO deploy settings (control node) independently from CUBE_S3_*
# (volume plugin). Local MinIO fills CUBE_S3_* before this block.
# CubeTemplateCenter callback token (control plane): both cubemaster and
# cubetemplatecenter units read it from this file via EnvironmentFile.
if [[ -n "${CUBE_TEMPLATE_CALLBACK_TOKEN:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_TEMPLATE_CALLBACK_TOKEN" "${CUBE_TEMPLATE_CALLBACK_TOKEN}"
fi

upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_MINIO_ENABLED" "${CUBE_SANDBOX_MINIO_ENABLED}"
if [[ "${CUBE_SANDBOX_MINIO_ENABLED}" == "1" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_MINIO_ROOT_USER" "${CUBE_SANDBOX_MINIO_ROOT_USER}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_MINIO_ROOT_PASSWORD" "${CUBE_SANDBOX_MINIO_ROOT_PASSWORD}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_MINIO_BUCKET" "${CUBE_SANDBOX_MINIO_BUCKET}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_MINIO_API_PORT" "${CUBE_SANDBOX_MINIO_API_PORT}"
  minio_bind="${CUBE_SANDBOX_MINIO_API_BIND:-${CUBE_SANDBOX_NODE_IP:-127.0.0.1}}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_SANDBOX_MINIO_API_BIND" "${minio_bind}"
fi
if [[ -n "${CUBE_S3_ENDPOINT}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_ENDPOINT" "${CUBE_S3_ENDPOINT}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_ACCESS_KEY_ID" "${CUBE_S3_ACCESS_KEY_ID}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_SECRET_ACCESS_KEY" "${CUBE_S3_SECRET_ACCESS_KEY}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_BUCKET" "${CUBE_S3_BUCKET}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_REGION" "${CUBE_S3_REGION}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_S3FS_EXTRA_OPTS" "${CUBE_S3_S3FS_EXTRA_OPTS}"
else
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_ENDPOINT"
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_ACCESS_KEY_ID"
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_SECRET_ACCESS_KEY"
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_BUCKET"
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_REGION"
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_S3_S3FS_EXTRA_OPTS"
fi

upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_ENABLE_JFS" "${ONE_CLICK_ENABLE_JFS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_META_URL" "${CUBE_JFS_META_URL}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_META_PASSWORD" "${CUBE_JFS_META_PASSWORD}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_VOLUME_NAME" "${CUBE_JFS_VOLUME_NAME}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_STORAGE" "${CUBE_JFS_STORAGE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_BUCKET" "${CUBE_JFS_BUCKET}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_ACCESS_KEY" "${CUBE_JFS_ACCESS_KEY}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_SECRET_KEY" "${CUBE_JFS_SECRET_KEY}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_IMAGE" "${CUBE_JFS_IMAGE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_CONTAINER_NAME" "${CUBE_JFS_CONTAINER_NAME}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_MOUNT_PATH" "${CUBE_JFS_MOUNT_PATH}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_ROOT" "${CUBE_JFS_ROOT}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_CACHE_DIR" "${CUBE_JFS_CACHE_DIR}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_CACHE_SIZE_MB" "${CUBE_JFS_CACHE_SIZE_MB}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_MOUNT_OPTS" "${CUBE_JFS_MOUNT_OPTS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_BLOCK_SIZE" "${CUBE_JFS_BLOCK_SIZE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_JFS_COMPRESS" "${CUBE_JFS_COMPRESS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_ENABLE_CUBESTOR" "${ONE_CLICK_ENABLE_CUBESTOR}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_META_URL" "${CUBE_CUBESTOR_META_URL}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_META_PASSWORD" "${CUBE_CUBESTOR_META_PASSWORD}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_VOLUME_NAME" "${CUBE_CUBESTOR_VOLUME_NAME}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_STORAGE" "${CUBE_CUBESTOR_STORAGE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_BUCKET" "${CUBE_CUBESTOR_BUCKET}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_ACCESS_KEY" "${CUBE_CUBESTOR_ACCESS_KEY}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_SECRET_KEY" "${CUBE_CUBESTOR_SECRET_KEY}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_JFS_IMAGE" "${CUBE_CUBESTOR_JFS_IMAGE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_JFS_CONTAINER_NAME" "${CUBE_CUBESTOR_JFS_CONTAINER_NAME}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_SHARE_DIR" "${CUBE_CUBESTOR_SHARE_DIR}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_LOCAL_DIR" "${CUBE_CUBESTOR_LOCAL_DIR}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_LOCAL_QUOTA" "${CUBE_CUBESTOR_LOCAL_QUOTA}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID" "${CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_MAX_OPEN_FILES" "${CUBE_CUBESTOR_MAX_OPEN_FILES}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM" "${CUBE_CUBESTOR_RECLAIM}"
if [[ -n "${CUBE_CUBESTOR_RECLAIM_LOW}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_LOW" "${CUBE_CUBESTOR_RECLAIM_LOW}"
else
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_LOW"
fi
if [[ -n "${CUBE_CUBESTOR_RECLAIM_HIGH}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_HIGH" "${CUBE_CUBESTOR_RECLAIM_HIGH}"
else
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_HIGH"
fi
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_RECLAIM_INTERVAL" "${CUBE_CUBESTOR_RECLAIM_INTERVAL}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_COMMAND_TIMEOUT_MS" "${CUBE_CUBESTOR_COMMAND_TIMEOUT_MS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_SYNC_TIMEOUT_MS" "${CUBE_CUBESTOR_SYNC_TIMEOUT_MS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL" "${CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CACHE_DIR" "${CUBE_CUBESTOR_CACHE_DIR}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CACHE_SIZE_MB" "${CUBE_CUBESTOR_CACHE_SIZE_MB}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_MOUNT_OPTS" "${CUBE_CUBESTOR_MOUNT_OPTS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_FRONTEND" "${CUBE_CUBESTOR_FRONTEND}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_IO_QUEUES" "${CUBE_CUBESTOR_IO_QUEUES}"
remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_NVME_IO_QUEUES"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_NVME_PORT" "${CUBE_CUBESTOR_NVME_PORT}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_NBD_PORT" "${CUBE_CUBESTOR_NBD_PORT}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_UBLK_PORT" "${CUBE_CUBESTOR_UBLK_PORT}"
if [[ -n "${CUBE_CUBESTOR_THREADS}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_THREADS" "${CUBE_CUBESTOR_THREADS}"
else
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_THREADS"
fi
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_LOG_LEVEL" "${CUBE_CUBESTOR_LOG_LEVEL}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CONTROL_SOCKET" "${CUBE_CUBESTOR_CONTROL_SOCKET}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CUBESTORCLI_PATH" "${CUBE_CUBESTOR_CUBESTORCLI_PATH}"
remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CUBESTORD_PATH"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CUBESTORD_IMAGE" "${CUBE_CUBESTOR_CUBESTORD_IMAGE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CUBESTORD_CONTAINER_NAME" "${CUBE_CUBESTOR_CUBESTORD_CONTAINER_NAME}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_VERIFY_CRC" "${CUBE_CUBESTOR_VERIFY_CRC}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_VERIFY_POLICY" "${CUBE_CUBESTOR_VERIFY_POLICY}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_NBDS_MAX" "${CUBE_CUBESTOR_NBDS_MAX}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_NBD_MAX_PART" "${CUBE_CUBESTOR_NBD_MAX_PART}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_UBLKS_MAX" "${CUBE_CUBESTOR_UBLKS_MAX}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CONFIG_PATH" "${CUBE_CUBESTOR_CONFIG_PATH}"
remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_NBDKIT_PATH"
remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CUBESTOR_PLUGIN_PATH"
remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_CUBESTOR_PATH"
remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_OVERLAY_PLUGIN_PATH"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_BLOCK_SIZE" "${CUBE_CUBESTOR_BLOCK_SIZE}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_CUBESTOR_COMPRESS" "${CUBE_CUBESTOR_COMPRESS}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO" "${CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_S3_BUCKET" "${CUBE_OPS_S3_BUCKET:-cube-ops}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_ARTIFACT_STORE_BACKEND" "${CUBE_ARTIFACT_STORE_BACKEND:-s3}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_STORE_BACKEND" "${CUBE_OPS_STORE_BACKEND:-s3}"
if [[ "${CUBE_OPS_STORE_BACKEND}" == "fs" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_STORE_FS_ROOT" "${CUBE_OPS_STORE_FS_ROOT:-/var/lib/cubeops/blobs}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_STORE_FS_PUBLIC_URL" "${CUBE_OPS_STORE_FS_PUBLIC_URL}"
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_OPS_STORE_FS_SIGNING_KEY" "${CUBE_OPS_STORE_FS_SIGNING_KEY}"
fi

# Observability runtime env (OTel Collector / Prometheus / optional Loki or Elasticsearch / Grafana).
ONE_CLICK_ENABLE_OBSERVABILITY="${ONE_CLICK_ENABLE_OBSERVABILITY:-0}"
case "${ONE_CLICK_ENABLE_OBSERVABILITY}" in
  0|1) ;;
  *) die "ONE_CLICK_ENABLE_OBSERVABILITY must be 0 or 1 (got: '${ONE_CLICK_ENABLE_OBSERVABILITY}')" ;;
esac
upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_ENABLE_OBSERVABILITY" "${ONE_CLICK_ENABLE_OBSERVABILITY}"

if [[ -z "${CUBE_LOGS_ENABLED:-}" ]]; then
  if [[ -n "${CUBE_LOGS_OTLP_HTTP_ENDPOINT:-}" ||
        -n "${CUBE_LOGS_ES_ENDPOINT:-}" ||
        -n "${CUBE_LOGS_ELASTICSEARCH_ENDPOINT:-}" ||
        -f /etc/systemd/system/cube-sandbox-loki.service ||
        -f /etc/systemd/system/cube-sandbox-elasticsearch.service ]] || \
     grep -Eq 'otlp_http/logs|elasticsearch/logs' /etc/cube-sandbox/otelcol/otelcol.yaml /etc/cube-sandbox/otelcol.yaml 2>/dev/null; then
    CUBE_LOGS_ENABLED=1
    log "WARNING: CUBE_LOGS_ENABLED was unset on an existing log-enabled host; preserving CUBE_LOGS_ENABLED=1 (set CUBE_LOGS_ENABLED=0 to disable logs)"
  else
    CUBE_LOGS_ENABLED=0
  fi
fi
case "${CUBE_LOGS_ENABLED}" in
  0|1) ;;
  *) die "CUBE_LOGS_ENABLED must be 0 or 1 (got: '${CUBE_LOGS_ENABLED}')" ;;
esac
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_LOGS_ENABLED" "${CUBE_LOGS_ENABLED}"

_logs_backend_explicit=0
if [[ -n "${ONE_CLICK_TOGGLE_DOTENV_SNAPSHOT[CUBE_LOGS_BACKEND]+x}" ||
      -n "${ONE_CLICK_TOGGLE_ENV_SNAPSHOT[CUBE_LOGS_BACKEND]+x}" ]]; then
  _logs_backend_explicit=1
fi
_legacy_es_service=0
if [[ -f /etc/systemd/system/cube-sandbox-elasticsearch.service &&
      ! -f /etc/systemd/system/cube-sandbox-loki.service ]]; then
  _legacy_es_service=1
fi
CUBE_LOGS_BACKEND="$(
  resolve_one_click_logs_backend_selection \
    "${CUBE_LOGS_BACKEND:-}" \
    "${CUBE_LOGS_ES_ENDPOINT:-}" \
    "${_legacy_es_service}" \
    "${_logs_backend_explicit}"
)"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_LOGS_BACKEND" "${CUBE_LOGS_BACKEND}"

# An explicit backend selection is authoritative during upgrades. Remove
# destinations and credentials inherited from the opposite backend so changing
# an old Elasticsearch install back to the default Loki (or vice versa) cannot
# leave two mutually exclusive log exporters configured.
if [[ "${_logs_backend_explicit}" == "1" ]]; then
  if [[ "${CUBE_LOGS_BACKEND}" == "loki" ]]; then
    _opposite_log_keys=(
      CUBE_LOGS_ES_ENDPOINT CUBE_LOGS_ELASTICSEARCH_ENDPOINT
      CUBE_LOGS_ES_USER CUBE_LOGS_ES_PASSWORD CUBE_LOGS_ES_API_KEY
      CUBE_LOGS_ES_TLS_INSECURE_SKIP_VERIFY
    )
  else
    _opposite_log_keys=(
      CUBE_LOGS_OTLP_HTTP_ENDPOINT CUBE_LOGS_AUTHORIZATION
      CUBE_LOGS_TOKEN CUBE_LOGS_TENANT_ID
    )
  fi
  for _obs_key in "${_opposite_log_keys[@]}"; do
    unset "${_obs_key}"
    remove_env_kv "${RUNTIME_ENV_FILE}" "${_obs_key}"
  done
fi

if [[ -n "${ONE_CLICK_OBSERVABILITY_ROLE:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_OBSERVABILITY_ROLE" "${ONE_CLICK_OBSERVABILITY_ROLE}"
elif one_click_observability_intent_declared ONE_CLICK_OBSERVABILITY_ROLE; then
  remove_env_kv "${RUNTIME_ENV_FILE}" "ONE_CLICK_OBSERVABILITY_ROLE"
fi
resolve_one_click_trace_env
for _obs_key in "${ONE_CLICK_OBSERVABILITY_INTENT_KEYS[@]}"; do
  case "${_obs_key}" in
    CUBE_LOGS_ENABLED|CUBE_LOGS_BACKEND|ONE_CLICK_OBSERVABILITY_ROLE) continue ;;
  esac
  if [[ -n "${!_obs_key:-}" ]]; then
    upsert_env_kv "${RUNTIME_ENV_FILE}" "${_obs_key}" "${!_obs_key}"
  elif one_click_observability_intent_declared "${_obs_key}"; then
    remove_env_kv "${RUNTIME_ENV_FILE}" "${_obs_key}"
  fi
done

upsert_env_kv "${RUNTIME_ENV_FILE}" "OTEL_EXPORTER_OTLP_ENDPOINT" "${OTEL_EXPORTER_OTLP_ENDPOINT:-}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT" "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-}"
upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_PROXY_OTEL_ENDPOINT" "${CUBE_PROXY_OTEL_ENDPOINT:-}"
# An empty value here would override a CUBE_GUEST_TRACE set in a unit drop-in.
if [[ -n "${CUBE_GUEST_TRACE:-}" ]]; then
  upsert_env_kv "${RUNTIME_ENV_FILE}" "CUBE_GUEST_TRACE" "${CUBE_GUEST_TRACE}"
else
  remove_env_kv "${RUNTIME_ENV_FILE}" "CUBE_GUEST_TRACE"
fi
for _managed_key in CUBE_TRACES_MANAGED_ENDPOINT CUBE_TRACES_MANAGED_PROXY_ENDPOINT CUBE_TRACES_MANAGED_GUEST; do
  if [[ "${!_managed_key:-0}" == "1" ]]; then
    upsert_env_kv "${RUNTIME_ENV_FILE}" "${_managed_key}" "1"
  else
    remove_env_kv "${RUNTIME_ENV_FILE}" "${_managed_key}"
  fi
done

chmod +x "${INSTALL_PREFIX}/Cubelet/bin/"*
chmod +x "${INSTALL_PREFIX}/cube-vs/network/bin/"* 2>/dev/null || true
chmod +x "${INSTALL_PREFIX}/cube-shim/bin/containerd-shim-cube-rs" "${INSTALL_PREFIX}/cube-shim/bin/cube-runtime"
chmod +x "${INSTALL_PREFIX}/scripts/one-click/"*.sh
chmod +x "${INSTALL_PREFIX}/scripts/systemd/"*.sh
chmod +x "${INSTALL_PREFIX}/scripts/logrotate/"*.sh 2>/dev/null || true
chmod +x "${INSTALL_PREFIX}/scripts/cube-egress/"*.sh 2>/dev/null || true
if [[ -d "${INSTALL_PREFIX}/observability" ]]; then
  find "${INSTALL_PREFIX}/observability" -type f -name "*.sh" -exec chmod +x {} \; 2>/dev/null || true
fi

if [[ -z "${CUBE_SANDBOX_NETWORK_CIDR:-}" ]]; then
  # Log current CIDR for debugging
  current_cidr="$(sed -nE '/^[[:space:]]*cidr[[:space:]]*=[[:space:]]*"/{s/.*"([^"]+)".*/\1/p;q;}' "${INSTALL_PREFIX}/Cubelet/config/config.toml" 2>/dev/null || echo "unknown")"
  log "using cubevs CIDR from config.toml: ${current_cidr} (CUBE_SANDBOX_NETWORK_CIDR not set)"
fi

if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
  chmod +x "${INSTALL_PREFIX}/CubeAPI/bin/cube-api"
  chmod +x "${INSTALL_PREFIX}/CubeOps/bin/cubeops" "${INSTALL_PREFIX}/CubeOps/bin/cubeopscli"
  chmod +x "${INSTALL_PREFIX}/CubeMaster/bin/cubemaster" "${INSTALL_PREFIX}/CubeMaster/bin/cubemastercli"
  # CubeTemplateCenter is mandatory: CubeMaster no longer builds templates
  # in-process, so the unit is enabled and started with the control target
  # (see start_systemd_target). Guarded with -f so an older package without
  # the binary still installs.
  if [[ -f "${INSTALL_PREFIX}/CubeTemplateCenter/bin/templatecenter" ]]; then
    chmod +x "${INSTALL_PREFIX}/CubeTemplateCenter/bin/templatecenter"
  fi
fi

ln -sf "${INSTALL_PREFIX}/cube-shim/bin/containerd-shim-cube-rs" /usr/local/bin/containerd-shim-cube-rs
ln -sf "${INSTALL_PREFIX}/cube-shim/bin/cube-runtime" /usr/local/bin/cube-runtime
ln -sf "${INSTALL_PREFIX}/Cubelet/bin/cubecli" /usr/local/bin/cubecli
ln -sf "${INSTALL_PREFIX}/cube-vs/network/bin/cubevsmapdump" /usr/local/bin/cubevsmapdump
if [[ "${DEPLOY_ROLE}" != "compute" ]]; then
  ln -sf "${INSTALL_PREFIX}/CubeMaster/bin/cubemastercli" /usr/local/bin/cubemastercli
  ln -sf "${INSTALL_PREFIX}/CubeOps/bin/cubeopscli" /usr/local/bin/cubeopscli
else
  rm -f /usr/local/bin/cubemastercli
  rm -f /usr/local/bin/cubeopscli
fi
# Remove entrypoints shipped by the earlier JuiceFS setup layout. Operator
# scripts now live together under ${INSTALL_PREFIX}/scripts/cube-jfs/.
rm -f /usr/local/bin/cube-jfs-setup.sh \
  /usr/local/bin/cube-jfs-init.sh \
  /usr/local/bin/cube-jfs-mount.sh \
  /usr/local/bin/cube-jfs-check.sh

restore_selinux_contexts
# Persist the L7 skb->mark config before the units that consume it start.
write_l7_marks_conf
install_systemd_units
install_cubeshim_logrotate
mask_external_dep_services
check_runtime_file_paths_not_directories
start_systemd_target

# Snapshot the rendered component configs before quickcheck/observability so a
# later failure cannot leave the previous baseline (which would make the next
# upgrade re-detect installer-rendered changes as manual edits). Start scripts
# (prepare-compute-role.sh / cubelet-start.sh) have already applied their
# config.toml writes at this point.
save_config_baseline "${INSTALL_PREFIX}"

if [[ "${ONE_CLICK_RUN_QUICKCHECK:-1}" == "1" ]]; then
  if [[ "${CUBESTOR_START_RC}" -ne 0 ]]; then
    ONE_CLICK_QUICKCHECK_SKIP_CUBESTOR=1 "${INSTALL_PREFIX}/scripts/one-click/quickcheck.sh"
  else
    "${INSTALL_PREFIX}/scripts/one-click/quickcheck.sh"
  fi
fi

obs_installer=""
if [[ -f "${INSTALL_PREFIX}/observability/install.sh" ]]; then
  obs_installer="${INSTALL_PREFIX}/observability/install.sh"
elif [[ -f "${SCRIPT_DIR}/observability/install.sh" ]]; then
  obs_installer="${SCRIPT_DIR}/observability/install.sh"
fi

if [[ "${ONE_CLICK_ENABLE_OBSERVABILITY}" == "1" ]]; then
  if [[ -n "${obs_installer}" ]]; then
    log "installing observability stack via ${obs_installer} (role=${DEPLOY_ROLE})"
    ONE_CLICK_RUNTIME_ENV_FILE="${RUNTIME_ENV_FILE}" \
      bash "${obs_installer}" auto
  else
    log "WARNING: observability enabled but observability/install.sh was not found"
  fi
elif [[ -n "${obs_installer}" ]]; then
  # Match bundled MinIO's reconciliation semantics: the persisted effective
  # switch is authoritative regardless of whether it came from .env or the
  # online installer's process environment. Turning it off also removes
  # components left by an earlier enabled install.
  log "observability disabled (ONE_CLICK_ENABLE_OBSERVABILITY=0); ensuring observability units are stopped"
  bash "${obs_installer}" uninstall all >/dev/null 2>&1 || true
fi

log "install complete (role=${DEPLOY_ROLE})"
if [[ "${CUBESTOR_META_PASSWORD_GENERATED:-0}" == "1" && "${DEPLOY_ROLE}" != "compute" ]]; then
  log "For multi-node installs, copy CUBE_CUBESTOR_META_PASSWORD to each compute node's .env:"
  log "  grep '^CUBE_CUBESTOR_META_PASSWORD=' ${RUNTIME_ENV_FILE}"
fi
if [[ "${CUBESTOR_LEGACY_KEPT_OFF}" == "1" ]]; then
  log "Cubestor stayed off: this node was upgraded from a release that never set ONE_CLICK_ENABLE_CUBESTOR (v0.8)."
  log "Turn it on with one command, on the control node first and then on each compute node:"
  log "  sudo ${INSTALL_PREFIX}/scripts/cubestor/enable.sh"
fi
print_path_hint
# Re-print the missing-S3 warning last so an unconfigured compute node ends on
# the remediation path (no-op for control role and for compute nodes with S3).
warn_compute_s3_missing

if [[ "${CUBESTOR_START_RC}" -ne 0 ]]; then
  exit 1
fi
