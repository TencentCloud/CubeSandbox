#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
# Mount Cubestor's shared JuiceFS volume and run the cubestord overlay server.

set -euo pipefail

JFS_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
JFS_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
CUBESTORD_IMAGE_INT_DEFAULT="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord:v0.8.0"
CUBESTORD_IMAGE_CN_DEFAULT="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cubestord:v0.8.0"
# XFS project-quota helpers for the node-local layer (CUBE_CUBESTOR_LOCAL_QUOTA).
# Resolved relative to this script because the release bundle keeps both under
# scripts/, and the installer path is the same relative layout.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common/cubestor_quota.sh
source "${SCRIPT_DIR}/../common/cubestor_quota.sh"
# shellcheck source=../common/cubestor_env.sh
source "${SCRIPT_DIR}/../common/cubestor_env.sh"
if [[ -n "${CUBE_CUBESTOR_JFS_IMAGE:-}" ]]; then
  JFS_IMAGE="${CUBE_CUBESTOR_JFS_IMAGE}"
elif [[ "${MIRROR:-}" == "cn" ]]; then
  JFS_IMAGE="${JFS_IMAGE_CN_DEFAULT}"
else
  JFS_IMAGE="${JFS_IMAGE_INT_DEFAULT}"
fi

CONTAINER_NAME="${CUBE_CUBESTOR_JFS_CONTAINER_NAME:-cube-sandbox-cubestor-jfs}"
if [[ -n "${CUBE_CUBESTOR_CUBESTORD_IMAGE:-}" ]]; then
  if [[ "${MIRROR:-}" == "cn" && "${CUBE_CUBESTOR_CUBESTORD_IMAGE}" == "${CUBESTORD_IMAGE_INT_DEFAULT}" ]]; then
    CUBESTORD_IMAGE="${CUBESTORD_IMAGE_CN_DEFAULT}"
  else
    CUBESTORD_IMAGE="${CUBE_CUBESTOR_CUBESTORD_IMAGE}"
  fi
elif [[ "${MIRROR:-}" == "cn" ]]; then
  CUBESTORD_IMAGE="${CUBESTORD_IMAGE_CN_DEFAULT}"
else
  CUBESTORD_IMAGE="${CUBESTORD_IMAGE_INT_DEFAULT}"
fi
CUBESTORD_CONTAINER_NAME="${CUBE_CUBESTOR_CUBESTORD_CONTAINER_NAME:-cube-sandbox-cubestord}"
MOUNT_PATH="${CUBE_CUBESTOR_SHARE_DIR:-/data/cubelet/storage/cubestor/share}"
LOCAL_DIR="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
CACHE_DIR="${CUBE_CUBESTOR_CACHE_DIR:-/data/cubelet/cubestor-jfs-cache}"
CACHE_SIZE_MB="${CUBE_CUBESTOR_CACHE_SIZE_MB:-102400}"
# Cubestor publishes asynchronously itself. Shared-image fsync must wait for
# object storage before Cubelet reports the package ready.
EXTRA_OPTS="${CUBE_CUBESTOR_MOUNT_OPTS:---writeback=false}"
FRONTEND_TYPE="${CUBE_CUBESTOR_FRONTEND:-nvme}"
NVME_IO_QUEUES="${CUBE_CUBESTOR_NVME_IO_QUEUES:-4}"
# Frontend ports. Both frontends listen on loopback only; the port is
# configurable because 4420 collides with CubeS3lvol's NVMe target and 10809
# can clash with other NBD users on the same host.
NVME_PORT="${CUBE_CUBESTOR_NVME_PORT:-4420}"
NBD_PORT="${CUBE_CUBESTOR_NBD_PORT:-10809}"
CONTROL_SOCKET="${CUBE_CUBESTOR_CONTROL_SOCKET:-/run/cubestor/cubestord.ctl}"
CUBESTORCLI_BIN="${CUBE_CUBESTOR_CUBESTORCLI_PATH:-/usr/local/bin/cubestorcli}"
# Keep runtime files under /run/cubestor so containerized cubestord only needs
# a single dedicated bind mount instead of exposing host /run.
CUBESTORD_RUN_DIR="/run/cubestor"
# Keep in sync with the pidfile/stats-file keys written by write_cubestor_conf:
# stop may run in a fresh shell and uses the pidfile in host-binary mode.
CUBESTORD_PIDFILE="${CUBESTORD_RUN_DIR}/cubestord.pid"
CUBESTORD_STATS_FILE="${CUBESTORD_RUN_DIR}/cubestord.stats"
# cubestord and cubestorcli share this file: it carries the frontend
# (nbd/nvme on loopback TCP), control-socket, local-dir and shared-dir, so
# Cubelet's CLI invocations only run generic top-level commands.
CUBESTOR_CONF="${CUBE_CUBESTOR_CONFIG_PATH:-/usr/local/services/cubetoolbox/Cubelet/config/cubestor.conf}"
# cubestord's log target. /data/log/cubestor keeps it beside the other
# components' business logs instead of alone in /var/log, so operators have one
# log root to look in. scripts/logrotate/cubesandbox rotates this exact path;
# if it moves, the policy must move with it.
CUBESTOR_LOG_FILE="${CUBE_CUBESTOR_LOG_FILE:-/data/log/cubestor/cubestord.log}"
READ_OPTS=""
[[ " ${EXTRA_OPTS} " == *" --prefetch"* ]] || READ_OPTS+=" --prefetch 16"
[[ " ${EXTRA_OPTS} " == *" --max-fuse-io"* ]] || READ_OPTS+=" --max-fuse-io 1M"
[[ " ${EXTRA_OPTS} " == *" --cache-large-write"* ]] || READ_OPTS+=" --cache-large-write"

