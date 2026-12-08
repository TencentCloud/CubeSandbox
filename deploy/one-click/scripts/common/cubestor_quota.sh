# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
# shellcheck shell=bash
#
# XFS project (directory) quota helpers for Cubestor's node-local layer.
#
# Cubestor keeps every sandbox overlay on the local data disk
# (CUBE_CUBESTOR_LOCAL_DIR). Without a quota that directory competes with the
# rest of /data/cubelet for the whole filesystem, and the only protection is
# cubestord's best-effort reclaim, which reacts after the space is already
# gone. A project quota caps the directory at a fixed size, and because
# statvfs() then reports the quota instead of the filesystem, cubestord's
# reclaim watermarks are derived from the cap automatically.
#
# Sourced by:
#   install.sh                         (warns during install preflight)
#   scripts/systemd/cubestor-mount.sh  (applies it on every service start)
#   scripts/cubestor/check.sh          (reports and verifies it)
#
# Only function definitions live here; source-time side effects would leak into
# callers with different logging conventions.

if [[ "${CUBESTOR_QUOTA_LIB_LOADED:-0}" == "1" ]]; then
  return 0
fi
CUBESTOR_QUOTA_LIB_LOADED=1

# Project ID handed to the local dir when it does not carry one yet. Fixed so a
# restart reuses the same quota instead of allocating a new project each time;
# override with CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID when it collides with a
# project tree someone else already registered on the same filesystem.
CUBESTOR_QUOTA_DEFAULT_PROJECT_ID=4242

cubestor_quota_log() { printf '[cubestor-quota] %s\n' "$*"; }
cubestor_quota_warn() { printf '[cubestor-quota] WARNING: %s\n' "$*" >&2; }

# Parse a human size into whole MiB.
#
# Accepted: "20G", "20g", "20480M", "20GiB", "20480MiB", plus "0"/"off"/"" to
# disable. xfs_quota itself only understands bare m/g suffixes -- "20GB" and
# "20GiB" are rejected there -- so every value is normalised to MiB before it
# reaches the tool.
#
# A bare number means MiB, matching the sibling CUBE_CUBESTOR_CACHE_SIZE_MB knob
# in the same env file (102400 = 102400 MiB = 100 GiB). Reading it as bytes would
# silently round small values down to a 0 MiB quota, i.e. no limit at all.
#
# Returns 0 with MiB on stdout, 2 for "disabled", 1 on garbage.
cubestor_quota_parse_mib() {
  local raw="${1:-}"
  local value unit number

  # Trim surrounding whitespace so " 20G " from a hand-edited env file works.
  value="$(printf '%s' "${raw}" | tr -d '[:space:]')"
  case "${value,,}" in
    ''|0|off|none|disabled) return 2 ;;
  esac

  # Unit is matched case-insensitively ("20g" and "20G" are the same) and the
  # optional iB/B tail is cosmetic -- xfs_quota only accepts bare m/g itself.
  if [[ ! "${value}" =~ ^([0-9]+)([KMGTPkmgtp]?)([Ii]?[Bb]?)$ ]]; then
    return 1
  fi
  number="${BASH_REMATCH[1]}"
  unit="${BASH_REMATCH[2]^^}"

  # Bash arithmetic is 64-bit; a value this long is a typo, not a size.
  [[ "${#number}" -le 15 ]] || return 1

  local mib
  case "${unit}" in
    '') mib="$((10#${number}))" ;;
    K) mib="$((10#${number} / 1024))" ;;
    M) mib="$((10#${number}))" ;;
    G) mib="$((10#${number} * 1024))" ;;
    T) mib="$((10#${number} * 1024 * 1024))" ;;
    P) mib="$((10#${number} * 1024 * 1024 * 1024))" ;;
    *) return 1 ;;
  esac
  # Rounding a sub-MiB request down to 0 would disable the cap instead of
  # tightening it, which is the opposite of what the operator asked for.
  [[ "${mib}" -gt 0 ]] || return 1
  printf '%s' "${mib}"
}

# Mount point that backs PATH, or empty when PATH is not on a live mount.
#
# xfs_quota must be pointed at the mount point: handed a plain subdirectory it
# fails with "cannot setup path for mount ... No such device or address". A
# bind mount of the same filesystem is fine, which matters because
# CUBE_CUBESTOR_LOCAL_DIR may itself be bind-mounted.
cubestor_quota_mountpoint() {
  local path="$1"
  [[ -d "${path}" ]] || return 1
  findmnt -rn -T "${path}" -o TARGET 2>/dev/null | head -1
}

