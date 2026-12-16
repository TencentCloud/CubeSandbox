#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Cleanup host leftovers after `helm uninstall cube -n cube-system` before a
# fresh cube-node install. Run on each compute node (or via a DaemonSet Job).
#
# Usage:
#   sudo ./cleanup-node-host.sh
#   TOOLBOX_ROOT=/usr/local/services/cubetoolbox DATA_CUBELET=/data/cubelet sudo ./cleanup-node-host.sh
set -euo pipefail

TOOLBOX_ROOT="${TOOLBOX_ROOT:-/usr/local/services/cubetoolbox}"
DATA_CUBELET="${DATA_CUBELET:-/data/cubelet}"
DEV_SHM="${DEV_SHM:-/dev/shm}"
DATA_CUBE_SHIM="${DATA_CUBE_SHIM:-/data/cube-shim}"
DATA_CUBE_SHARED="${DATA_CUBE_SHARED:-/data/cube-shared}"
DATA_SHARED="${DATA_SHARED:-/data/shared}"
TMP_CUBE="${TMP_CUBE:-/tmp/cube}"
BOOTSTRAP_STATE="${BOOTSTRAP_STATE:-/var/lib/cube-node-bootstrap}"
ANCHOR_PIN_DIR="${ANCHOR_PIN_DIR:-/run/cube-node-mntns}"
ANCHOR_PIN_FILE="${ANCHOR_PIN_FILE:-${ANCHOR_PIN_DIR}/anchor}"
MOUNTINFO_FILE="${MOUNTINFO_FILE:-/proc/self/mountinfo}"
UMOUNT_RETRY_SLEEP="${UMOUNT_RETRY_SLEEP:-0.2}"
CUBE_NETWORK_CIDR="${CUBE_NETWORK_CIDR:-172.16.0.0/18}"
CUBE_NETWORK_DEVICE="${CUBE_NETWORK_DEVICE:-eth0}"
DRY_RUN="${DRY_RUN:-0}"

log() { printf '[cleanup-node-host] %s\n' "$*"; }

# Execute commands directly without eval so special characters in mountpoints
# or paths (such as single quotes or spaces) can never inject shell syntax.
run() {
  if [[ "${DRY_RUN}" == "1" ]]; then
    printf '[cleanup-node-host] DRY_RUN:'
    printf ' %q' "$@"
    printf '\n'
  else
    printf '[cleanup-node-host] +'
    printf ' %q' "$@"
    printf '\n'
    "$@"
  fi
}

# Collapse repeated slashes and strip trailing slashes (preserving "/" only for root).
normalize_abs_path() {
  local raw="$1"
  [[ -n "${raw}" ]] || return 0
  RAW_PATH="${raw}" awk 'BEGIN {
    p = ENVIRON["RAW_PATH"]
    gsub(/\/+/, "/", p)
    if (length(p) > 1) sub(/\/$/, "", p)
    printf "%s\n", p
  }'
}