log() { printf '[cubestor] %s\n' "$*"; }
die() { printf '[cubestor] ERROR: %s\n' "$*" >&2; exit 1; }

is_juicefs_mount() {
  findmnt -rn -T "${MOUNT_PATH}" -o FSTYPE 2>/dev/null | grep -qx 'fuse.juicefs'
}

ensure_shared_mountpoint() {
  if ! mountpoint -q "${MOUNT_PATH}"; then
    mount --bind "${MOUNT_PATH}" "${MOUNT_PATH}"
  fi
  mount --make-shared "${MOUNT_PATH}"
}

cleanup_nbd_devices() {
  local mode="${1:-all}" binding base version endpoint export plugin local_dir daemon_pid extra
  local kernel_pid device size failed=0
  [[ "${FRONTEND_TYPE}" == nbd && -x "${CUBESTORCLI_BIN}" && -f "${CUBESTOR_CONF}" ]] || return 0
  for binding in /run/cubestor/nbd/nbd*; do
    [[ -f "${binding}" && ! -L "${binding}" ]] || continue
    base="${binding##*/}"
    [[ "${base}" =~ ^nbd[0-9]+$ ]] || continue
    IFS='|' read -r version endpoint export plugin local_dir daemon_pid extra < "${binding}" || true
    [[ "${version}" == 2 && "${plugin}" == cubestor && "${local_dir}" == "${LOCAL_DIR}" ]] || continue
    # The binding is only a hint. A live PID must never be touched by the
    # stale-device sweep used while Cubelet is running.
    [[ -r "/sys/block/${base}/size" ]] || continue
    read -r size < "/sys/block/${base}/size" || continue
    [[ "${size}" =~ ^[0-9]+$ && "${size}" -gt 0 ]] || continue
    if [[ "${mode}" == stale || "${mode}" == list ]]; then
      [[ -r "/sys/block/${base}/pid" ]] || continue
      read -r kernel_pid < "/sys/block/${base}/pid" || continue
      [[ "${kernel_pid}" =~ ^[0-9]+$ && ! -d "/proc/${kernel_pid}" ]] || continue
    fi
    device="/dev/${base}"
    if [[ "${mode}" == list ]]; then
      log "stale ${device}"
      continue
    fi
    if [[ "${mode}" == stale ]] && fuser -s "${device}" 2>/dev/null; then
      log "busy ${device}: block device is still open"
      failed=$((failed + 1))
      continue
    fi
    if ! timeout 8s "${CUBESTORCLI_BIN}" -c "${CUBESTOR_CONF}" detach --device "${device}" >/dev/null 2>&1; then
      read -r size < "/sys/block/${base}/size" || size=0
      if [[ "${size}" =~ ^[0-9]+$ && "${size}" -gt 0 ]]; then
        log "failed to detach ${device}"
        failed=$((failed + 1))
        continue
      fi
    fi
    log "detached ${device}"
  done
  [[ "${mode}" != list ]] || return 0
  [[ "${failed}" -eq 0 ]]
}