# Project quota accounting+enforcement state of MOUNTPOINT: prints "on"/"off".
#
# XFS only activates quotas at mount time: `mount -o remount,prjquota` on a
# filesystem mounted with noquota silently succeeds and leaves quota off, so
# this is the only reliable signal and a noquota mount is not an error by
# itself.
cubestor_quota_state() {
  local mountpoint="$1" out
  command -v xfs_quota >/dev/null 2>&1 || { printf 'off'; return 0; }
  out="$(xfs_quota -x -c 'state -p' "${mountpoint}" 2>/dev/null || true)"
  if [[ "${out}" == *"Accounting: ON"* && "${out}" == *"Enforcement: ON"* ]]; then
    printf 'on'
  else
    printf 'off'
  fi
}

# Current project ID of PATH, or empty when it has none / cannot be read.
cubestor_quota_dir_project_id() {
  local path="$1" out
  command -v xfs_io >/dev/null 2>&1 || return 0
  out="$(xfs_io -c 'stat' "${path}" 2>/dev/null || true)"
  if [[ "${out}" =~ projid[[:space:]]*=[[:space:]]*([0-9]+) ]]; then
    printf '%s' "${BASH_REMATCH[1]}"
  fi
}

# Project usage in MiB: "USED SOFT HARD" (0 0 0 when the ID has no entry).
#
# `quota -p -b -N <id>` prints "DEVICE USED SOFT HARD GRACE FLAGS MOUNTPOINT"
# in 1 KiB block units, so the columns are converted here once instead of in
# every caller.
cubestor_quota_project_mib() {
  local mountpoint="$1" id="$2" out
  command -v xfs_quota >/dev/null 2>&1 || { printf '0 0 0'; return 0; }
  out="$(xfs_quota -x -c "quota -p -b -N ${id}" "${mountpoint}" 2>/dev/null || true)"
  awk '
    NF >= 4 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ && $4 ~ /^[0-9]+$/ {
      printf "%d %d %d", $2 / 1024, $3 / 1024, $4 / 1024
      found = 1
      exit
    }
    END { if (!found) printf "0 0 0" }
  ' <<<"${out}"
}

# Blocks used by project ID on MOUNTPOINT, in MiB. Prints 0 when unknown.
cubestor_quota_project_used_mib() {
  local mountpoint="$1" id="$2" used _rest
  read -r used _rest <<<"$(cubestor_quota_project_mib "${mountpoint}" "${id}")"
  printf '%s' "${used:-0}"
}

# Report whether project ID is already in use by something other than PATH.
#
# Prints "ours" (this dir already carries the ID), "other" (the ID has usage
# elsewhere) or "free".
cubestor_quota_project_owner() {
  local mountpoint="$1" path="$2" id="$3" dir_id used_mib
  dir_id="$(cubestor_quota_dir_project_id "${path}")"
  [[ "${dir_id}" == "${id}" ]] && { printf 'ours'; return 0; }
  used_mib="$(cubestor_quota_project_used_mib "${mountpoint}" "${id}")"
  if [[ "${used_mib}" =~ ^[0-9]+$ ]] && (( used_mib > 0 )); then
    printf 'other'
  else
    printf 'free'
  fi
}

# Attach PATH to a project ID and set soft+hard block limits to MIB.
#
# `project -s` recurses over existing files, so images written before the quota
# existed are accounted too (a plain `-p` would only tag the directory and the
# older files would keep escaping the limit). It is idempotent: re-running it on
# an already-set-up tree is a no-op.
cubestor_quota_set_limit() {
  local mountpoint="$1" path="$2" id="$3" mib="$4"
  xfs_quota -x -c "project -s -p ${path} ${id}" "${mountpoint}" >/dev/null 2>&1 || return 1
  # Soft == hard on purpose: a soft limit only warns for 7 days and statvfs
  # would keep reporting the full quota as available the whole time.
  xfs_quota -x -c "limit -p bsoft=${mib}m bhard=${mib}m ${id}" "${mountpoint}" >/dev/null 2>&1 || return 1
  # Read-back: both commands report success even when the project tree was not
  # actually tagged, so verify the directory really carries the ID.
  [[ "$(cubestor_quota_dir_project_id "${path}")" == "${id}" ]]
}