validate_cleanup_dir() {
  local name="$1"
  local val="$2"
  if [[ -z "${val}" || "${val}" != /* || "${val}" == "/" || "/${val}/" == *"/../"* || "/${val}/" == *"/./"* ]]; then
    echo "refusing unsafe ${name} path: '${val}'" >&2
    return 1
  fi
}

is_same_or_ancestor() {
  local dir="$1"
  local child="$2"
  [[ -n "${dir}" && -n "${child}" ]] || return 1
  [[ "${child}" == "${dir}" || "${child}" == "${dir}/"* ]]
}

# Shared awk helpers for /proc/self/mountinfo parsing:
# - unescape_mountinfo decodes Linux octal escapes (\040, \011, \134, ...).
# - is_entry_self_bind identifies a true self-bind mount on ANY underlying
#   filesystem (root ext4, separate /data partition, or loopback XFS at
#   /data/cubelet) by comparing backing device ($3) and root ($4) against the
#   parent mount ($2). For example, when /data/cubelet is a loopback XFS mount
#   (dev=7:0, root=/, mp=/data/cubelet), `mount --bind /data/cubelet/state
#   /data/cubelet/state` has dev=7:0, root=/state, mp=/data/cubelet/state, which
#   matches parent_root + relative_path ("/" + "state" == "/state").
#   Non-self-bind operator mounts (different superblock such as NFS/block disk,
#   or cross-directory bind mounts such as /srv/data -> /data/cubelet/op) fail
#   this check and are never unmounted.
MOUNTINFO_AWK_LIB='
function unescape_mountinfo(s,    out, i, len, c, oct, val) {
  out = ""
  len = length(s)
  for (i = 1; i <= len; i++) {
    c = substr(s, i, 1)
    if (c == "\\" && i + 3 <= len) {
      oct = substr(s, i + 1, 3)
      if (oct ~ /^[0-7][0-7][0-7]$/) {
        val = (substr(oct, 1, 1) + 0) * 64 + (substr(oct, 2, 1) + 0) * 8 + (substr(oct, 3, 1) + 0)
        out = out sprintf("%c", val)
        i += 3
        continue
      }
    }
    out = out c
  }
  return out
}

function join_fs_root(base_root, rel) {
  if (rel == "") return base_root
  if (base_root == "/") return "/" rel
  return base_root "/" rel
}

function is_entry_self_bind(id,    pid, pmp, rel, expected) {
  pid = m_parent[id]
  if (pid in m_mp) {
    if (m_dev[id] != m_dev[pid]) return 0
    pmp = m_mp[pid]
    if (m_mp[id] == pmp) {
      rel = ""
    } else if (pmp == "/") {
      rel = substr(m_mp[id], 2)
    } else if (index(m_mp[id], pmp "/") == 1) {
      rel = substr(m_mp[id], length(pmp) + 2)
    } else {
      return 0
    }
    expected = join_fs_root(m_root[pid], rel)
    return (m_root[id] == expected)
  }
  # Fallback for partial mountinfo fixtures without parent mount entries.
  return (m_root[id] == m_mp[id])
}

function parse_mountinfo_fstype(    i) {
  for (i = 7; i <= NF; i++) {
    if ($i == "-" && i + 1 <= NF) {
      return $(i + 1)
    }
  }
  return ""
}

function is_entry_managed_nested(id) {
  return is_entry_self_bind(id) || m_fstype[id] == "fuse.juicefs" || m_fstype[id] == "tmpfs"
}
'

is_mounted() {
  local target
  target="$(normalize_abs_path "$1")"
  [[ -n "${target}" && "${target}" != "/" ]] || return 1
  if [[ -r "${MOUNTINFO_FILE}" ]]; then
    TARGET_PATH="${target}" awk "${MOUNTINFO_AWK_LIB}"'
      BEGIN { p = ENVIRON["TARGET_PATH"] }
      unescape_mountinfo($5) == p { found = 1; exit }
      END { exit !found }
    ' "${MOUNTINFO_FILE}" 2>/dev/null && return 0
  fi
  mountpoint -q -- "${target}" 2>/dev/null
}

# Unmounts $1 with up to 4 retries. Returns 0 if unmounted (or DRY_RUN=1),
# non-zero if still mounted after retries (never aborts under set -e when checked).
unmount_path() {
  local target
  target="$(normalize_abs_path "$1")"
  local attempt
  [[ -n "${target}" && "${target}" != "/" ]] || return 0
  for attempt in 1 2 3 4; do
    if ! is_mounted "${target}"; then
      return 0
    fi
    if [[ "${DRY_RUN}" == "1" ]]; then
      run umount -- "${target}"
      return 0
    fi
    if ! run umount -- "${target}"; then
      if [[ "${attempt}" -lt 4 ]]; then
        sleep "${UMOUNT_RETRY_SLEEP}" 2>/dev/null || sleep 1
      fi
    fi
  done
  if is_mounted "${target}"; then
    log "WARNING: failed to unmount ${target} after 4 attempts"
    return 1
  fi
  return 0
}

# Lists unique managed nested mountpoints (self-binds, Cube-managed
# fuse.juicefs mounts such as ${DATA_CUBELET}/storage/jfs and
# ${DATA_CUBELET}/storage/cubestor/share, or volatile tmpfs scratch mounts
# such as ${DATA_CUBELET}/shimlog, ${DATA_CUBELET}/cleanup, and
# ${DATA_CUBELET}/root/tmpmounts/*) strictly beneath $1, deepest paths first,
# excluding $2 (DATA_SHARED) and anything beneath it.
# Non-managed operator mounts (e.g. NFS, dedicated disks, or cross-directory
# bind mounts) are excluded so cleanup never unmounts or deletes operator data.
list_nested_managed_mounts() {
  local target protected
  target="$(normalize_abs_path "$1")"
  protected="$(normalize_abs_path "${2:-}")"
  [[ -n "${target}" && "${target}" != "/" && -r "${MOUNTINFO_FILE}" ]] || return 0
  TARGET_PREFIX="${target}/" PROTECTED_PATH="${protected}" awk "${MOUNTINFO_AWK_LIB}"'
    BEGIN {
      p = ENVIRON["TARGET_PREFIX"]
      prot = ENVIRON["PROTECTED_PATH"]
      prot_prefix = (prot != "" && prot != "/") ? prot "/" : ""
    }
    {
      id = $1
      m_parent[id] = $2
      m_dev[id] = $3
      m_root[id] = unescape_mountinfo($4)
      m_mp[id] = unescape_mountinfo($5)
      m_fstype[id] = parse_mountinfo_fstype()
      last_id[m_mp[id]] = id
    }
    END {
      for (mp in last_id) {
        if (index(mp, p) != 1 || mp ~ /\n/) continue
        if (prot != "" && (mp == prot || (prot_prefix != "" && index(mp, prot_prefix) == 1))) continue
        if (is_entry_managed_nested(last_id[mp])) {
          printf "%d\t%s\n", length(mp), mp
        }
      }
    }
  ' "${MOUNTINFO_FILE}" 2>/dev/null | sort -t $'\t' -k1,1nr -k2,2r | cut -f2-
}

# Prints offending mountpoint(s) strictly beneath $1 that are outside managed
# cleanup (non-managed operator mounts, $2 / descendants of $2, or newline
# paths). Outputs nothing when all nested mounts are managed.
list_unmanaged_nested_mounts() {
  local target protected
  target="$(normalize_abs_path "$1")"
  protected="$(normalize_abs_path "${2:-}")"
  [[ -n "${target}" && "${target}" != "/" && -r "${MOUNTINFO_FILE}" ]] || return 0
  TARGET_PREFIX="${target}/" PROTECTED_PATH="${protected}" awk "${MOUNTINFO_AWK_LIB}"'
    BEGIN {
      p = ENVIRON["TARGET_PREFIX"]
      prot = ENVIRON["PROTECTED_PATH"]
      prot_prefix = (prot != "" && prot != "/") ? prot "/" : ""
    }
    {
      id = $1
      m_parent[id] = $2
      m_dev[id] = $3
      m_root[id] = unescape_mountinfo($4)
      m_mp[id] = unescape_mountinfo($5)
      m_fstype[id] = parse_mountinfo_fstype()
      last_id[m_mp[id]] = id
    }
    END {
      for (mp in last_id) {
        if (index(mp, p) != 1) continue
        if (prot != "" && (mp == prot || (prot_prefix != "" && index(mp, prot_prefix) == 1))) {
          print mp
          continue
        }
        if (mp ~ /\n/ || !is_entry_managed_nested(last_id[mp])) {
          print mp
        }
      }
    }
  ' "${MOUNTINFO_FILE}" 2>/dev/null | sort
}

# Prints any mountpoint(s) still present strictly beneath $1.
list_remaining_nested_mounts() {
  local target
  target="$(normalize_abs_path "$1")"
  [[ -n "${target}" && "${target}" != "/" && -r "${MOUNTINFO_FILE}" ]] || return 0
  TARGET_PREFIX="${target}/" awk "${MOUNTINFO_AWK_LIB}"'
    BEGIN { p = ENVIRON["TARGET_PREFIX"] }
    {
      mp = unescape_mountinfo($5)
      if (index(mp, p) == 1 && !seen[mp]++) print mp
    }
  ' "${MOUNTINFO_FILE}" 2>/dev/null | sort
}

# Unmounts managed nested mounts (self-binds such as ${DATA_CUBELET}/state,
# Cube-managed fuse.juicefs mounts, and volatile tmpfs scratch mounts) before
# unmounting $1 itself. If any unmanaged, protected (DATA_SHARED), or busy
# nested mount remains beneath $1, skips unmounting $1 and returns 1 so the
# caller skips rm -rf on $1 without aborting the rest of cleanup.
unmount_managed_tree() {
  local target protected sub unmanaged remaining mp rc=0
  target="$(normalize_abs_path "$1")"
  protected="$(normalize_abs_path "${2:-${DATA_SHARED}}")"
  [[ -n "${target}" && "${target}" != "/" ]] || return 1

  while IFS= read -r sub; do
    [[ -n "${sub}" ]] || continue
    if ! unmount_path "${sub}"; then
      rc=1
    fi
  done < <(list_nested_managed_mounts "${target}" "${protected}")

  unmanaged="$(list_unmanaged_nested_mounts "${target}" "${protected}")"
  if [[ -n "${unmanaged}" ]]; then
    log "WARNING: unmanaged or protected mount(s) present beneath ${target} (${unmanaged//$'\n'/, }); skipping unmount and removal of ${target}"
    while IFS= read -r mp; do
      [[ -n "${mp}" ]] || continue
      log "WARNING: inspect and manually unmount if safe: umount -- ${mp}"
    done < <(printf '%s\n' "${unmanaged}" | awk '{ printf "%d\t%s\n", length($0), $0 }' | sort -t $'\t' -k1,1nr -k2,2r | cut -f2-)
    return 1
  fi
  if [[ "${DRY_RUN}" != "1" ]]; then
    remaining="$(list_remaining_nested_mounts "${target}")"
    if [[ -n "${remaining}" ]]; then
      log "WARNING: mount(s) still present beneath ${target} (${remaining//$'\n'/, }); skipping unmount and removal of ${target}"
      return 1
    fi
  fi

  if ! unmount_path "${target}"; then
    rc=1
  fi
  return "${rc}"
}

# Returns 0 only when the topmost mount at $1 is a self-bind, such as the
# shared peer mountpoints created by cube-mntns-init. Avoids unmounting a
# dedicated operator disk/NFS filesystem mounted on DATA_SHARED.
is_self_bind() {
  local target
  target="$(normalize_abs_path "$1")"
  [[ -n "${target}" && "${target}" != "/" && -r "${MOUNTINFO_FILE}" ]] || return 1
  TARGET_PATH="${target}" awk "${MOUNTINFO_AWK_LIB}"'
    BEGIN { p = ENVIRON["TARGET_PATH"] }
    {
      id = $1
      m_parent[id] = $2
      m_dev[id] = $3
      m_root[id] = unescape_mountinfo($4)
      m_mp[id] = unescape_mountinfo($5)
      if (m_mp[id] == p) target_id = id
    }
    END { exit !(target_id != "" && is_entry_self_bind(target_id)) }
  ' "${MOUNTINFO_FILE}" 2>/dev/null
}

ipv4_number() {
  local first second third fourth
  [[ "$1" =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] || return 1
  first=$((10#${BASH_REMATCH[1]})); second=$((10#${BASH_REMATCH[2]}))
  third=$((10#${BASH_REMATCH[3]})); fourth=$((10#${BASH_REMATCH[4]}))
  (( first <= 255 && second <= 255 && third <= 255 && fourth <= 255 )) || return 1
  printf '%s\n' "$(((first << 24) | (second << 16) | (third << 8) | fourth))"
}

main() {
  local network_address network_bits host_bits dir dev ifc tap_address tool chain pin
  local cleanup_failed=0
  local -a rm_dirs=() ivshmem_paths=()

  [[ "$(id -u)" -eq 0 ]] || { echo "must run as root" >&2; exit 1; }

  TOOLBOX_ROOT="$(normalize_abs_path "${TOOLBOX_ROOT}")"
  DATA_CUBELET="$(normalize_abs_path "${DATA_CUBELET}")"
  DEV_SHM="$(normalize_abs_path "${DEV_SHM}")"
  DATA_CUBE_SHIM="$(normalize_abs_path "${DATA_CUBE_SHIM}")"
  DATA_CUBE_SHARED="$(normalize_abs_path "${DATA_CUBE_SHARED}")"
  DATA_SHARED="$(normalize_abs_path "${DATA_SHARED}")"
  TMP_CUBE="$(normalize_abs_path "${TMP_CUBE}")"
  BOOTSTRAP_STATE="$(normalize_abs_path "${BOOTSTRAP_STATE}")"
  ANCHOR_PIN_DIR="$(normalize_abs_path "${ANCHOR_PIN_DIR}")"
  ANCHOR_PIN_FILE="$(normalize_abs_path "${ANCHOR_PIN_FILE}")"

  validate_cleanup_dir TOOLBOX_ROOT "${TOOLBOX_ROOT}" || exit 1
  validate_cleanup_dir DATA_CUBELET "${DATA_CUBELET}" || exit 1
  validate_cleanup_dir DEV_SHM "${DEV_SHM}" || exit 1
  validate_cleanup_dir DATA_CUBE_SHIM "${DATA_CUBE_SHIM}" || exit 1
  validate_cleanup_dir DATA_CUBE_SHARED "${DATA_CUBE_SHARED}" || exit 1
  validate_cleanup_dir DATA_SHARED "${DATA_SHARED}" || exit 1
  validate_cleanup_dir TMP_CUBE "${TMP_CUBE}" || exit 1
  validate_cleanup_dir BOOTSTRAP_STATE "${BOOTSTRAP_STATE}" || exit 1
  validate_cleanup_dir ANCHOR_PIN_DIR "${ANCHOR_PIN_DIR}" || exit 1
  validate_cleanup_dir ANCHOR_PIN_FILE "${ANCHOR_PIN_FILE}" || exit 1

  network_address="$(ipv4_number "${CUBE_NETWORK_CIDR%/*}")" || { echo 'invalid CUBE_NETWORK_CIDR' >&2; exit 1; }
  network_bits="${CUBE_NETWORK_CIDR#*/}"
  [[ "${network_bits}" =~ ^([1-9]|[12][0-9]|3[0-2])$ ]] || { echo 'invalid CUBE_NETWORK_CIDR prefix length' >&2; exit 1; }
  host_bits=$((32 - network_bits))

  log "unmounting Big Pod anchor mount namespace ${ANCHOR_PIN_DIR}"
  if unmount_path "${ANCHOR_PIN_FILE}" && unmount_path "${ANCHOR_PIN_DIR}"; then
    run rm -rf -- "${ANCHOR_PIN_DIR}"
  else
    log "WARNING: skipping removal of ${ANCHOR_PIN_DIR} because anchor mount(s) remain"
    cleanup_failed=1
  fi

  log "removing toolbox hostPath ${TOOLBOX_ROOT}"
  run rm -rf -- "${TOOLBOX_ROOT}"

  log "removing bootstrap state ${BOOTSTRAP_STATE}"
  run rm -rf -- "${BOOTSTRAP_STATE}"

  log "unmounting dataplane host mounts created for Big Pod"
  for dir in "${DATA_CUBELET}" "${DATA_CUBE_SHIM}" "${DATA_CUBE_SHARED}" "${TMP_CUBE}"; do
    if unmount_managed_tree "${dir}" "${DATA_SHARED}"; then
      if is_same_or_ancestor "${dir}" "${DATA_SHARED}"; then
        log "WARNING: ${dir} contains DATA_SHARED (${DATA_SHARED}); skipping rm -rf of ${dir}"
        cleanup_failed=1
      else
        rm_dirs+=("${dir}")
      fi
    else
      cleanup_failed=1
    fi
  done
  if is_self_bind "${DATA_SHARED}"; then
    if ! unmount_path "${DATA_SHARED}"; then
      cleanup_failed=1
    fi
  fi

  if [[ "${#rm_dirs[@]}" -gt 0 ]]; then
    log "removing data dirs ${rm_dirs[*]}"
    run rm -rf -- "${rm_dirs[@]}"
  fi

  # Cube paths under the host tmpfs. Keep the /dev/shm mount.
  log "removing Cube runtime state under ${DEV_SHM}"
  run rm -rf -- "${DEV_SHM}/cubelet" "${DEV_SHM}/cubevs"
  shopt -s nullglob
  ivshmem_paths=("${DEV_SHM}"/ivshmem-*)
  shopt -u nullglob
  if [[ "${#ivshmem_paths[@]}" -gt 0 ]]; then
    run rm -rf -- "${ivshmem_paths[@]}"
  fi
  if [[ "${DRY_RUN}" == "1" ]] || ! is_mounted "${DATA_CUBELET}"; then
    if cubelet_scheduled_for_removal "${rm_dirs[@]+"${rm_dirs[@]}"}"; then
      run rm -rf -- /data/cubelet-xfs.img || true
    else
      log "WARNING: ${DATA_CUBELET} cleanup was skipped; keeping /data/cubelet-xfs.img"
    fi
  else
    log "WARNING: ${DATA_CUBELET} is still mounted; keeping /data/cubelet-xfs.img"
  fi
  run rm -rf -- /data/log/Cubelet /data/log/CubeShim /data/log/CubeVmm /data/snapshot_pack || true

  # Best-effort residual dataplane cleanup (safe if devices/rules absent).
  if command -v ip >/dev/null 2>&1; then
    for dev in cube-dev; do
      if ip link show "${dev}" >/dev/null 2>&1; then
        run ip link delete "${dev}" || true
      fi
    done
    while read -r ifc; do
      tap_address="$(ipv4_number "${ifc#z}")" || continue
      if (( tap_address >> host_bits == network_address >> host_bits )); then
        run ip tuntap del dev "${ifc}" mode tap
      fi
    done < <(ip -d -o link show type tun | awk '/ tun type tap / {sub(/:$/, "", $2); print $2}')
  fi

  if command -v tc >/dev/null 2>&1 && [[ "${CUBE_NETWORK_DEVICE}" =~ ^[[:alnum:]_.-]+$ ]]; then
    if tc filter show dev "${CUBE_NETWORK_DEVICE}" ingress pref 1 2>/dev/null | grep -q 'handle 0x1 from_world direct-action'; then
      run tc filter del dev "${CUBE_NETWORK_DEVICE}" ingress protocol all pref 1 handle 1 bpf
    fi
  fi

  for tool in iptables iptables-legacy; do
    command -v "${tool}" >/dev/null 2>&1 || continue
    for chain in TRANSPROXY CUBE_TPROXY; do
      if "${tool}" -t mangle -S "${chain}" 2>/dev/null | grep -q -- '-i cube-dev'; then
        if "${tool}" -t mangle -C PREROUTING -j "${chain}" >/dev/null 2>&1; then
          run "${tool}" -t mangle -D PREROUTING -j "${chain}"
        fi
        run "${tool}" -t mangle -F "${chain}"
        run "${tool}" -t mangle -X "${chain}"
      fi
    done
  done

  for pin in from_world from_cube from_envoy mvmip_to_ifindex ifindex_to_mvmmeta \
    remote_port_mapping local_port_mapping egress_sessions ingress_sessions snat_iplist direct_neigh \
    allow_out allow_out_v2 allow_out_v3 deny_out dns_allow dns_allow_v2 dns_query_track dns_query_scratch \
    dns_query_state dns_response_state sandbox_metrics dns_tail_calls dns_track_rl dns_events \
    dns_parse_chunk dns_rev_chunk dns_finish dns_handle_response_prog dns_response_finish_prog; do
    [[ ! -e "/sys/fs/bpf/${pin}" ]] || run rm -f -- "/sys/fs/bpf/${pin}"
  done

  if [[ "${cleanup_failed}" -ne 0 ]]; then
    log "finished with warnings; one or more mount/data paths were skipped"
    return 1
  fi

  log "done. Reinstall with:"
  log "  helm upgrade --install cube ./deploy/kubernetes/chart -n cube-system -f values-tke.yaml -f runtime-values.yaml"
}

# Returns 0 when DATA_CUBELET is present in the removal list (i.e. it was
# cleanly unmounted and not skipped).
cubelet_scheduled_for_removal() {
  local d
  for d in "$@"; do
    if [[ "${d}" == "${DATA_CUBELET}" ]]; then
      return 0
    fi
  done
  return 1
}

if [[ "${BASH_SOURCE[0]:-$0}" == "${0}" ]]; then
  main "$@"
fi