# stop_cubestord terminates cubestord and waits for it to release its JuiceFS
# file handles. The ExecStop invocation runs in a fresh shell where the
# CUBESTORD_PID of `start` does not exist, so the pidfile written by cubestord
# itself is the only reliable handle. Skipping this wait is what made JuiceFS
# spin for its full 30s internal umount timeout and pushed the stop past
# TimeoutStopSec.
stop_cubestord() {
  docker stop --time 10 "${CUBESTORD_CONTAINER_NAME}" >/dev/null 2>&1 || true
  [[ -n "${CUBESTORD_PID:-}" ]] && wait "${CUBESTORD_PID}" >/dev/null 2>&1 || true
  # Clean up any legacy host-binary cubestord still holding the pidfile during
  # an upgrade from host mode to Docker mode.
  local pid=""
  if [[ -r "${CUBESTORD_PIDFILE}" ]]; then
    pid="$(cat "${CUBESTORD_PIDFILE}" 2>/dev/null)"
  fi
  if [[ -z "${pid}" ]] || ! [[ "${pid}" =~ ^[0-9]+$ ]]; then
    return 0
  fi
  # Verify process identity before sending signals: containerized cubestord
  # runs with --pid host, so a stale pidfile after a crash could point at an
  # unrelated process if the kernel recycled the PID.
  if [[ "$(cat "/proc/${pid}/comm" 2>/dev/null)" != "cubestord" ]]; then
    rm -f "${CUBESTORD_PIDFILE}"
    return 0
  fi
  kill "${pid}" >/dev/null 2>&1 || true
  # cubestord closes the shared/local images on exit; waiting here is what lets
  # the following JuiceFS umount complete immediately instead of timing out.
  local i
  for i in $(seq 1 100); do
    if [[ "$(cat "/proc/${pid}/comm" 2>/dev/null)" != "cubestord" ]]; then
      rm -f "${CUBESTORD_PIDFILE}"
      return 0
    fi
    sleep 0.1
  done
  log "cubestord (${pid}) did not exit after 10s; sending SIGKILL"
  kill -9 "${pid}" >/dev/null 2>&1 || true
  for i in $(seq 1 30); do
    if [[ "$(cat "/proc/${pid}/comm" 2>/dev/null)" != "cubestord" ]]; then
      rm -f "${CUBESTORD_PIDFILE}"
      return 0
    fi
    sleep 0.1
  done
}