# Apply CUBE_CUBESTOR_LOCAL_QUOTA to LOCAL_DIR. Never fatal: a node that cannot
# enforce a quota still serves sandboxes, it just lacks the hard cap.
#
# Returns 0 when a quota is in effect (or when none was requested), 1 when a
# quota was requested but could not be applied.
cubestor_quota_apply() {
  local path="$1" raw="$2" id_override="${3:-}"
  local mib rc mountpoint state id owner used_mib

  mib="$(cubestor_quota_parse_mib "${raw}")"
  rc=$?
  if (( rc == 2 )); then
    cubestor_quota_log "local quota disabled (CUBE_CUBESTOR_LOCAL_QUOTA=${raw:-unset})"
    return 0
  fi
  if (( rc != 0 )); then
    cubestor_quota_warn "ignoring CUBE_CUBESTOR_LOCAL_QUOTA='${raw}': expected a size like 20G, 20480M or 20GiB (0/off disables it)"
    return 1
  fi

  if ! command -v xfs_quota >/dev/null 2>&1; then
    cubestor_quota_warn "xfs_quota not found (install xfsprogs); local quota ${mib}MiB not applied"
    return 1
  fi
  mountpoint="$(cubestor_quota_mountpoint "${path}")" || {
    cubestor_quota_warn "${path} is not on a mounted filesystem; local quota ${mib}MiB not applied"
    return 1
  }
  state="$(cubestor_quota_state "${mountpoint}")"
  if [[ "${state}" != "on" ]]; then
    # prjquota is fixed at mount time (remount cannot turn it on), so the only
    # fix is a fstab entry plus a remount. Do not abort the data plane for it.
    cubestor_quota_warn "${mountpoint} (backing ${path}) was not mounted with prjquota, so the local quota cannot be enforced."
    cubestor_quota_warn "add 'prjquota' to its mount options in /etc/fstab, remount, then restart cube-sandbox-cubestor.service. Skipping the ${mib}MiB quota for now."
    return 1
  fi

  id="${id_override:-${CUBESTOR_QUOTA_DEFAULT_PROJECT_ID}}"
  if [[ ! "${id}" =~ ^[0-9]+$ ]] || (( id <= 0 )); then
    cubestor_quota_warn "invalid CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID='${id}'"
    return 1
  fi
  owner="$(cubestor_quota_project_owner "${mountpoint}" "${path}" "${id}")"
  if [[ "${owner}" == "other" ]]; then
    # Reusing someone else's project ID would make their tree share (and
    # consume) this quota, so leave the filesystem alone and say why.
    cubestor_quota_warn "project ID ${id} already tracks another tree on ${mountpoint}; set CUBE_CUBESTOR_LOCAL_QUOTA_PROJECT_ID to an unused ID. Skipping the ${mib}MiB quota."
    return 1
  fi

  used_mib="$(cubestor_quota_project_used_mib "${mountpoint}" "${id}")"
  if [[ "${used_mib}" =~ ^[0-9]+$ ]] && (( used_mib > mib )); then
    # Shrinking below current usage makes every following write fail with
    # EDQUOT immediately; keeping the previous limit is safer than bricking the
    # node, so tell the operator instead of applying it.
    cubestor_quota_warn "${path} already uses ${used_mib}MiB, more than the requested ${mib}MiB quota; keeping the previous limit."
    cubestor_quota_warn "free space (or raise CUBE_CUBESTOR_LOCAL_QUOTA) and restart cube-sandbox-cubestor.service to apply ${mib}MiB."
    return 1
  fi

  if ! cubestor_quota_set_limit "${mountpoint}" "${path}" "${id}" "${mib}"; then
    cubestor_quota_warn "failed to apply the ${mib}MiB project quota (project ${id}) to ${path}"
    return 1
  fi
  cubestor_quota_log "local quota ${mib}MiB applied to ${path} (project ${id} on ${mountpoint}, ${used_mib}MiB in use)"
  return 0
}

# One-line human description of the quota state, for check.sh reports.
cubestor_quota_describe() {
  local path="$1" mountpoint state id used soft hard
  mountpoint="$(cubestor_quota_mountpoint "${path}")" || {
    printf 'not a mounted directory'
    return 0
  }
  state="$(cubestor_quota_state "${mountpoint}")"
  if [[ "${state}" != "on" ]]; then
    printf 'not enforceable (%s mounted without prjquota)' "${mountpoint}"
    return 0
  fi
  id="$(cubestor_quota_dir_project_id "${path}")"
  if [[ -z "${id}" || "${id}" == "0" ]]; then
    printf 'no project quota (project quota enabled on %s)' "${mountpoint}"
    return 0
  fi
  read -r used soft hard <<<"$(cubestor_quota_project_mib "${mountpoint}" "${id}")"
  if (( soft == 0 && hard == 0 )); then
    printf 'project %s, no limit set, used %sMiB' "${id}" "${used}"
  else
    printf 'project %s, soft %sMiB, hard %sMiB, used %sMiB' "${id}" "${soft}" "${hard}" "${used}"
  fi
}
