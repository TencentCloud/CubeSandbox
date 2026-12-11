#!/usr/bin/env bash
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
# Verify the Cubestor JuiceFS mount, cubestord readiness, and an end-to-end volume.
#
#   check.sh        end-to-end volume check (needs a working Cubestor node)
#   check.sh dep    prerequisite check (kernel modules / FUSE / XFS),
#                   safe to run before init.sh or mount.sh has ever executed on this host

set -euo pipefail
PREFIX="${CUBE_INSTALL_PREFIX:-/usr/local/services/cubetoolbox}"
ENV_FILE="${PREFIX}/.one-click.env"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../common/cubestor_quota.sh
source "${SCRIPT_DIR}/../common/cubestor_quota.sh"

if [[ -t 1 ]] && [[ -z "${NO_COLOR:-}" ]] && [[ "${TERM:-}" != "dumb" ]]; then
  GREEN=$'\033[32m' YELLOW=$'\033[33m' RED=$'\033[31m' NC=$'\033[0m'
else
  GREEN='' YELLOW='' RED='' NC=''
fi

log() { printf '[cubestor-check] %s\n' "$*"; }
die() { printf '[cubestor-check] ERROR: %s\n' "$*" >&2; exit 1; }
warn() {
  if [[ -t 2 ]] && [[ -z "${NO_COLOR:-}" ]] && [[ "${TERM:-}" != "dumb" ]]; then
    printf '\033[33m[cubestor-check] WARNING: %s\033[0m\n' "$*" >&2
  else
    printf '[cubestor-check] WARNING: %s\n' "$*" >&2
  fi
}
dep_ok() { printf '  %s[ OK ]%s %s\n' "${GREEN}" "${NC}" "$*"; }
dep_warn() { printf '  %s[WARN]%s %s\n' "${YELLOW}" "${NC}" "$*"; }
dep_fail() { printf '  %s[FAIL]%s %s\n' "${RED}" "${NC}" "$*"; }

# Walk up from PATH until an existing directory is found. Needed by `check.sh dep`
# when it runs before install.sh/mount.sh has created CUBE_CUBESTOR_LOCAL_DIR.
resolve_existing_dir() {
  local p="$1" parent
  while [[ -n "${p}" && ! -d "${p}" ]]; do
    parent="${p%/*}"
    [[ "${parent}" == "${p}" ]] && break
    p="${parent:-/}"
  done
  [[ -d "${p}" ]] && printf '%s' "${p}"
}

# Load .one-click.env defaults for `check.sh dep` without failing when the file
# does not exist yet and without overriding explicit caller environment values.
dep_load_env_defaults() {
  [[ -f "${ENV_FILE}" ]] || return 0
  local had_local="${CUBE_CUBESTOR_LOCAL_DIR+set}" saved_local="${CUBE_CUBESTOR_LOCAL_DIR-}"
  local had_quota="${CUBE_CUBESTOR_LOCAL_QUOTA+set}" saved_quota="${CUBE_CUBESTOR_LOCAL_QUOTA-}"
  set -a
  # shellcheck disable=SC1090
  source "${ENV_FILE}"
  set +a
  if [[ "${had_local}" == "set" ]]; then
    CUBE_CUBESTOR_LOCAL_DIR="${saved_local}"
  fi
  if [[ "${had_quota}" == "set" ]]; then
    CUBE_CUBESTOR_LOCAL_QUOTA="${saved_quota}"
  fi
}

action="${1:-}"
case "${action}" in
  ''|dep) ;;
  *) die "usage: $0 [dep]" ;;
esac

[[ "$(id -u)" -eq 0 ]] || die "run as root"

# Load a kernel module and report whether it is usable. Loading is deliberate:
# mount.sh does the same, and a module that cannot load is exactly what this
# check is meant to surface before anyone wonders why attach fails.
load_module() {
  local module="$1"
  shift
  if modprobe "${module}" "$@" >/dev/null 2>&1; then
    return 0
  fi
  # Already loaded with different parameters still counts as usable.
  [[ -d "/sys/module/${module//-/_}" ]]
}

