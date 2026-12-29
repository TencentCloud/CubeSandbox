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
LOOPBACK_IMAGE_PATH="${LOOPBACK_IMAGE_PATH:-/data/cubelet-xfs.img}"
DEV_SHM="${DEV_SHM:-/dev/shm}"
DATA_CUBE_SHIM="${DATA_CUBE_SHIM:-/data/cube-shim}"
DATA_CUBE_SHARED="${DATA_CUBE_SHARED:-/data/cube-shared}"
DATA_SHARED="${DATA_SHARED:-/data/shared}"
TMP_CUBE="${TMP_CUBE:-/tmp/cube}"
BOOTSTRAP_STATE="${BOOTSTRAP_STATE:-/var/lib/cube-node-bootstrap}"
ANCHOR_PIN_DIR="${ANCHOR_PIN_DIR:-/run/cube-node-mntns}"
ANCHOR_PIN_FILE="${ANCHOR_PIN_FILE:-${ANCHOR_PIN_DIR}/anchor}"
MOUNTINFO_FILE="${MOUNTINFO_FILE:-/proc/self/mountinfo}"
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
  local p="$1"
  [[ -n "${p}" ]] || return 0
  while [[ "${p}" == *"//"* ]]; do p="${p//\/\///}"; done
  while [[ "${#p}" -gt 1 && "${p}" == */ ]]; do p="${p%/}"; done
  printf '%s\n' "${p}"
}

# Canonicalize mount paths so lookups match the kernel's fully resolved
# mountinfo paths (e.g. /data -> /mnt/ssd/data).
resolve_mount_path() {
  local p="$1"
  [[ -n "${p}" ]] || return 0
  realpath -m -- "${p}"
}