stop_components() {
  set +e
  # cubestord first: it holds open handles on the JuiceFS mount, and
  # cleanup_nbd_devices detaches exports that only settle once it is gone.
  stop_cubestord
  cleanup_nbd_devices all
  docker stop --time 10 "${CONTAINER_NAME}" >/dev/null 2>&1
  [[ -n "${JFS_PID:-}" ]] && wait "${JFS_PID}" >/dev/null 2>&1
  if is_juicefs_mount; then
    fusermount -uz "${MOUNT_PATH}" 2>/dev/null || umount -l "${MOUNT_PATH}" 2>/dev/null
  fi
  mountpoint -q "${MOUNT_PATH}" && umount "${MOUNT_PATH}" >/dev/null 2>&1
  [[ "${CONTROL_SOCKET}" == /* ]] && rm -f "${CONTROL_SOCKET}"
}

# apply_nofile_limit raises this shell's soft descriptor limit from
# CUBE_CUBESTOR_MAX_OPEN_FILES, so cubestord (started below) and the JuiceFS
# mount container inherit it.
#
# Only the soft limit moves, which is why the unit sets LimitNOFILE to
# "524288:infinity": systemd does not expand ${VAR} in unit files, and lowering
# the hard limit there would cap every later raise. soft:hard keeps the
# historical default as the floor while leaving room for the env override.
apply_nofile_limit() {
  local want="${CUBE_CUBESTOR_MAX_OPEN_FILES:-}" soft hard
  soft="$(ulimit -Sn)"
  hard="$(ulimit -Hn)"
  if [[ -z "${want}" ]]; then
    log "descriptor limit soft=${soft} hard=${hard} (CUBE_CUBESTOR_MAX_OPEN_FILES unset)"
    return 0
  fi
  # Validate shape first: `(( want > 0 ))` on a non-numeric value is a fatal
  # arithmetic error under `set -u`, so the regex must gate it on its own line
  # instead of sharing an `A && B || C` chain.
  [[ "${want}" =~ ^[0-9]+$ ]] \
    || die "CUBE_CUBESTOR_MAX_OPEN_FILES must be a positive integer (got '${want}')"
  (( want > 0 )) \
    || die "CUBE_CUBESTOR_MAX_OPEN_FILES must be a positive integer (got '${want}')"
  if [[ "${hard}" != "unlimited" ]] && (( want > hard )); then
    log "CUBE_CUBESTOR_MAX_OPEN_FILES=${want} exceeds the hard limit ${hard}; raising to ${hard} instead"
    want="${hard}"
  fi
  # shellcheck disable=SC2081 # ulimit reports "unlimited" for infinity.
  if ulimit -Sn "${want}" 2>/dev/null; then
    log "descriptor limit raised to soft=$(ulimit -Sn) hard=${hard}"
  else
    # Not fatal: the inherited value is the documented 524288 default, only
    # extreme density needs more, and failing the unit would take the whole
    # data plane down for a tuning knob.
    log "WARNING: could not raise the descriptor soft limit to ${want} (hard=${hard}); continuing with soft=${soft}"
  fi
}

# Wait only for the Redis on this host.
ensure_local_cubestor_redis() {
  local meta_url="$1"
  local redis_password="" redis_host="" redis_port="" container="cube-sandbox-cubestor-redis"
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
  docker container inspect "${container}" >/dev/null 2>&1 \
    || die "dedicated Cubestor Redis ${container} is missing; run scripts/cubestor/init.sh on the control node"
  docker start "${container}" >/dev/null 2>&1 || true
  local _
  for _ in $(seq 1 30); do
    docker exec "${container}" redis-cli -a "${redis_password}" ping 2>/dev/null |
      grep -qx PONG && return 0
    sleep 1
  done
  die "dedicated Cubestor Redis did not become ready; check docker logs ${container}"
}

is_endpoint_ready() {
  local endpoint="$1"
  if [[ "${endpoint}" == /* ]]; then
    [[ -S "${endpoint}" ]]
    return $?
  fi
  local host="${endpoint%:*}"
  local port="${endpoint##*:}"
  [[ -n "${host}" && "${port}" =~ ^[0-9]+$ ]] && (exec 3<>"/dev/tcp/${host}/${port}") >/dev/null 2>&1
}

# write_cubestor_conf emits the config shared by cubestord and cubestorcli.
# It is rewritten on every start so the file always matches .one-click.env:
# that file is the single source of truth, and cubestor.conf is a derived
# artifact. Hand edits to cubestor.conf are lost on the next service restart.
write_cubestor_conf() {
  local dir
  dir="$(dirname "${CUBESTOR_CONF}")"
  mkdir -p "${dir}"
  local verify_crc_enabled=0
  case "${CUBE_CUBESTOR_VERIFY_CRC:-false}" in
    true|TRUE|1|yes|YES|on|ON) verify_crc_enabled=1 ;;
    false|FALSE|0|no|NO|off|OFF|"") verify_crc_enabled=0 ;;
    *) die "unsupported CUBE_CUBESTOR_VERIFY_CRC '${CUBE_CUBESTOR_VERIFY_CRC}' (expected true or false)" ;;
  esac
  local verify_policy="${CUBE_CUBESTOR_VERIFY_POLICY:-abort}"
  if [[ "${verify_crc_enabled}" == "1" ]]; then
    case "${verify_policy}" in
      off|warn|error|abort|fence) ;;
      *) die "unsupported CUBE_CUBESTOR_VERIFY_POLICY '${verify_policy}' (expected off, warn, error, abort, or fence)" ;;
    esac
  fi
  local tmp
  tmp="$(mktemp "${CUBESTOR_CONF}.XXXXXX")"
  {
    cat <<EOF
# Generated by cubestor-mount.sh on every start from .one-click.env.
# Shared by cubestord and cubestorcli. Edit .one-click.env, not this file.
[common]
threads = ${CUBE_CUBESTOR_THREADS:-16}
pidfile = ${CUBESTORD_PIDFILE:-/run/cubestor/cubestord.pid}
log-level = ${CUBE_CUBESTOR_LOG_LEVEL:-info}
log-file = ${CUBESTOR_LOG_FILE}
stats-file = ${CUBESTORD_STATS_FILE:-/run/cubestor/cubestord.stats}
control-socket = ${CONTROL_SOCKET}
EOF
    if [[ "${verify_crc_enabled}" == "1" ]]; then
      printf 'verify-policy = %s\n' "${verify_policy}"
    fi
    cat <<EOF

[frontend]
EOF
    case "${FRONTEND_TYPE}" in
      nvme)
        cat <<EOF
type = nvme
listen = 127.0.0.1:${NVME_PORT}
io-queues = ${NVME_IO_QUEUES}
EOF
        ;;
      nbd)
        cat <<EOF
type = nbd
listen = 127.0.0.1:${NBD_PORT}
EOF
        ;;
      *)
        rm -f "${tmp}"
        die "unsupported CUBE_CUBESTOR_FRONTEND '${FRONTEND_TYPE}' (expected nbd or nvme)"
        ;;
    esac
    cat <<EOF

[backend]
type = overlay
local-dir = ${LOCAL_DIR}
shared-dir = ${MOUNT_PATH}
follow = true
EOF
    # Backend tuning. Emitted only when set, so cubestord's own defaults stay in
    # charge otherwise; anything written here must come from .one-click.env.
    # reclaim-low/high accept a size suffix in the env (10G, 100G) because that
    # matches CUBE_CUBESTOR_LOCAL_QUOTA, but cubestord only reads bare MiB, so
    # they are normalised here instead of at every call site.
    local key var value parsed status
    for key in reclaim reclaim-low reclaim-high reclaim-interval \
               shared-fallback-low shared-fallback-high \
               shared-cache shared-cache-max-io; do
      var="CUBE_CUBESTOR_$(tr 'a-z-' 'A-Z_' <<<"${key}")"
      value="${!var:-}"
      [[ -n "${value}" ]] || continue
      case "${key}" in
        reclaim-low|reclaim-high)
          # Keep the original text for the error: a failing command substitution
          # would otherwise replace it with empty output before the message.
          # `||` is required so `set -e` does not abort on the parser's
          # non-zero "disabled" / "invalid" statuses before we can branch.
          status=0
          parsed="$(cubestor_quota_parse_mib "${value}")" || status=$?
          if [[ "${status}" -eq 0 ]]; then
            value="${parsed}"
          elif [[ "${value}" == "0" ]]; then
            value=0
          else
            rm -f "${tmp}"
            die "${var}='${value}' is not a size (use e.g. 10G or 10240)"
          fi
          ;;
      esac
      printf '%s = %s\n' "${key}" "${value}"
    done
    if [[ -n "${CUBE_CUBESTOR_SYNC_IOPS:-}" || -n "${CUBE_CUBESTOR_SYNC_BANDWIDTH:-}" ]]; then
      printf '\n[cli]\n'
      [[ -n "${CUBE_CUBESTOR_SYNC_IOPS:-}" ]] && printf 'sync-iops = %s\n' "${CUBE_CUBESTOR_SYNC_IOPS}"
      [[ -n "${CUBE_CUBESTOR_SYNC_BANDWIDTH:-}" ]] && printf 'sync-bandwidth = %s\n' "${CUBE_CUBESTOR_SYNC_BANDWIDTH}"
    fi
  } > "${tmp}"
  chmod 0644 "${tmp}"
  mv -f "${tmp}" "${CUBESTOR_CONF}"
  log "wrote cubestor config ${CUBESTOR_CONF} (frontend=${FRONTEND_TYPE})"
}

do_start() {
  local option
  for option in ${EXTRA_OPTS}; do
    case "${option}" in
      --writeback=false|--writeback=False|--writeback=FALSE|--writeback=0|--writeback=f|--writeback=F) ;;
      --writeback|--writeback=*) die "Cubestor requires JuiceFS writeback disabled; set CUBE_CUBESTOR_MOUNT_OPTS=--writeback=false" ;;
    esac
  done
  trap stop_components EXIT INT TERM
  command -v docker >/dev/null 2>&1 || die "docker is not installed"
  cubestor_derive_meta_defaults "${ONE_CLICK_DEPLOY_ROLE:-control}"
  [[ -n "${CUBE_CUBESTOR_META_URL:-}" ]] || die "CUBE_CUBESTOR_META_URL is not set"
  ensure_local_cubestor_redis "${CUBE_CUBESTOR_META_URL}"
  command -v modprobe >/dev/null 2>&1 || die "modprobe is not installed"
  if [[ ! -c /dev/fuse ]]; then
    modprobe fuse >/dev/null 2>&1 || true
  fi
  [[ -c /dev/fuse ]] || die "/dev/fuse is not available"
  [[ "${CACHE_SIZE_MB}" =~ ^[0-9]+$ ]] || die "CUBE_CUBESTOR_CACHE_SIZE_MB must be an integer"

  # Raise the descriptor limit for cubestord and its JuiceFS child. The unit
  # ships LimitNOFILE=524288:infinity so the hard limit is the kernel ceiling and
  # this needs no CAP_SYS_RESOURCE; only the soft limit moves, to the value the
  # operator configured. Failing to raise it is not fatal: the default 524288 is
  # enough for the documented density, only extreme cases need more.
  apply_nofile_limit

  # Before anything touches the filesystem: an existing cubestor.conf wins over
  # .one-click.env, so pick up its local-dir / shared-dir / frontend first.
  write_cubestor_conf

  case "${FRONTEND_TYPE}" in
    nbd)
      modprobe nbd nbds_max="${CUBE_CUBESTOR_NBDS_MAX:-1000}" max_part="${CUBE_CUBESTOR_NBD_MAX_PART:-15}"
      ;;
    nvme)
      modprobe nvme-tcp
      ;;
    *)
      die "unsupported CUBE_CUBESTOR_FRONTEND '${FRONTEND_TYPE}' (expected nbd or nvme)"
      ;;
  esac
  mkdir -p "${LOCAL_DIR}" "${MOUNT_PATH}" "${CACHE_DIR}" "${CUBESTORD_RUN_DIR}"
  # cubestord opens log-file with create(true) but does not create parents, and
  # an upgrade that only re-runs this script may predate the installer's
  # /data/log/cubestor entry.
  mkdir -p "$(dirname "${CUBESTOR_LOG_FILE}")"
  [[ "${CONTROL_SOCKET}" == /* ]] && mkdir -p "$(dirname "${CONTROL_SOCKET}")"
  [[ "$(findmnt -rn -T "${LOCAL_DIR}" -o FSTYPE)" == "xfs" ]] \
    || die "${LOCAL_DIR} must be backed by XFS"

  # Cap the local layer before cubestord starts opening images: a quota that
  # appears later would let the first sandboxes overrun it. Re-applied on every
  # start, so editing CUBE_CUBESTOR_LOCAL_QUOTA and restarting the unit is all
  # an operator needs to change the limit (a shrink below current usage is
  # refused by the helper rather than leaving writes failing with EDQUOT).
  cubestor_quota_apply "${LOCAL_DIR}" "${CUBE_CUBESTOR_LOCAL_QUOTA:-}" \
    "${CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID:-}" || true

  is_juicefs_mount && {
    fusermount -uz "${MOUNT_PATH}" 2>/dev/null || umount -l "${MOUNT_PATH}" 2>/dev/null || true
  }
  ensure_shared_mountpoint
  docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true

  local -a meta_env_args=()
  if [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
    export META_PASSWORD="${CUBE_CUBESTOR_META_PASSWORD}"
    meta_env_args+=(--env META_PASSWORD)
  fi
  log "mounting JuiceFS at ${MOUNT_PATH}"
  # shellcheck disable=SC2086 # READ_OPTS and EXTRA_OPTS are option lists.
  docker run --rm --name "${CONTAINER_NAME}" \
    --device /dev/fuse \
    --cap-add SYS_ADMIN \
    "${meta_env_args[@]}" \
    --mount "type=bind,source=${MOUNT_PATH},target=${MOUNT_PATH},bind-propagation=rshared" \
    --mount "type=bind,source=${CACHE_DIR},target=${CACHE_DIR}" \
    --entrypoint juicefs \
    "${JFS_IMAGE}" mount \
    --no-usage-report \
    --cache-dir "${CACHE_DIR}" \
    --cache-size "${CACHE_SIZE_MB}" \
    ${READ_OPTS} \
    ${EXTRA_OPTS} \
    "${CUBE_CUBESTOR_META_URL}" "${MOUNT_PATH}" &
  JFS_PID=$!

  for _ in $(seq 1 "${CUBE_CUBESTOR_MOUNT_WAIT_SECONDS:-30}"); do
    is_juicefs_mount && break
    kill -0 "${JFS_PID}" 2>/dev/null || die "JuiceFS mount container exited"
    sleep 1
  done
  is_juicefs_mount || die "${MOUNT_PATH} is not a JuiceFS mount"

  [[ "${CONTROL_SOCKET}" == /* ]] && rm -f "${CONTROL_SOCKET}"
  local log_dir ctl_dir nofile_soft nofile_hard
  log_dir="$(dirname "${CUBESTOR_LOG_FILE}")"
  local -a cubestord_mounts=(
    --mount "type=bind,source=${LOCAL_DIR},target=${LOCAL_DIR}"
    --mount "type=bind,source=${MOUNT_PATH},target=${MOUNT_PATH},bind-propagation=rslave"
    --mount "type=bind,source=${CUBESTORD_RUN_DIR},target=${CUBESTORD_RUN_DIR}"
    --mount "type=bind,source=${log_dir},target=${log_dir}"
    --mount "type=bind,source=${CUBESTOR_CONF},target=${CUBESTOR_CONF},readonly"
  )
  if [[ "${CONTROL_SOCKET}" == /* ]]; then
    ctl_dir="$(dirname "${CONTROL_SOCKET}")"
    if [[ "${ctl_dir}" == "/run" || "${ctl_dir}" == "/var/run" || "${ctl_dir}" == "/" ]]; then
      die "containerized cubestord refuses to bind-mount host '${ctl_dir}'; set CUBE_CUBESTOR_CONTROL_SOCKET=${CUBESTORD_RUN_DIR}/cubestord.ctl"
    fi
    if [[ "${ctl_dir}" != "${CUBESTORD_RUN_DIR}" ]]; then
      cubestord_mounts+=(--mount "type=bind,source=${ctl_dir},target=${ctl_dir}")
    fi
  fi
  # Prefer an exact local image reference (supports preloaded/offline images),
  # and pull synchronously before backgrounding `docker run` so image download
  # time does not trip the short control-socket readiness wait loop below.
  if docker image inspect "${CUBESTORD_IMAGE}" >/dev/null 2>&1; then
    log "using local image ${CUBESTORD_IMAGE}"
  else
    log "local image not found; pulling ${CUBESTORD_IMAGE}"
    docker pull "${CUBESTORD_IMAGE}" >/dev/null || \
      die "pull failed for ${CUBESTORD_IMAGE} and no local copy is cached; check registry reachability and credentials (or set MIRROR=cn / CUBE_CUBESTOR_CUBESTORD_IMAGE)"
  fi
  nofile_soft="$(ulimit -Sn)"
  nofile_hard="$(ulimit -Hn)"
  [[ "${nofile_hard}" =~ ^[0-9]+$ ]] || nofile_hard="${nofile_soft}"
  docker rm -f "${CUBESTORD_CONTAINER_NAME}" >/dev/null 2>&1 || true
  log "starting cubestord container ${CUBESTORD_CONTAINER_NAME} (image=${CUBESTORD_IMAGE}, frontend=${FRONTEND_TYPE}, control=${CONTROL_SOCKET}, nofile=${nofile_soft}:${nofile_hard})"
  docker run --rm --name "${CUBESTORD_CONTAINER_NAME}" \
    --network host \
    --pid host \
    --cap-drop ALL \
    --security-opt no-new-privileges:true \
    --ulimit "nofile=${nofile_soft}:${nofile_hard}" \
    "${cubestord_mounts[@]}" \
    "${CUBESTORD_IMAGE}" \
    -c "${CUBESTOR_CONF}" &
  CUBESTORD_PID=$!
  for _ in $(seq 1 50); do
    if is_endpoint_ready "${CONTROL_SOCKET}"; then
      break
    fi
    kill -0 "${CUBESTORD_PID}" 2>/dev/null || die "cubestord exited before becoming ready (${CONTROL_SOCKET})"
    sleep 0.1
  done
  is_endpoint_ready "${CONTROL_SOCKET}" || die "cubestord did not become ready on ${CONTROL_SOCKET}"
  log "Cubestor data plane is ready"

  local rc=0
  wait -n "${JFS_PID}" "${CUBESTORD_PID}" || rc=$?
  die "Cubestor child process exited unexpectedly (status=${rc})"
}

case "${1:-}" in
  start) do_start ;;
  stop) stop_components ;;
  cleanup-stale-nbd) cleanup_nbd_devices stale ;;
  list-stale-nbd) cleanup_nbd_devices list ;;
  *) die "usage: $0 start|stop|cleanup-stale-nbd|list-stale-nbd" ;;
esac