nbd_device_count() {
  local count=0 dev
  for dev in /dev/nbd*; do
    [[ -b "${dev}" ]] && count=$((count + 1))
  done
  printf '%s' "${count}"
}

# Report one kernel piece as loadable-module-us, built-in, or absent.
#
# A distro may ship nvme_core / nvme_fabrics as modules or compile them into the
# kernel, and `lsmod` only shows the former. modinfo distinguishes the two: a
# built-in still has a modinfo entry but reports filename "(builtin)". Falling
# back to /sys/module covers kernels whose modinfo cannot answer.
dep_check_kmod() {
  local module="$1"
  local filename initstate sysfs

  filename="$(modinfo -F filename "${module}" 2>/dev/null || true)"
  sysfs="/sys/module/${module//-/_}"

  if [[ "${filename}" == "(builtin)" ]] || { [[ -d "${sysfs}" ]] && [[ ! -f "${sysfs}/initstate" ]]; }; then
    dep_ok "${module} built into kernel"
    return 0
  fi

  # Loadable (or already loaded): try to load so a module that is present but
  # not yet inserted is reported ready rather than missing.
  if load_module "${module}"; then
    initstate="$(cat "${sysfs}/initstate" 2>/dev/null || true)"
    case "${initstate}" in
      live|coming) dep_ok "${module} module loaded" ;;
      *) dep_ok "${module} module available" ;;
    esac
    return 0
  fi

  dep_fail "${module} not found (neither a loadable module nor built in)"
  return 1
}