validate_cleanup_dir() {
  local name="$1"
  local val="$2"
  # Require an absolute path at least two components deep (rejects /, /data,
  # /usr, /var, /tmp, etc.) with no . or .. segments.
  if [[ -z "${val}" || "${val}" != /*/* || "/${val}/" == *"/../"* || "/${val}/" == *"/./"* ]]; then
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

# Single /proc/self/mountinfo parser supporting two modes:
#   MODE=exact  : prints "<is_self_bind>\t<fstype>" for the topmost mount at TARGET_PATH
#                 (exits 1 if TARGET_PATH is not mounted).
#   MODE=nested : prints "<length>\t<managed>\t<fstype>\t<mountpoint>" for every
#                 unique topmost mount strictly beneath TARGET_PATH, where managed
#                 is 1 for Cube self-binds or fuse.juicefs under DATA_CUBELET/.
query_mountinfo() {
  local mode="$1"
  local target cubelet
  target="$(resolve_mount_path "$2")"
  cubelet="$(resolve_mount_path "${DATA_CUBELET}")"
  [[ -n "${target}" && "${target}" != "/" && -r "${MOUNTINFO_FILE}" ]] || return 1

  MODE="${mode}" \
  TARGET_PATH="${target}" \
  CUBELET_ROOT="${cubelet}" \
  awk '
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
    function parse_fstype(    i) {
      for (i = 7; i <= NF; i++) {
        if ($i == "-" && i + 1 <= NF) return $(i + 1)
      }
      return ""
    }
    function is_entry_self_bind(id,    pid, pmp, rel) {
      pid = m_parent[id]
      if (!(pid in m_mp) || m_dev[id] != m_dev[pid]) return 0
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
      return (m_root[id] == join_fs_root(m_root[pid], rel))
    }
    function is_entry_managed_nested(id,    mp) {
      if (is_entry_self_bind(id)) return 1
      mp = m_mp[id]
      return (cubelet_prefix != "" && index(mp, cubelet_prefix) == 1 && m_fstype[id] == "fuse.juicefs")
    }
    BEGIN {
      mode = ENVIRON["MODE"]
      target = ENVIRON["TARGET_PATH"]
      target_prefix = target "/"
      cubelet = ENVIRON["CUBELET_ROOT"]
      cubelet_prefix = (cubelet != "" && cubelet != "/") ? cubelet "/" : ""
    }
    {
      id = $1
      m_parent[id] = $2
      m_dev[id] = $3
      m_root[id] = unescape_mountinfo($4)
      m_mp[id] = unescape_mountinfo($5)
      m_fstype[id] = parse_fstype()
      last_id[m_mp[id]] = id
    }
    END {
      if (mode == "exact") {
        if (!(target in last_id)) exit 1
        tid = last_id[target]
        printf "%d\t%s\n", is_entry_self_bind(tid), m_fstype[tid]
        exit 0
      }
      for (mp in last_id) {
        if (index(mp, target_prefix) != 1) continue
        tid = last_id[mp]
        printf "%d\t%d\t%s\t%s\n", length(mp), is_entry_managed_nested(tid), m_fstype[tid], mp
      }
    }
  ' "${MOUNTINFO_FILE}" 2>/dev/null
}

is_mounted() {
  query_mountinfo exact "$1" >/dev/null
}

# Returns 0 only when the topmost mount at $1 is a true self-bind, avoiding
# unmounting a dedicated operator disk/NFS filesystem mounted on DATA_SHARED.
is_self_bind() {
  local info
  info="$(query_mountinfo exact "$1")" || return 1
  [[ "${info%%$'\t'*}" == "1" ]]
}

# Peels a single mount layer at $1. For stale fuse.juicefs mounts (e.g. ENOTCONN
# after daemon exit), falls back to one lazy detach.
unmount_once() {
  local target="$1"
  local fstype="${2:-}"
  local allow_lazy="${3:-1}"
  [[ -n "${target}" && "${target}" != "/" ]] || return 1
  if [[ "${DRY_RUN}" == "1" ]]; then
    run umount -- "${target}"
    return 0
  fi
  if run umount -- "${target}"; then
    return 0
  fi
  if [[ "${allow_lazy}" == "1" && "${fstype}" == "fuse.juicefs" ]] && run umount -l -- "${target}"; then
    return 0
  fi
  log "WARNING: failed to unmount ${target}"
  return 1
}

# Unmounts Cube-managed nested mounts beneath $1 (deepest first), re-reading
# mountinfo after each layer so a managed mount stacked above an operator mount
# can never peel the underlying operator mount. If any unmanaged or busy nested
# mount remains, skips unmounting $1 and returns 1.
unmount_managed_tree() {
  local target="$1"
  local resolved_target cubelet listing _len managed fstype mp info is_sb fs
  local allow_lazy=1 xfs_peeled=0
  local -a managed_mps=() managed_fs=() unmanaged_mps=()
  [[ -n "${target}" && "${target}" != "/" ]] || return 1
  resolved_target="$(resolve_mount_path "${target}")"
  cubelet="$(resolve_mount_path "${DATA_CUBELET}")"

  while :; do
    managed_mps=()
    managed_fs=()
    unmanaged_mps=()

    if ! listing="$(query_mountinfo nested "${resolved_target}" | sort -t $'\t' -k1,1nr -k4,4r)"; then
      log "WARNING: failed to read mountinfo beneath ${target}"
      return 1
    fi
    while IFS=$'\t' read -r _len managed fstype mp; do
      [[ -n "${mp}" ]] || continue
      if [[ "${managed}" == "1" ]]; then
        managed_mps+=("${mp}")
        managed_fs+=("${fstype}")
      else
        unmanaged_mps+=("${mp}")
      fi
    done <<< "${listing}"

    if [[ "${#managed_mps[@]}" -eq 0 ]]; then
      break
    fi
    if [[ "${DRY_RUN}" == "1" ]]; then
      local i
      for (( i = 0; i < ${#managed_mps[@]}; i++ )); do
        unmount_once "${managed_mps[i]}" "${managed_fs[i]}"
      done
      break
    fi
    allow_lazy=1
    for mp in "${unmanaged_mps[@]}"; do
      if [[ "${mp}" == "${managed_mps[0]}/"* ]]; then
        allow_lazy=0
        break
      fi
    done
    if ! unmount_once "${managed_mps[0]}" "${managed_fs[0]}" "${allow_lazy}"; then
      return 1
    fi
  done

  if [[ "${#unmanaged_mps[@]}" -gt 0 ]]; then
    log "WARNING: unmanaged mount(s) present beneath ${target} ($(IFS=', '; printf '%s' "${unmanaged_mps[*]}")); skipping unmount and removal of ${target}"
    for mp in "${unmanaged_mps[@]}"; do
      log "WARNING: inspect and manually unmount if safe: umount -- ${mp}"
    done
    return 1
  fi

  if [[ "${DRY_RUN}" == "1" ]]; then
    if info="$(query_mountinfo exact "${resolved_target}")"; then
      is_sb="${info%%$'\t'*}"
      fs="${info#*$'\t'}"
      if [[ "${is_sb}" == "1" || ( "${resolved_target}" == "${cubelet}" && "${fs}" == "xfs" ) ]]; then
        unmount_once "${resolved_target}" "${fs}"
      else
        log "WARNING: ${target} is mounted but not Cube-managed; skipping removal"
        return 1
      fi
    fi
    return 0
  fi

  # Peel stacked self-bind layers on the target itself (and Cubelet's loopback
  # XFS mount) one at a time, re-reading mountinfo after each layer.
  while info="$(query_mountinfo exact "${resolved_target}")"; do
    is_sb="${info%%$'\t'*}"
    fs="${info#*$'\t'}"
    if [[ "${is_sb}" == "1" ]]; then
      unmount_once "${resolved_target}" "${fs}" || return 1
    elif [[ "${resolved_target}" == "${cubelet}" && "${fs}" == "xfs" && "${xfs_peeled}" -eq 0 ]]; then
      unmount_once "${resolved_target}" "${fs}" || return 1
      xfs_peeled=1
    else
      break
    fi
  done
  if is_mounted "${resolved_target}"; then
    log "WARNING: ${target} is still mounted; skipping removal"
    return 1
  fi
  return 0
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
  local network_address network_bits host_bits var dir dev ifc tap_address tool chain pin
  local cleanup_failed=0 cubelet_cleaned=0 anchor_ok=1
  local -a rm_dirs=() ivshmem_paths=()
  local resolved_shared resolved_dir

  [[ "$(id -u)" -eq 0 ]] || { echo "must run as root" >&2; exit 1; }
  [[ -r "${MOUNTINFO_FILE}" ]] || { echo "cannot read mountinfo: ${MOUNTINFO_FILE}" >&2; exit 1; }

  for var in TOOLBOX_ROOT DATA_CUBELET LOOPBACK_IMAGE_PATH DEV_SHM DATA_CUBE_SHIM \
    DATA_CUBE_SHARED DATA_SHARED TMP_CUBE BOOTSTRAP_STATE ANCHOR_PIN_DIR ANCHOR_PIN_FILE; do
    printf -v "${var}" '%s' "$(normalize_abs_path "${!var}")"
    validate_cleanup_dir "${var}" "${!var}" || exit 1
  done

  network_address="$(ipv4_number "${CUBE_NETWORK_CIDR%/*}")" || { echo 'invalid CUBE_NETWORK_CIDR' >&2; exit 1; }
  network_bits="${CUBE_NETWORK_CIDR#*/}"
  [[ "${network_bits}" =~ ^([1-9]|[12][0-9]|3[0-2])$ ]] || { echo 'invalid CUBE_NETWORK_CIDR prefix length' >&2; exit 1; }
  host_bits=$((32 - network_bits))

  log "unmounting Big Pod anchor mount namespace ${ANCHOR_PIN_DIR}"
  for dir in "${ANCHOR_PIN_FILE}" "${ANCHOR_PIN_DIR}"; do
    if is_mounted "${dir}"; then
      if ! unmount_once "${dir}"; then
        anchor_ok=0
      elif [[ "${DRY_RUN}" != "1" ]] && is_mounted "${dir}"; then
        anchor_ok=0
      fi
    fi
  done
  if [[ "${anchor_ok}" -eq 1 ]]; then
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
  resolved_shared="$(resolve_mount_path "${DATA_SHARED}")"
  for dir in "${DATA_CUBELET}" "${DATA_CUBE_SHIM}" "${DATA_CUBE_SHARED}" "${TMP_CUBE}"; do
    resolved_dir="$(resolve_mount_path "${dir}")"
    if is_same_or_ancestor "${resolved_dir}" "${resolved_shared}"; then
      log "WARNING: ${dir} contains DATA_SHARED (${DATA_SHARED}); skipping unmount and removal of ${dir}"
      cleanup_failed=1
      continue
    fi
    if unmount_managed_tree "${dir}"; then
      rm_dirs+=("${dir}")
      if [[ "${dir}" == "${DATA_CUBELET}" ]]; then
        cubelet_cleaned=1
      fi
    else
      cleanup_failed=1
    fi
  done
  if is_self_bind "${DATA_SHARED}"; then
    if ! unmount_once "${DATA_SHARED}"; then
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
  if [[ "${cubelet_cleaned}" -eq 1 ]] && { [[ "${DRY_RUN}" == "1" ]] || ! is_mounted "${DATA_CUBELET}"; }; then
    run rm -rf -- "${LOOPBACK_IMAGE_PATH}" || true
  else
    log "WARNING: ${DATA_CUBELET} cleanup was skipped or remains mounted; keeping ${LOOPBACK_IMAGE_PATH}"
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

if [[ "${BASH_SOURCE[0]:-$0}" == "${0}" ]]; then
  main "$@"
fi