# Prerequisite checks target hosts where Cubestor is not installed yet, so they
# only inspect kernel support and basic commands; Docker, the JuiceFS image,
# and Cubestor binaries are handled by the install/init steps.
run_dep_checks() {
  log "checking Cubestor prerequisites"
  local fatal=0
  local bin

  for bin in modprobe findmnt; do
    if command -v "${bin}" >/dev/null 2>&1; then
      dep_ok "${bin} available"
    else
      dep_fail "missing ${bin}"
      fatal=1
    fi
  done

  if [[ -c /dev/fuse ]]; then
    dep_ok "FUSE ready (/dev/fuse present)"
  elif load_module fuse && [[ -c /dev/fuse ]]; then
    dep_ok "FUSE ready (/dev/fuse present after loading fuse)"
  else
    dep_fail "/dev/fuse missing (kernel FUSE support is required for the shared layer)"
    fatal=1
  fi

  # NVMe-oF/TCP. cubestord serves the target in userspace; the kernel side
  # provides the fabrics interface that attaches the namespace. Three pieces are
  # involved: nvme_core (may be built into the kernel), nvme_fabrics (the
  # fabrics layer), and nvme_tcp (the transport). modprobe nvme-tcp pulls in the
  # other two when they are loadable modules, but any of them can also be
  # compiled in, so each is checked on its own instead of assuming the chain.
  printf '\nNVMe-oF/TCP (CUBE_CUBESTOR_FRONTEND=nvme)\n'
  local mod
  for mod in nvme_core nvme_fabrics nvme_tcp; do
    dep_check_kmod "${mod}" || fatal=1
  done
  if [[ -d /sys/class/nvme-fabrics ]]; then
    dep_ok "/sys/class/nvme-fabrics present"
  else
    dep_fail "/sys/class/nvme-fabrics missing (kernel NVMe fabrics interface not exposed)"
    fatal=1
  fi

  # NBD. nbds_max caps how many block devices a node can export at once.
  printf '\nNBD (CUBE_CUBESTOR_FRONTEND=nbd)\n'
  local nbd_ok=1
  if load_module nbd; then
    dep_ok "nbd module ready"
  else
    dep_fail "nbd module unavailable (kernel lacks NBD support)"
    fatal=1
    nbd_ok=0
  fi
  # nbds_max / max_part are fixed when the module loads, so these are reported
  # as-is. Raising them is a deploy-time decision (see the frontend section),
  # not something this prerequisite check should judge.
  local have_nbds have_part nbd_devs
  have_nbds="$(cat /sys/module/nbd/parameters/nbds_max 2>/dev/null || true)"
  have_part="$(cat /sys/module/nbd/parameters/max_part 2>/dev/null || true)"
  if [[ "${have_nbds}" =~ ^[0-9]+$ ]]; then
    dep_ok "nbds_max=${have_nbds} (max concurrent /dev/nbdN devices)"
  elif ((nbd_ok)); then
    dep_fail "cannot read /sys/module/nbd/parameters/nbds_max"
    fatal=1
  fi
  if [[ "${have_part}" =~ ^[0-9]+$ ]]; then
    dep_ok "max_part=${have_part} (partitions per NBD device)"
  fi
  nbd_devs="$(nbd_device_count)"
  if ((nbd_devs > 0)); then
    dep_ok "${nbd_devs} /dev/nbdN device node(s) available"
  else
    dep_fail "no /dev/nbd* device nodes found"
    fatal=1
  fi

  # XFS local storage & project quota (CUBE_CUBESTOR_LOCAL_DIR / CUBE_CUBESTOR_LOCAL_QUOTA).
  dep_load_env_defaults
  local local_dir="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
  local quota_spec="${CUBE_CUBESTOR_LOCAL_QUOTA-1024G}"
  printf '\nXFS local storage & project quota (%s)\n' "${local_dir}"
  if ! command -v findmnt >/dev/null 2>&1; then
    dep_fail "cannot inspect XFS mount for ${local_dir} without findmnt"
    fatal=1
  else
    local probe_dir fstype mountpoint quota_rc=0
    probe_dir="$(resolve_existing_dir "${local_dir}")"
    if [[ -z "${probe_dir}" ]]; then
      dep_fail "cannot resolve an existing ancestor directory for ${local_dir}"
      fatal=1
    else
      mountpoint="$(findmnt -rn -T "${probe_dir}" -o TARGET 2>/dev/null | head -1)"
      fstype="$(findmnt -rn -T "${probe_dir}" -o FSTYPE 2>/dev/null | head -1)"
      if [[ "${fstype}" != "xfs" ]]; then
        dep_fail "${probe_dir} (${mountpoint:-unknown}) filesystem is '${fstype:-unknown}', expected xfs (Cubestor local layer requires XFS)"
        fatal=1
      else
        dep_ok "${probe_dir} (${mountpoint}) is backed by xfs"
        cubestor_quota_parse_mib "${quota_spec}" >/dev/null 2>&1 || quota_rc=$?
        if (( quota_rc == 2 )); then
          dep_ok "XFS project quota disabled (CUBE_CUBESTOR_LOCAL_QUOTA=${quota_spec:-empty})"
        elif (( quota_rc != 0 )); then
          dep_warn "invalid CUBE_CUBESTOR_LOCAL_QUOTA='${quota_spec}'"
        elif ! command -v xfs_quota >/dev/null 2>&1; then
          dep_warn "xfs_quota not found; local quota will not be enforced on ${mountpoint}"
        elif [[ "$(cubestor_quota_state "${mountpoint}")" == "on" ]]; then
          dep_ok "XFS prjquota enabled on ${mountpoint}"
        else
          dep_warn "${mountpoint} is mounted without XFS prjquota; local quota will not be enforced"
        fi
      fi
    fi
  fi

  printf '\n'
  if ((fatal)); then
    printf '%s[cubestor-check] FAILED: prerequisites not satisfied%s\n' "${RED}" "${NC}"
    return 1
  fi
  printf '%s[cubestor-check] OK: Cubestor prerequisites satisfied%s\n' "${GREEN}" "${NC}"
}

if [[ "${action}" == "dep" ]]; then
  run_dep_checks
  exit 0
fi

[[ -f "${ENV_FILE}" ]] || die "missing ${ENV_FILE}"
set -a
# shellcheck disable=SC1090
source "${ENV_FILE}"
set +a

# The end-to-end check runs on the control node: it is the only machine that
# owns the shared volume, so a compute node has nothing authoritative to report.
[[ "${ONE_CLICK_DEPLOY_ROLE:-control}" != "compute" ]] || die "run this script on the control node"
[[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] \
  || die "set ONE_CLICK_ENABLE_CUBESTOR=1 in ${ENV_FILE}"

local_dir="${CUBE_CUBESTOR_LOCAL_DIR:-/data/cubelet/storage/cubestor/local}"
share_dir="${CUBE_CUBESTOR_SHARE_DIR:-/data/cubelet/storage/cubestor/share}"
frontend="${CUBE_CUBESTOR_FRONTEND:-nvme}"
control_socket="${CUBE_CUBESTOR_CONTROL_SOCKET:-/run/cubestor/cubestord.ctl}"
cubestorcli="${CUBE_CUBESTOR_CUBESTORCLI_PATH:-/usr/local/bin/cubestorcli}"
# cubestord and cubestorcli share this config: it supplies the frontend,
# endpoint, and both directories, so each command below only names the
# operation and object.
cubestor_conf="${CUBE_CUBESTOR_CONFIG_PATH:-${PREFIX}/Cubelet/config/cubestor.conf}"
[[ -f "${cubestor_conf}" ]] || die "missing cubestor config ${cubestor_conf}"
name=".cubestor-check-$$"
device=""

cli() { "${cubestorcli}" -c "${cubestor_conf}" "$@"; }

cleanup() {
  set +e
  [[ -n "${device}" ]] && cli detach --device "${device}" >/dev/null 2>&1
  cli delete --name "${name}" >/dev/null 2>&1
}
trap cleanup EXIT

[[ "${ONE_CLICK_ENABLE_CUBESTOR:-0}" == "1" ]] \
  || die "ONE_CLICK_ENABLE_CUBESTOR is not enabled"
systemctl is-active --quiet cube-sandbox-cubestor.service \
  || die "cube-sandbox-cubestor.service is not active"
findmnt -rn -T "${share_dir}" -o FSTYPE | grep -qx 'fuse.juicefs' \
  || die "${share_dir} is not a JuiceFS mount"
[[ "$(findmnt -rn -T "${local_dir}" -o FSTYPE)" == "xfs" ]] \
  || die "${local_dir} is not backed by XFS"
# Local quota is advisory during end-to-end verification: warn briefly when
# prjquota is unavailable or not yet applied and continue verifying the data plane.
quota_spec="${CUBE_CUBESTOR_LOCAL_QUOTA:-}"
if quota_mib="$(cubestor_quota_parse_mib "${quota_spec}")"; then
  quota_mp="$(cubestor_quota_mountpoint "${local_dir}")"
  if ! command -v xfs_quota >/dev/null 2>&1; then
    warn "local quota ${quota_spec} (${quota_mib}MiB) not enforced: xfs_quota not found"
  elif [[ "$(cubestor_quota_state "${quota_mp}")" != "on" ]]; then
    warn "local quota ${quota_spec} (${quota_mib}MiB) not enforced: ${quota_mp} is not mounted with prjquota"
  else
    quota_conf_id="$(cubestor_quota_dir_project_id "${local_dir}")"
    if [[ -z "${quota_conf_id}" || "${quota_conf_id}" == "0" ]]; then
      warn "local quota ${quota_spec} (${quota_mib}MiB) not applied: ${local_dir} has no XFS project ID"
    else
      read -r quota_used _quota_soft quota_hard \
        <<<"$(cubestor_quota_project_mib "${quota_mp}" "${quota_conf_id}")"
      if (( quota_hard != quota_mib )); then
        warn "local quota mismatch on ${local_dir} (project ${quota_conf_id}): hard limit is ${quota_hard}MiB, expected ${quota_mib}MiB"
      else
        log "local quota ${quota_mib}MiB in effect (project ${quota_conf_id}, ${quota_used}MiB used)"
      fi
    fi
  fi
fi
if [[ "${control_socket}" == /* ]]; then
  [[ -S "${control_socket}" ]] || die "missing cubestord control socket ${control_socket}"
else
  ctl_host="${control_socket%:*}"
  ctl_port="${control_socket##*:}"
  (exec 3<>"/dev/tcp/${ctl_host}/${ctl_port}") >/dev/null 2>&1 \
    || die "cubestord control endpoint ${control_socket} is unreachable"
fi
[[ -x "${cubestorcli}" ]] || die "cubestorcli is not executable: ${cubestorcli}"

cli create --size 4M --name "${name}" >/dev/null
out="$(cli attach --name "${name}")"
device="$(awk '/^device / {print $2}' <<<"${out}")"
[[ -n "${device}" && -b "${device}" ]] || die "cubestorcli returned no block device: ${out}"
printf 'cubestor-ok\n' | dd of="${device}" bs=4K conv=fsync,notrunc status=none
# Read back exactly the marker length: reading a full block would pull trailing
# NUL bytes into the variable and bash drops them with a warning.
readback="$(dd if="${device}" bs=11 count=1 status=none)"
[[ "${readback}" == "cubestor-ok" ]] || die "Cubestor (${frontend}) read/write verification failed"
cli flush --device "${device}" >/dev/null
cli detach --device "${device}" >/dev/null
device=""
cli check --name "${name}" >/dev/null \
  || log "local data is dirty as expected before a publish/sync operation"

log "end-to-end ${frontend} create/write/read/flush/detach passed"

# Report the node's Cubestor layout in the same spirit as cube-jfs/check.sh: the
# shared volume's identity first, then where this node keeps its own copies.
echo
echo "Cubestor backend"
echo "  Frontend:        ${frontend}"
echo "  Control endpoint: ${control_socket}"
echo "  Config:          ${cubestor_conf}"
echo "  Shared mount:    ${share_dir}"
echo "  Meta engine:     ${CUBE_CUBESTOR_META_URL:-<unknown>}"
if [[ -n "${CUBE_CUBESTOR_META_URL:-}" ]]; then
  image="${CUBE_CUBESTOR_JFS_IMAGE:-}"
  if [[ -z "${image}" ]]; then
    if [[ "${MIRROR:-}" == "cn" ]]; then
      image="cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
    else
      image="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2"
    fi
  fi
  if command -v docker >/dev/null 2>&1 && command -v python3 >/dev/null 2>&1; then
    status_json="$(mktemp)"
    meta_env_args=()
    if [[ -n "${CUBE_CUBESTOR_META_PASSWORD:-}" ]]; then
      export META_PASSWORD="${CUBE_CUBESTOR_META_PASSWORD}"
      meta_env_args+=(--env META_PASSWORD)
    fi
    if docker run --rm "${meta_env_args[@]}" --entrypoint juicefs "${image}" \
        status "${CUBE_CUBESTOR_META_URL}" >"${status_json}" 2>/dev/null && [[ -s "${status_json}" ]]; then
      python3 - "${status_json}" <<'PY' || true
import json
import sys


def human(n):
    try:
        value = float(n)
    except (TypeError, ValueError):
        return str(n)
    for unit in ("B", "KiB", "MiB", "GiB", "TiB"):
        if value < 1024 or unit == "TiB":
            return f"{value:.1f} {unit}" if unit != "B" else f"{int(value)} B"
        value /= 1024


raw = open(sys.argv[1], encoding="utf-8", errors="replace").read()
start = raw.find("{")
if start < 0:
    raise SystemExit(0)
status, _ = json.JSONDecoder().raw_decode(raw[start:])
setting = status.get("Setting") or {}
stat = status.get("Stat") or {}
sessions = status.get("Sessions") or []

print("\nJuiceFS volume")
print(f"  Name:           {setting.get('Name', '-')}")
print(f"  Storage:        {setting.get('Storage', '-')}")
print(f"  Bucket:         {setting.get('Bucket', '-')}")
print(f"  Active clients: {len(sessions)}")
used = stat.get("UsedSpace", "-")
print(f"  Used space:     {human(used) if used != '-' else '-'}")

print("\nActive client sessions")
if not sessions:
    print("  (none)")
else:
    headers = ("SID", "CLIENT HOST", "REPORTED ADDRESSES", "MOUNT PATH", "MOUNT TIME")
    rows = []
    for session in sessions:
        rows.append((
            str(session.get("Sid", "-")),
            str(session.get("HostName", "-")),
            ",".join(session.get("IPAddrs") or []) or "-",
            str(session.get("MountPoint", "-")),
            str(session.get("MountTime", "-")),
        ))
    widths = [max(len(headers[i]), *(len(row[i]) for row in rows)) for i in range(len(headers))]
    print("  " + "  ".join(headers[i].ljust(widths[i]) for i in range(len(headers))))
    print("  " + "  ".join("-" * width for width in widths))
    for row in rows:
        print("  " + "  ".join(row[i].ljust(widths[i]) for i in range(len(headers))))
    print("\nNote: CLIENT HOST and REPORTED ADDRESSES come from the JuiceFS mount")
    print("container. Under Docker bridge networking they are container-side values,")
    print("not necessarily the node management IP.")
PY
    fi
    rm -f "${status_json}"
  fi
fi

echo
echo "Node-local layer"
echo "  Directory:       ${local_dir}"
local_free="$(df -h --output=avail "${local_dir}" 2>/dev/null | tail -1 | tr -d ' ')"
local_size="$(df -h --output=size "${local_dir}" 2>/dev/null | tail -1 | tr -d ' ')"
local_used="$(df -h --output=pcent "${local_dir}" 2>/dev/null | tail -1 | tr -d ' ')"
echo "  Filesystem:      $(findmnt -rn -T "${local_dir}" -o FSTYPE) (${local_used:-?} used, ${local_free:-?} free of ${local_size:-?})"
local_bytes="$(du -sb "${local_dir}" 2>/dev/null | cut -f1 || true)"
if [[ "${local_bytes}" =~ ^[0-9]+$ ]]; then
  echo "  Data:            $(numfmt --to=iec --suffix=B "${local_bytes}" 2>/dev/null || echo "${local_bytes} bytes")"
fi
# reclaim / shared-fallback live in cubestor.conf, which cubestord owns; read
# the effective values instead of guessing so the report matches runtime. A key
# absent from the file means cubestord's own default applies (reclaim=1), which
# is what happens when .one-click.env leaves CUBE_CUBESTOR_RECLAIM unset.
conf_reclaim="$(sed -n 's/^[[:space:]]*reclaim[[:space:]]*=[[:space:]]*//p' "${cubestor_conf}" 2>/dev/null | head -1)"
conf_fallback_low="$(sed -n 's/^[[:space:]]*shared-fallback-low[[:space:]]*=[[:space:]]*//p' "${cubestor_conf}" 2>/dev/null | head -1)"
echo "  Reclaim level:   ${conf_reclaim:-1 (cubestord default)}"
echo "  Escape writes:   shared-fallback-low=${conf_fallback_low:-2048 MiB (default)}"
echo "  Local quota:     $(cubestor_quota_describe "${local_dir}")"
echo "  Read cache:      ${CUBE_CUBESTOR_CACHE_DIR:-/data/cubelet/cubestor-jfs-cache}"
cache_bytes="$(du -sb "${CUBE_CUBESTOR_CACHE_DIR:-/data/cubelet/cubestor-jfs-cache}" 2>/dev/null | cut -f1 || true)"
if [[ "${cache_bytes}" =~ ^[0-9]+$ ]]; then
  echo "  Cache used:      $(numfmt --to=iec --suffix=B "${cache_bytes}" 2>/dev/null || echo "${cache_bytes} bytes") of ${CUBE_CUBESTOR_CACHE_SIZE_MB:-102400} MiB limit"
fi
